package discovery

import (
	"bufio"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
)

// SpecialCaseScanner walks files and detects TODO/FIXME/HACK/LEGACY/COMPAT
// markers. Production rules:
//
//   - HACK → high-risk question + evidence
//   - LEGACY/COMPAT → medium-risk question + evidence
//   - FIXME → low-risk question + evidence
//   - TODO → evidence only, UNLESS line contains a risk keyword (see
//     todoRiskKeywords) → medium-risk question
//
// Question selection is a GLOBAL bounded top-K (DefaultQuestionBudget = 50).
// Evidence is always produced for every marker (never trimmed).
type SpecialCaseScanner struct {
	// QuestionBudget overrides DefaultQuestionBudget in tests.
	QuestionBudget int `json:"-"`
	// FilesPerYield controls how many files are scanned per Scan() call. Tests
	// set small values to exercise CancelAfter and cursor.
	FilesPerYield int `json:"-"`
	// LinesPerYield forces yield after N lines across all files (whichever
	// comes first with FilesPerYield).
	LinesPerYield int `json:"-"`
	// Extensions overrides the default allow-list.
	Extensions []string `json:"-"`
}

func (s *SpecialCaseScanner) Name() string    { return "special_case" }
func (s *SpecialCaseScanner) Version() string { return "v1" }

// specialCaseCursor stores visited files + current position + the question
// top-K heap state. Marker evidences are NOT re-serialized; they are
// re-created deterministically on resume.
type specialCaseCursor struct {
	RootHash        string            `json:"root_hash"`
	Files           []string          `json:"files"`
	NextFileIdx     int               `json:"next_file_idx"`
	LinesDoneInFile int               `json:"lines_done_in_file"`
	HeapEntries     []CandidateObject `json:"heap_entries"`
	EligibleSeen    int               `json:"eligible_seen"`
	SourceLKCounts  map[string]int    `json:"source_lk_counts,omitempty"` // for debugging
}

var defaultExtensions = map[string]bool{
	".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".py": true, ".rs": true, ".c": true, ".h": true, ".cc": true,
	".cpp": true, ".hpp": true, ".java": true, ".kt": true, ".rb": true,
	".php": true, ".swift": true, ".cs": true, ".md": true, ".sh": true,
	".bash": true, ".zsh": true, ".yaml": true, ".yml": true, ".toml": true,
	".cfg": true, ".ini": true, ".conf": true,
}

var markerRegex = regexp.MustCompile(
	`(?i)\b(HACK|LEGACY|COMPAT|FIXME|TODO)\b`,
)

// Scan implements Scanner. It walks the entire tree deterministically the
// first call, then yields FilesPerYield or LinesPerYield per call.
func (s *SpecialCaseScanner) Scan(ctx context.Context, req ScanRequest) (ScanResult, error) {
	root, err := filepath.Abs(req.Root)
	if err != nil {
		return ScanResult{}, err
	}
	K := s.QuestionBudget
	if K <= 0 {
		K = DefaultQuestionBudget
	}
	extSet := map[string]bool{}
	if len(s.Extensions) > 0 {
		for _, e := range s.Extensions {
			extSet[e] = true
		}
	} else {
		for k, v := range defaultExtensions {
			extSet[k] = v
		}
	}
	filesPerYield := s.FilesPerYield
	if filesPerYield <= 0 {
		filesPerYield = 1024
	}
	linesPerYield := s.LinesPerYield
	if linesPerYield <= 0 {
		linesPerYield = 1 << 30
	}
	var cur specialCaseCursor
	if len(req.Cursor) > 0 {
		if err := json.Unmarshal(req.Cursor, &cur); err != nil {
			return ScanResult{}, fmt.Errorf("special_case: bad cursor: %w", err)
		}
	}
	if cur.Files == nil {
		files, err := s.collectFiles(root, extSet)
		if err != nil {
			return ScanResult{}, err
		}
		h := sha256Short(strings.Join(files, "\n") + "::" + root)
		cur = specialCaseCursor{
			RootHash:     h,
			Files:        files,
			NextFileIdx:  0,
			EligibleSeen: 0,
		}
	}
	// Restore top-K heap from cursor
	topK := &TopKHeap{K: K, Items: nil}
	heap.Init(topK)
	for _, c := range cur.HeapEntries {
		heap.Push(topK, c)
	}
	var delta []CandidateObject
	var seenScopes []string
	yieldFilesDone := 0
	yieldLinesDone := 0
	stop := false
	fileIdx := cur.NextFileIdx
	linesDoneInFile := cur.LinesDoneInFile
	for fileIdx < len(cur.Files) && !stop {
		relFile := cur.Files[fileIdx]
		absFile := filepath.Join(root, filepath.FromSlash(relFile))
		lineNo, markers, err := scanMarkersInFile(absFile, linesDoneInFile)
		if err != nil {
			return ScanResult{}, err
		}
		for _, m := range markers {
			evLK := s.Name() + ":" + s.Version() + ":" + relFile + ":evidence:marker:" + m.kind + ":" + intStr(m.line)
			markerSum := fmt.Sprintf("%s:%d %s: %s", relFile, m.line, strings.ToUpper(m.kind), m.text)
			evidence := &model.Evidence{
				Type:     "evidence",
				Schema:   model.SchemaVersion,
				Kind:     "code",
				Source:   model.EvidenceSource{Path: relFile, LineFrom: m.line, LineTo: m.line},
				Summary:  markerSum,
				Captured: "",
			}
			delta = append(delta, CandidateObject{
				Evidence:   evidence,
				LogicalKey: evLK,
			})
			priority := s.questionPriorityFor(m.kind, m.text)
			if priority <= 0 {
				continue // TODO with no risk keywords; evidence only
			}
			cur.EligibleSeen++
			qKind := strings.ToLower(m.kind)
			qLK := s.Name() + ":" + s.Version() + ":" + relFile + ":question:" + qKind + ":" + intStr(m.line)
			question := &model.Question{
				Type:       "question",
				Schema:     model.SchemaVersion,
				Scope:      model.Scope{Files: []string{relFile}},
				Question:   fmt.Sprintf("Review %s marker at %s:%d: %s", strings.ToUpper(m.kind), relFile, m.line, m.text),
				Risk:       QuestionRisk(priority),
				StopPolicy: "manual",
			}
			q := CandidateObject{
				Question:      question,
				LogicalKey:    qLK,
				EvidenceKeys:  []string{evLK},
				_testPath:     relFile,
				_testLine:     m.line,
				_testPriority: priority,
			}
			topK.Offer(q)
		}
		// yield logic
		lineCount := maxInt(lineNo, 1)
		yieldLinesDone += (lineCount - linesDoneInFile)
		yieldFilesDone++
		seenScopes = append(seenScopes, relFile)
		if ctx.Err() != nil || (yieldFilesDone >= filesPerYield) || (yieldLinesDone >= linesPerYield) {
			if fileIdx == len(cur.Files)-1 && linesDoneInFile+lineCount >= lineCount {
				// completed last file entirely, do not stop
			} else {
				stop = true
			}
		}
		if !stop || fileIdx < len(cur.Files)-1 {
			fileIdx++
			linesDoneInFile = 0
		} else {
			fileIdx++
		}
	}
	complete := fileIdx >= len(cur.Files)
	// Save cursor state
	cur.HeapEntries = topK.Items
	cur.NextFileIdx = fileIdx
	cur.LinesDoneInFile = linesDoneInFile
	nextB, _ := json.Marshal(cur)
	// Build outputs
	sortCandidatesByLK(delta)
	sort.Strings(seenScopes)
	selected := topK.Snapshot() // BEST FIRST sorted
	return ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: selected,
		SeenScopes:        seenScopes,
		InventoryComplete: complete,
		NextCursor:        nextB,
		Complete:          complete,
		TotalEstimate:     len(cur.Files),
	}, nil
}

type marker struct {
	kind string
	line int
	text string
}

func scanMarkersInFile(absFile string, startLineZeroBasedResume int) (int, []marker, error) {
	f, err := os.Open(absFile)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	// 1MB line buffer
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var markers []marker
	lineNo := 0
	for sc.Scan() {
		lineNo++
		if lineNo <= startLineZeroBasedResume {
			continue
		}
		t := sc.Text()
		idxs := markerRegex.FindAllStringSubmatchIndex(t, -1)
		for _, m := range idxs {
			kind := strings.ToLower(t[m[2]:m[3]])
			snippet := strings.TrimSpace(t)
			if len(snippet) > 240 {
				snippet = snippet[:240]
			}
			markers = append(markers, marker{kind: kind, line: lineNo, text: snippet})
		}
	}
	if err := sc.Err(); err != nil {
		return lineNo, markers, fmt.Errorf("scan %s: %w", absFile, err)
	}
	return lineNo, markers, nil
}

// questionPriorityFor returns the risk priority for a question given the
// marker kind and source line. Returns 0 if marker should NOT produce a
// question (TODO with no risk keywords).
func (s *SpecialCaseScanner) questionPriorityFor(kind string, lineText string) int {
	k := strings.ToLower(kind)
	switch k {
	case "hack":
		return 4
	case "legacy", "compat":
		return 3
	case "fixme":
		return 2
	case "todo":
		if TODOQuestionPromoted(lineText) {
			return 3
		}
		return 0
	}
	return 0
}

func (s *SpecialCaseScanner) collectFiles(root string, extSet map[string]bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if os.IsPermission(werr) {
				return nil
			}
			return werr
		}
		if d.IsDir() {
			base := d.Name()
			switch base {
			case ".git", ".codemem", "vendor", "node_modules", "dist", "build", ".next", ".turbo":
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !extSet[ext] {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func sha256Short(s string) string {
	h := sha256Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:16]
}

func intStr(n int) string { return fmt.Sprintf("%d", n) }
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// TruncatedRemaining returns the remaining question count for the scanner
// report. Returns nil if the inventory is not yet complete (by design, we
// cannot know how many eligible markers remain in unvisited files).
func (s *SpecialCaseScanner) TruncatedRemaining(inventoryComplete bool, eligibleSeen, budget int) *int {
	if !inventoryComplete {
		return nil
	}
	if eligibleSeen <= budget {
		z := 0
		return &z
	}
	n := eligibleSeen - budget
	return &n
}

func sha256Sum256(in []byte) [32]byte { return sha256.Sum256(in) }
