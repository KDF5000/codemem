package discovery

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
)

// EntryPointScanner searches for code entry points:
//   - Go: cmd/*/main.go, top-level main.go
//   - JS/TS: package.json "main" field
//   - Python: setup.cfg [options.entry_points] console_scripts (regex simplified)
//   - Make: first real rule after stripping .PHONY / comments
//
// Each scope = one launch target. EvidenceKeys are built DYNAMICALLY only for
// evidence that actually exists.
type EntryPointScanner struct {
	IterSize int `json:"-"`
}

func (s *EntryPointScanner) Name() string    { return "entry_point" }
func (s *EntryPointScanner) Version() string { return "v1" }

type entryPointTarget struct {
	Scope          string // slash-normalized key, e.g. "cmd/x/main.go" or "package.json:main"
	Kind           string // "go_cmd", "go_top_main", "node_main", "python_console", "make_default"
	LaunchCommand  string
	ExistsEvidence model.Evidence
	// Optional manifest evidence. If the struct is zero-value, it is skipped.
	ManifestEvidence *model.Evidence
	Files            []string
	Reason           string
}

type epCursor struct {
	Targets []entryPointTarget `json:"targets"`
	NextIdx int                `json:"next_idx"`
}

// Scan discovers entry points deterministically on first call, then yields
// IterSize at a time.
func (s *EntryPointScanner) Scan(ctx context.Context, req ScanRequest) (ScanResult, error) {
	root, err := filepath.Abs(req.Root)
	if err != nil {
		return ScanResult{}, err
	}
	iterSize := s.IterSize
	if iterSize == 0 {
		iterSize = 1 << 30
	}
	var cur epCursor
	if len(req.Cursor) > 0 {
		if err := json.Unmarshal(req.Cursor, &cur); err != nil {
			return ScanResult{}, fmt.Errorf("entry_point: bad cursor: %w", err)
		}
	}
	if cur.Targets == nil {
		targets, err := s.discoverAllTargets(root)
		if err != nil {
			return ScanResult{}, err
		}
		h := sha256.Sum256([]byte(root + ":" + fmt.Sprintf("%d", len(targets))))
		_ = h
		cur = epCursor{Targets: targets, NextIdx: 0}
	}
	end := cur.NextIdx + iterSize
	if end > len(cur.Targets) {
		end = len(cur.Targets)
	}
	var delta []CandidateObject
	var selected []CandidateObject
	var seenScopes []string
	for i := cur.NextIdx; i < end; i++ {
		t := cur.Targets[i]
		cands, qs := s.buildCandidatesForTarget(t)
		delta = append(delta, cands...)
		selected = append(selected, qs...)
		seenScopes = append(seenScopes, t.Scope)
		if ctx.Err() != nil {
			end = i + 1
			break
		}
	}
	cur.NextIdx = end
	complete := cur.NextIdx >= len(cur.Targets)
	nextB, _ := json.Marshal(cur)
	sortCandidatesByLK(delta)
	sortCandidatesByLK(selected)
	sort.Strings(seenScopes)
	return ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: selected,
		SeenScopes:        seenScopes,
		InventoryComplete: complete,
		NextCursor:        nextB,
		Complete:          complete,
		TotalEstimate:     len(cur.Targets),
	}, nil
}

func (s *EntryPointScanner) buildCandidatesForTarget(t entryPointTarget) ([]CandidateObject, []CandidateObject) {
	prefix := s.Name() + ":" + s.Version() + ":" + t.Scope
	existsLK := prefix + ":evidence:target_exists"
	manifestLK := ""
	var out []CandidateObject
	out = append(out, CandidateObject{
		Evidence:   &t.ExistsEvidence,
		LogicalKey: existsLK,
	})
	if t.ManifestEvidence != nil {
		manifestLK = prefix + ":evidence:manifest_reads"
		out = append(out, CandidateObject{
			Evidence:   t.ManifestEvidence,
			LogicalKey: manifestLK,
		})
	}
	// Dynamic EvidenceKeys: always exists key. Append manifest only if we
	// actually produced one.
	keys := []string{existsLK}
	if manifestLK != "" {
		keys = append(keys, manifestLK)
	}
	claim := &model.Claim{
		Type:       "claim",
		Schema:     model.SchemaVersion,
		ClaimKind:  "launch_command",
		Scope:      model.Scope{Files: t.Files},
		Statement:  "entry point launches with: " + t.LaunchCommand,
		Reason:     t.Reason,
		Confidence: model.Confidence{Level: "inferred", Score: 0.5},
	}
	claimLK := prefix + ":claim:launch_command"
	out = append(out, CandidateObject{
		Claim:        claim,
		LogicalKey:   claimLK,
		EvidenceKeys: keys,
	})
	return out, nil
}

func (s *EntryPointScanner) discoverAllTargets(root string) ([]entryPointTarget, error) {
	var targets []entryPointTarget
	// 1. Go: cmd/*/main.go
	cmdGlob := filepath.Join(root, "cmd", "*", "main.go")
	matches, _ := filepath.Glob(cmdGlob)
	for _, m := range matches {
		rel, _ := filepath.Rel(root, m)
		rel = filepath.ToSlash(rel)
		dir := filepath.Base(filepath.Dir(m))
		cmd := "go build ./cmd/" + dir + " && ./" + dir
		cmd = "go run ./cmd/" + dir
		ev := model.Evidence{
			Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
			Source:  model.EvidenceSource{Path: rel},
			Summary: "go main package at " + rel,
		}
		targets = append(targets, entryPointTarget{
			Scope:          rel,
			Kind:           "go_cmd",
			LaunchCommand:  cmd,
			ExistsEvidence: ev,
			Files:          []string{rel},
			Reason:         "discovered via cmd/*/main.go layout",
		})
	}
	// 2. Go: top-level main.go
	tm := filepath.Join(root, "main.go")
	if st, err := os.Stat(tm); err == nil && !st.IsDir() {
		ev := model.Evidence{
			Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
			Source:  model.EvidenceSource{Path: "main.go"},
			Summary: "go main package at top-level main.go",
		}
		targets = append(targets, entryPointTarget{
			Scope:          "main.go",
			Kind:           "go_top_main",
			LaunchCommand:  "go run .",
			ExistsEvidence: ev,
			Files:          []string{"main.go"},
			Reason:         "top-level main.go present",
		})
	}
	// 3. JS: package.json main
	pj := filepath.Join(root, "package.json")
	if data, err := os.ReadFile(pj); err == nil {
		var parsed map[string]any
		if json.Unmarshal(data, &parsed) == nil {
			var mainFile string
			if m, ok := parsed["main"].(string); ok && m != "" {
				mainFile = m
			}
			// Bin is even more indicative; use first value.
			binFile := ""
			switch v := parsed["bin"].(type) {
			case string:
				binFile = v
			case map[string]any:
				keys := make([]string, 0, len(v))
				for k := range v {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				if len(keys) > 0 {
					if s, ok := v[keys[0]].(string); ok {
						binFile = s
					}
				}
			}
			launch := ""
			if binFile != "" {
				launch = "node " + binFile
			} else if mainFile != "" {
				launch = "node " + mainFile
			} else {
				launch = "node ."
			}
			mainEv := model.Evidence{
				Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
				Source:  model.EvidenceSource{Path: "package.json"},
				Summary: "package.json main entry: main=" + mainFile + " bin=" + binFile,
			}
			existsEv := model.Evidence{
				Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
				Source:  model.EvidenceSource{Path: "package.json"},
				Summary: "package.json exists and declares entry points",
			}
			targets = append(targets, entryPointTarget{
				Scope:            "package.json:main",
				Kind:             "node_main",
				LaunchCommand:    launch,
				ExistsEvidence:   existsEv,
				ManifestEvidence: &mainEv,
				Files:            []string{"package.json"},
				Reason:           "package.json main/bin fields",
			})
		}
	}
	// 4. Python: setup.cfg entry_points console_scripts (regex simplified)
	sc := filepath.Join(root, "setup.cfg")
	if data, err := os.ReadFile(sc); err == nil {
		text := string(data)
		if strings.Contains(text, "[options.entry_points]") || strings.Contains(text, "console_scripts") {
			cmdName := ""
			// Simple: find first "foo = package.module:func" in console_scripts block
			lines := strings.Split(text, "\n")
			inConsole := false
			for _, line := range lines {
				l := strings.TrimSpace(line)
				if strings.HasPrefix(l, "console_scripts") {
					inConsole = true
					continue
				}
				if inConsole {
					if l == "" || (strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]")) {
						break
					}
					if idx := strings.Index(l, "="); idx > 0 {
						left := strings.TrimSpace(l[:idx])
						right := strings.TrimSpace(l[idx+1:])
						cmdName = left
						if colonIdx := strings.Index(right, ":"); colonIdx > 0 {
							mod := strings.TrimSpace(right[:colonIdx])
							targets = append(targets, entryPointTarget{
								Scope:         "setup.cfg:console_scripts:" + cmdName,
								Kind:          "python_console",
								LaunchCommand: "python -m " + mod,
								ExistsEvidence: model.Evidence{
									Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
									Source:  model.EvidenceSource{Path: "setup.cfg"},
									Summary: "console script " + cmdName + " declared in setup.cfg",
								},
								ManifestEvidence: &model.Evidence{
									Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
									Source:  model.EvidenceSource{Path: "setup.cfg"},
									Summary: "entry_points parsed: " + right,
								},
								Files:  []string{"setup.cfg"},
								Reason: "setup.cfg [options.entry_points].console_scripts",
							})
							break
						}
					}
				}
			}
		}
	}
	// 5. Makefile: first real rule (non-.PHONY, non-comment, not empty)
	mf := filepath.Join(root, "Makefile")
	if data, err := os.ReadFile(mf); err == nil {
		firstRule, ruleErr := parseFirstMakeRule(string(data))
		if ruleErr == nil && firstRule != "" {
			targets = append(targets, entryPointTarget{
				Scope:         "Makefile:default",
				Kind:          "make_default",
				LaunchCommand: "make " + firstRule,
				ExistsEvidence: model.Evidence{
					Type: "evidence", Schema: model.SchemaVersion, Kind: "document",
					Source:  model.EvidenceSource{Path: "Makefile"},
					Summary: "Makefile first rule: " + firstRule,
				},
				Files:  []string{"Makefile"},
				Reason: "Makefile first real target",
			})
		}
	}
	sort.SliceStable(targets, func(i, j int) bool {
		if targets[i].Kind != targets[j].Kind {
			return targets[i].Kind < targets[j].Kind
		}
		return targets[i].Scope < targets[j].Scope
	})
	return targets, nil
}

func parseFirstMakeRule(text string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		// Skip variable assignments FOO = bar
		if strings.Contains(trim, "=") && !strings.Contains(trim, ":") {
			continue
		}
		// Rule lines have "target: deps"
		if idx := strings.Index(trim, ":"); idx > 0 {
			left := strings.TrimSpace(trim[:idx])
			if left == ".PHONY" {
				continue
			}
			// Take first token of left (handles "all clean:")
			first := strings.Fields(left)[0]
			return first, nil
		}
	}
	return "", fmt.Errorf("no make rule found")
}
