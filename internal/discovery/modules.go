package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
)

// ModuleStructureScanner walks the directory tree under request.Root and
// produces:
//   - Evidence per directory: directory snapshot (kind "git" if tracked via
//     ls-files, else "document").
//   - Evidence per directory: extension counts (document kind).
//   - Claim per directory with ≥1 manifest or heuristic boundary: package
//     language + module boundary (confidence observed vs inferred based on
//     whether a manifest file is present).
type ModuleStructureScanner struct {
	// IterSize controls how many dirs are processed per Scan call before
	// returning a partial cursor. 0 means all at once. Deterministic tests set
	// this to small values.
	IterSize int `json:"-"`

	// SkipDirs overrides the default skip list (for tests).
	SkipDirs []string `json:"-"`
}

func (s *ModuleStructureScanner) Name() string    { return "module_structure" }
func (s *ModuleStructureScanner) Version() string { return "v1" }

// moduleCursor stores the ordered list of directories yet-to-scan plus the
// next index. Directories are enumerated deterministically (sorted) on the
// first call.
type moduleCursor struct {
	RootHash   string   `json:"root_hash"`
	Dirs       []string `json:"dirs"`
	NextIdx    int      `json:"next_idx"`
	SourceKind string   `json:"source_kind"` // "git" | "document"
}

var defaultModuleSkipDirs = []string{".git", ".codemem", "vendor", "node_modules", "dist", "build", ".next", ".turbo"}

var languageExtensions = map[string][]string{
	"go":         {".go"},
	"typescript": {".ts", ".tsx"},
	"javascript": {".js", ".jsx"},
	"python":     {".py"},
	"rust":       {".rs"},
	"c":          {".c", ".h"},
	"cpp":        {".cc", ".cpp", ".hpp"},
	"java":       {".java"},
	"kotlin":     {".kt"},
	"ruby":       {".rb"},
	"php":        {".php"},
	"swift":      {".swift"},
	"csharp":     {".cs"},
	"shell":      {".sh", ".bash", ".zsh"},
}

var manifestFiles = map[string]bool{
	"go.mod": true, "package.json": true, "pyproject.toml": true, "Cargo.toml": true,
	"setup.py": true, "setup.cfg": true, "Makefile": true, "Gemfile": true,
	"pom.xml": true, "build.gradle": true, "CMakeLists.txt": true,
}

var heuristicDirNames = map[string]bool{
	"cmd": true, "internal": true, "pkg": true, "apps": true,
}

// Scan implements Scanner.
func (s *ModuleStructureScanner) Scan(ctx context.Context, req ScanRequest) (ScanResult, error) {
	root, err := filepath.Abs(req.Root)
	if err != nil {
		return ScanResult{}, err
	}
	skipSet := map[string]bool{}
	for _, d := range defaultModuleSkipDirs {
		skipSet[d] = true
	}
	for _, d := range s.SkipDirs {
		skipSet[d] = true
	}
	iterSize := s.IterSize
	if iterSize == 0 {
		iterSize = 1 << 30 // effectively unlimited
	}
	var cur moduleCursor
	if len(req.Cursor) > 0 {
		if err := json.Unmarshal(req.Cursor, &cur); err != nil {
			return ScanResult{}, fmt.Errorf("module_structure: bad cursor: %w", err)
		}
	}
	if cur.Dirs == nil {
		sourceKind := "document"
		if isInsideGit(root) {
			sourceKind = "git"
		}
		dirs, err := collectDirs(root, skipSet)
		if err != nil {
			return ScanResult{}, err
		}
		h := sha256.Sum256([]byte(root + ":" + strings.Join(dirs, "\n")))
		cur = moduleCursor{
			RootHash:   hex.EncodeToString(h[:]),
			Dirs:       dirs,
			NextIdx:    0,
			SourceKind: sourceKind,
		}
	}
	end := cur.NextIdx + iterSize
	if end > len(cur.Dirs) {
		end = len(cur.Dirs)
	}
	var delta []CandidateObject
	var seenScopes []string
	for i := cur.NextIdx; i < end; i++ {
		relDir := cur.Dirs[i]
		absDir := filepath.Join(root, filepath.FromSlash(relDir))
		d, err := s.scanOneDir(root, absDir, relDir, cur.SourceKind, skipSet)
		if err != nil {
			return ScanResult{}, err
		}
		delta = append(delta, d...)
		seenScopes = append(seenScopes, relDir)
		if ctx.Err() != nil {
			end = i + 1
			break
		}
	}
	cur.NextIdx = end
	complete := cur.NextIdx >= len(cur.Dirs)
	nextCurB, _ := json.Marshal(cur)
	sortCandidatesByLK(delta)
	sort.Strings(seenScopes)
	return ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: nil,
		SeenScopes:        seenScopes,
		InventoryComplete: complete,
		NextCursor:        nextCurB,
		Complete:          complete,
		TotalEstimate:     len(cur.Dirs),
	}, nil
}

func (s *ModuleStructureScanner) scanOneDir(root, absDir, relDir, sourceKind string, skip map[string]bool) ([]CandidateObject, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		if os.IsPermission(err) || os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var childNames []string
	var childExtCounts = map[string]int{}
	hasManifest := false
	for _, e := range entries {
		if e.IsDir() {
			if skip[e.Name()] {
				continue
			}
			childNames = append(childNames, e.Name()+"/")
			continue
		}
		childNames = append(childNames, e.Name())
		if manifestFiles[e.Name()] {
			hasManifest = true
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != "" {
			childExtCounts[ext]++
		}
	}
	sort.Strings(childNames)
	scopeKey := relDir
	if scopeKey == "" {
		scopeKey = "."
	}
	prefix := s.Name() + ":" + s.Version() + ":" + scopeKey
	out := make([]CandidateObject, 0, 3)
	// Evidence 1: directory snapshot
	snapSummary := "dir=" + relDir + " children=" + strings.Join(childNames, ",")
	snap := &model.Evidence{
		Type:     "evidence",
		Schema:   model.SchemaVersion,
		Kind:     sourceKind,
		Source:   model.EvidenceSource{Path: relDir},
		Summary:  snapSummary,
		Captured: "", // filled by Runner
	}
	snapLK := prefix + ":evidence:dir_snapshot"
	out = append(out, CandidateObject{Evidence: snap, LogicalKey: snapLK})
	// Evidence 2: extension counts (only if any files with extensions exist)
	if len(childExtCounts) > 0 {
		exts := sortedKeysStr(childExtCounts)
		var parts []string
		for _, e := range exts {
			parts = append(parts, fmt.Sprintf("%s=%d", e, childExtCounts[e]))
		}
		extSum := "dir=" + relDir + " ext_counts:" + strings.Join(parts, " ")
		extEvi := &model.Evidence{
			Type:     "evidence",
			Schema:   model.SchemaVersion,
			Kind:     "document",
			Source:   model.EvidenceSource{Path: relDir},
			Summary:  extSum,
			Captured: "",
		}
		extLK := prefix + ":evidence:ext_counts"
		out = append(out, CandidateObject{Evidence: extEvi, LogicalKey: extLK})
	}
	// Claim: package language and boundary heuristic
	lang := detectLanguage(childExtCounts)
	hasHeuristicParent := false
	// Is our parent one of the heuristic dirs? E.g. "cmd/x" parent is "cmd".
	if strings.Count(relDir, "/") >= 0 && relDir != "." {
		// parent = first segment
		first := relDir
		if idx := strings.Index(relDir, "/"); idx > 0 {
			first = relDir[:idx]
		} else if idx == -1 {
			first = relDir
		}
		if heuristicDirNames[first] {
			hasHeuristicParent = true
		}
	}
	isHeuristicDir := heuristicDirNames[filepath.Base(filepath.FromSlash(relDir))]
	produceClaim := hasManifest || isHeuristicDir || hasHeuristicParent || lang != ""
	if produceClaim {
		conf := model.Confidence{Level: "inferred", Score: 0.5}
		if hasManifest {
			conf = model.Confidence{Level: "observed", Score: 0.9}
		}
		claimKind := "package_boundary"
		stmt := "directory " + relDir + " is a package boundary"
		if lang != "" {
			stmt = "directory " + relDir + " is a package boundary written primarily in " + lang
		}
		claim := &model.Claim{
			Type:       "claim",
			Schema:     model.SchemaVersion,
			ClaimKind:  claimKind,
			Scope:      model.Scope{Files: []string{relDir}},
			Statement:  stmt,
			Confidence: conf,
		}
		claimLK := prefix + ":claim:package_language"
		// Dynamic EvidenceKeys: always snapLK; add extLK if ext evidence exists
		keys := []string{snapLK}
		if len(childExtCounts) > 0 {
			extLK := prefix + ":evidence:ext_counts"
			keys = append(keys, extLK)
		}
		if hasManifest {
			maniLK := prefix + ":evidence:manifest_reads"
			manifestsFound := []string{}
			for _, e := range entries {
				if !e.IsDir() && manifestFiles[e.Name()] {
					manifestsFound = append(manifestsFound, e.Name())
				}
			}
			sort.Strings(manifestsFound)
			maniSum := "dir=" + relDir + " manifest_files=" + strings.Join(manifestsFound, ",")
			maniEvi := &model.Evidence{
				Type:     "evidence",
				Schema:   model.SchemaVersion,
				Kind:     "document",
				Source:   model.EvidenceSource{Path: relDir},
				Summary:  maniSum,
				Captured: "",
			}
			out = append(out, CandidateObject{Evidence: maniEvi, LogicalKey: maniLK})
			keys = append(keys, maniLK)
		}
		out = append(out, CandidateObject{
			Claim:        claim,
			LogicalKey:   claimLK,
			EvidenceKeys: keys,
		})
	}
	return out, nil
}

func detectLanguage(extCounts map[string]int) string {
	langCount := map[string]int{}
	for lang, exts := range languageExtensions {
		for _, e := range exts {
			if n, ok := extCounts[e]; ok {
				langCount[lang] += n
			}
		}
	}
	maxN := 0
	best := ""
	langs := sortedKeysStr(langCount)
	for _, l := range langs {
		if langCount[l] > maxN {
			maxN = langCount[l]
			best = l
		}
	}
	return best
}

func collectDirs(root string, skip map[string]bool) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if os.IsPermission(werr) {
				return nil
			}
			return werr
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			dirs = append(dirs, ".")
			return nil
		}
		base := d.Name()
		if skip[base] {
			return filepath.SkipDir
		}
		dirs = append(dirs, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	return dirs, nil
}

func isInsideGit(root string) bool {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.CombinedOutput()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// sortedKeysStr returns sorted keys of a string map.
func sortedKeysStr[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortCandidatesByLK(in []CandidateObject) {
	sort.Slice(in, func(i, j int) bool { return in[i].LogicalKey < in[j].LogicalKey })
}
