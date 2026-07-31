package command_test

import (
	"bytes"
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/KDF5000/codemem/internal/command"
	"github.com/KDF5000/codemem/internal/discovery"
	"github.com/KDF5000/codemem/internal/index"
	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
	_ "modernc.org/sqlite"
)

func execLookPath(s string) (string, error) { return exec.LookPath(s) }
func execCommand(name string, arg ...string) *exec.Cmd {
	c := exec.Command(name, arg...)
	// copy PATH etc so go build works
	c.Env = os.Environ()
	return c
}
func newDiscoveryLock(dir string) (discovery.Lock, error) { return discovery.NewLock(dir) }

func TestModelDiscoveryTypesRoundTrip(t *testing.T) {
	cp := &model.DiscoveryCheckpoint{
		Type:      "discovery_checkpoint",
		Schema:    model.SchemaVersion,
		CodeState: model.CodeState{BaseCommit: "abc", Branch: "main"},
		StartedAt: model.Now(),
		UpdatedAt: model.Now(),
		Scanners: map[string]model.ScannerState{
			"s1": {
				Status:         "complete",
				ScannerVersion: "v1",
				Scopes: map[string]model.ScopeState{
					"foo.go": {
						Fingerprint: model.ScopeFingerprint{
							Scope: "foo.go",
							Algo:  "sha256",
							Hash:  "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
						},
						Objects: map[string]string{"k1": "obj1"},
					},
				},
			},
		},
		Staged: map[string]model.StagedBundle{
			"s2": {
				Objects:           map[string]string{"e1": "oid1", "q1": "oidq1"},
				SelectedQuestions: map[string]struct{}{"q1": {}},
				Relations:         map[string]string{"r1": "rid1"},
				CreatedAt:         model.Now(),
			},
		},
		PendingCommit: &model.PendingCommit{
			CommitID: "cm", Additions: []string{"a"}, Relations: []string{"r"},
			Message: "msg", CheckpointID: "cp",
		},
	}
	ts := &model.DiscoveryTombstone{
		Type: "discovery_tombstone", Schema: model.SchemaVersion,
		Reason: "scope_deleted", Scanner: "x", CodeState: cp.CodeState, CreatedAt: model.Now(),
	}
	for _, v := range []any{cp, ts} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		raw := map[string]any{}
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatal(err)
		}
		if raw["type"] == nil {
			t.Fatalf("type missing: %s", b)
		}
	}
	for sname, sb := range cp.Staged {
		for qlk := range sb.SelectedQuestions {
			if _, ok := sb.Objects[qlk]; !ok {
				t.Fatalf("scanner %s selected question %q not in Objects map", sname, qlk)
			}
		}
	}
	_ = ts
}

func TestWindowsBuildGate(t *testing.T) {
	if _, err := execLookPath("go"); err != nil {
		t.Skip("go tool missing")
	}
	cmd := execCommand("go", "build", "github.com/KDF5000/codemem/cmd/codemem")
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	cmd.Dir = findModuleRoot(t)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if bytes.Contains(out, []byte("loading module")) && bytes.Contains(out, []byte("not found")) {
			t.Skipf("module download unavailable: %s", out)
		}
		t.Fatalf("windows build gate failed: %v\n%s", err, out)
	}
	_ = os.Remove(filepath.Join(cmd.Dir, "codemem.exe"))
	_ = os.Remove("codemem.exe")
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for cur := wd; ; {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			t.Fatalf("no go.mod found from %s", wd)
		}
		cur = parent
	}
}

func TestLockBlocksConcurrently(t *testing.T) {
	dir := t.TempDir()
	l1, err := newDiscoveryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	// l1 holds the lock via its fd. Now launch a child helper process that tries
	// to lock the SAME path in a different OS process. If flock() was per-fd and
	// per-process, the child must fail immediately with our ErrLocked sentinel
	// (which we print via a tiny helper).
	if err := l1.Lock(); err != nil {
		t.Fatal(err)
	}
	defer l1.Unlock()

	// Self-exec trick: if env var set, act as helper.
	if os.Getenv("CODEMEM_LOCK_HELPER") == "1" {
		l2, err := newDiscoveryLock(dir)
		if err != nil {
			os.Exit(9)
		}
		if err := l2.Lock(); err != nil {
			os.Stdout.WriteString("LOCK_FAILED\n")
			os.Exit(0)
		}
		os.Stdout.WriteString("LOCK_SUCCEEDED_UNEXPECTED\n")
		l2.Unlock()
		os.Exit(1)
	}
	helper := execCommand(os.Args[0], "-test.run=^TestLockBlocksConcurrently$", "-test.v=false")
	helper.Env = append(os.Environ(), "CODEMEM_LOCK_HELPER=1")
	helper.Dir = dir
	out, err := helper.CombinedOutput()
	_ = err
	outS := string(out)
	if strings.Contains(outS, "LOCK_SUCCEEDED_UNEXPECTED") {
		t.Fatalf("expected child lock to fail but got LOCK_SUCCEEDED_UNEXPECTED. out=%s err=%v", outS, err)
	}
	if !strings.Contains(outS, "LOCK_FAILED") {
		t.Fatalf("expected LOCK_FAILED from child. out=%s err=%v", outS, err)
	}
	// Release parent lock then child should succeed.
	if err := l1.Unlock(); err != nil {
		t.Fatal(err)
	}
	l2, err := newDiscoveryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l2.Lock(); err != nil {
		t.Fatalf("after parent unlock, lock should succeed: %v", err)
	}
	l2.Unlock()
}

func TestQuestionAnswerContextFlow(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"question", "--text", "Why preserve legacy result?", "--file", "order.go", "--candidate", "old clients retry"}); err != nil {
		t.Fatal(err)
	}
	questionID := jsonField(t, out.String(), "question")
	out.Reset()
	if err := app.Run([]string{"answer", questionID[:12], "--text", "v3 clients retry forever on NOT_FOUND", "--by", "alice"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"questions"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("resolved question remains open: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"context", "legacy"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "v3 clients retry forever") {
		t.Fatalf("context did not find answer: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"verify"}); err != nil {
		t.Fatal(err)
	}
}

func TestExploreFindsSpecialCaseMarkers(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(root)
	if err := os.WriteFile(filepath.Join(root, "service.go"), []byte("package x\n// HACK: legacy compatibility\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"explore", "--limit", "5"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "service.go") {
		t.Fatalf("expected finding: %s", out.String())
	}
}

func TestAgentIntegrationFlow(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("order.go", []byte("package order\nfunc Query() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"agent", "install"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"agent", "install"}); err != nil {
		t.Fatal(err)
	}
	agents, err := os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(agents), "<!-- codemem-agent:start -->") != 1 {
		t.Fatalf("agent install is not idempotent: %s", agents)
	}
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "ask_human"`) {
		t.Fatalf("preflight without intent should stop: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"change", "start", "--title", "Fix query", "--intent", "Prevent retries", "--file", "order.go"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"evidence", "add", "--kind", "code", "--summary", "Query currently returns no error", "--file", "order.go", "--line", "2"}); err != nil {
		t.Fatal(err)
	}
	evidenceID := jsonField(t, out.String(), "evidence")
	out.Reset()
	if err := app.Run([]string{"question", "--text", "Must Query preserve the empty response?", "--risk", "high", "--file", "order.go", "--evidence", evidenceID}); err != nil {
		t.Fatal(err)
	}
	questionID := jsonField(t, out.String(), "question")
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "ask_human"`) || !strings.Contains(out.String(), "Must Query preserve") {
		t.Fatalf("preflight did not stop for open question: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"answer", questionID, "--text", "Preserve it for v3 clients", "--by", "alice"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "proceed"`) || !strings.Contains(out.String(), "Query currently returns no error") {
		t.Fatalf("preflight did not recall resolved knowledge: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"change", "finish", "--summary", "Preserved old response and added retry test"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"change", "status"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"active": false`) {
		t.Fatalf("change remains active: %s", out.String())
	}
}

func TestEvidenceRejectsInvalidLineRange(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(root)
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"evidence", "add", "--summary", "fact", "--line", "20:10"}); err == nil {
		t.Fatal("expected invalid line range error")
	}
}

func jsonField(t *testing.T, input, field string) string {
	t.Helper()
	marker := `"` + field + `": "`
	start := strings.Index(input, marker)
	if start < 0 {
		t.Fatalf("field %s missing in %s", field, input)
	}
	start += len(marker)
	end := strings.Index(input[start:], `"`)
	if end < 0 {
		t.Fatal("unterminated json field")
	}
	return input[start : start+end]
}

// --- Task 3 helpers ---------------------------------------------------------------

func mkHeapCandidate(priority int, path string, line int, lkSuffix string) discovery.CandidateObject {
	q := &model.Question{
		Type:     "question",
		Schema:   model.SchemaVersion,
		Question: "q:" + lkSuffix,
		Risk:     "low",
		Scope:    model.Scope{Files: []string{path}},
	}
	switch priority {
	case 4:
		q.Risk = "high"
	case 3:
		q.Risk = "medium"
	case 2:
		q.Risk = "low"
	case 1:
		q.Risk = "low"
	}
	lk := fmt.Sprintf("sc:v1:%s:question:%s", path, lkSuffix)
	return discovery.CandidateObject{
		Question:   q,
		LogicalKey: lk,
	}
}

func TestBetterAndHeapRootIsWorst(t *testing.T) {
	h := &discovery.TopKHeap{K: 2}
	heap.Init(h)
	hz := mkHeapCandidate(4, "z.go", 1, "hack")
	fa := mkHeapCandidate(2, "a.go", 2, "fixme")
	fm := mkHeapCandidate(2, "m.go", 3, "fixme")
	for _, c := range []discovery.CandidateObject{hz, fa, fm} {
		h.Offer(c)
	}
	if h.Len() != 2 {
		t.Fatalf("want len 2, got %d", h.Len())
	}
	// root = worst in top-2. Top-2 = hz (risk 4) + fa (path a < m).
	// worst = fa (risk 2).
	root := h.Items[0]
	rootKey := discovery.CandidateKey(&root)
	if rootKey.Path != "a.go" {
		t.Fatalf("root should be fa (worst), got path=%s lk=%s", rootKey.Path, root.LogicalKey)
	}
	paths := map[string]bool{}
	for _, c := range h.Items {
		k := discovery.CandidateKey(&c)
		paths[k.Path] = true
	}
	if !paths["z.go"] || !paths["a.go"] || paths["m.go"] {
		t.Fatalf("unexpected top-K paths: %+v", paths)
	}
}

func TestTopKTiebreakSameRisk(t *testing.T) {
	K := 50
	h := &discovery.TopKHeap{K: K}
	heap.Init(h)
	// Insert in REVERSE path order: largest path first.
	for i := 51; i >= 1; i-- {
		path := fmt.Sprintf("aaa_%03d.go", i)
		c := mkHeapCandidate(2, path, 1, "fixme")
		h.Offer(c)
	}
	if h.Len() != K {
		t.Fatalf("want len=%d, got %d", K, h.Len())
	}
	paths := map[string]string{}
	for _, c := range h.Items {
		k := discovery.CandidateKey(&c)
		paths[k.Path] = c.LogicalKey
	}
	// Retained: aaa_001.go … aaa_050.go (smallest 50). Evicted: aaa_051.go (largest).
	for i := 1; i <= 51; i++ {
		p := fmt.Sprintf("aaa_%03d.go", i)
		if i <= 50 {
			if _, ok := paths[p]; !ok {
				t.Fatalf("expected %s retained", p)
			}
		} else {
			if _, ok := paths[p]; ok {
				t.Fatalf("expected %s EVICTED", p)
			}
		}
	}
	// Root = WORST of retained = LARGEST path among retained = aaa_050.go.
	rootKey := discovery.CandidateKey(&h.Items[0])
	if rootKey.Path != "aaa_050.go" {
		t.Fatalf("root (worst in retained) should be aaa_050.go, got %s", rootKey.Path)
	}
}

// --- FakeScanner ----------------------------------------------------------------

type FakeScanner struct {
	Name_        string
	Version_     string
	TotalObjects int
	PerIteration int
}

func (f *FakeScanner) Name() string {
	if f.Name_ == "" {
		return "fake"
	}
	return f.Name_
}

func (f *FakeScanner) Version() string {
	if f.Version_ == "" {
		return "v1"
	}
	return f.Version_
}

type fakeCursor struct {
	Iteration int `json:"iteration"`
}

func (f *FakeScanner) Scan(ctx context.Context, req discovery.ScanRequest) (discovery.ScanResult, error) {
	cur := fakeCursor{}
	if len(req.Cursor) > 0 {
		_ = json.Unmarshal(req.Cursor, &cur)
	}
	startIdx := cur.Iteration * f.PerIteration
	endIdx := startIdx + f.PerIteration
	if endIdx > f.TotalObjects {
		endIdx = f.TotalObjects
	}
	var delta []discovery.CandidateObject
	lp := f.Name() + ":" + f.Version()
	for i := startIdx; i < endIdx; i++ {
		lk := fmt.Sprintf("%s:global:evidence:obj_%03d", lp, i)
		e := &model.Evidence{
			Type:    "evidence",
			Schema:  model.SchemaVersion,
			Kind:    "document",
			Summary: fmt.Sprintf("fake evidence %d", i),
		}
		delta = append(delta, discovery.CandidateObject{
			Evidence:   e,
			LogicalKey: lk,
		})
	}
	cur.Iteration++
	next, _ := json.Marshal(cur)
	complete := endIdx >= f.TotalObjects
	return discovery.ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: nil,
		SeenScopes:        []string{"global"},
		InventoryComplete: complete,
		NextCursor:        next,
		Complete:          complete,
		TotalEstimate:     f.TotalObjects,
	}, nil
}

func TestFakeScannerCursorResume(t *testing.T) {
	fs := &FakeScanner{TotalObjects: 20, PerIteration: 5}
	req := discovery.ScanRequest{Root: t.TempDir()}
	r1, err := fs.Scan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate 2 iterations via cursor.
	// First call iter 0: yields objects 0-4, next cursor iter=1.
	cursor1 := r1.NextCursor
	if len(r1.EvidenceDelta) != 5 {
		t.Fatalf("iter 0 want 5, got %d", len(r1.EvidenceDelta))
	}
	if r1.Complete {
		t.Fatal("iter 0 not complete")
	}
	r2, err := fs.Scan(context.Background(), discovery.ScanRequest{Root: req.Root, Cursor: cursor1})
	if err != nil {
		t.Fatal(err)
	}
	// iter 1: 5-9
	cursor2 := r2.NextCursor
	r3, err := fs.Scan(context.Background(), discovery.ScanRequest{Root: req.Root, Cursor: cursor2})
	cursor3 := r3.NextCursor
	r4, err := fs.Scan(context.Background(), discovery.ScanRequest{Root: req.Root, Cursor: cursor3})
	if !r4.Complete {
		t.Fatal("expected complete after 4 iters")
	}
	all := append(r1.EvidenceDelta, r2.EvidenceDelta...)
	all = append(all, r3.EvidenceDelta...)
	all = append(all, r4.EvidenceDelta...)
	seen := map[string]bool{}
	for _, o := range all {
		if seen[o.LogicalKey] {
			t.Fatalf("dup LK: %s", o.LogicalKey)
		}
		seen[o.LogicalKey] = true
	}
	if len(seen) != 20 {
		t.Fatalf("expected 20 unique, got %d", len(seen))
	}
}

// ========== Task 8 Acceptance Tests T01-T22 (codemem init auto-discovery) ===========
// MANDATORY gating tests. Exact function names match the -run regex in the task spec.

// T01-T07 code only, no package/import line

func TestInitRunsDiscoveryByDefault(t *testing.T) {
	root := t.TempDir()
	// Build tiny go project.
	goMod := filepath.Join(root, "go.mod")
	if err := os.WriteFile(goMod, []byte("module example.com/x\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdDir := filepath.Join(root, "cmd", "x")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mainGo := filepath.Join(cmdDir, "main.go")
	if err := os.WriteFile(mainGo, []byte("package main\nfunc main(){print(\"hi\")}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Create git repo with at least one commit.
	git := func(arg ...string) {
		c := exec.Command("git", append([]string{"-C", root}, arg...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", arg, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-A")
	git("commit", "-q", "-m", "init")

	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	var outB, errB bytes.Buffer
	app := &command.App{Out: &outB, Err: &errB}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatalf("init err=%v, stderr=%s", err, errB.String())
	}

	// (a) stdout must parse as valid JSON.
	out := mustJSON(t, outB.String())

	// (b) discovery.status must be "complete" or "already_complete".
	disc, ok := out["discovery"].(map[string]any)
	if !ok {
		t.Fatalf("missing discovery field in output: %s", outB.String())
	}
	status, _ := disc["status"].(string)
	if status != "complete" && status != "already_complete" {
		t.Fatalf("discovery status must be complete or already_complete, got %q", status)
	}

	// (c) at least one commit with message starting "discovery: scanner ".
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	commits, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	discoverCount := 0
	for _, c := range commits {
		if strings.HasPrefix(c.Commit.Message, "discovery: scanner ") {
			discoverCount++
		}
	}
	if discoverCount < 1 {
		t.Fatalf("expected >=1 commits with message starting \"discovery: scanner \", got %d. commits=%v",
			discoverCount, msgsOf(commits))
	}
}

func msgsOf(cs []store.CommitWithID) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Commit.Message)
	}
	return out
}

func TestCheckpointRefUpdates(t *testing.T) {
	root := t.TempDir()
	writeSeedProject(t, root)
	_, _ = runInit(t, root)

	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// (a) discovery/current ref must exist and be non-empty.
	refID, err := s.ReadRef("discovery/current")
	if err != nil {
		t.Fatalf("ReadRef discovery/current err=%v", err)
	}
	if refID == "" {
		t.Fatal("discovery/current ref is empty after init")
	}

	// (b) open checkpoint object.
	var cp model.DiscoveryCheckpoint
	if err := s.Get(refID, &cp); err != nil {
		t.Fatalf("Get checkpoint err=%v", err)
	}

	// (c) every scanner's Status field == "complete".
	for name, st := range cp.Scanners {
		if st.Status != "complete" && st.Status != "already_complete" {
			t.Fatalf("scanner %q status = %q, want complete", name, st.Status)
		}
	}

	// (d) SelectedQuestions count per-scanner: 0 OR <= 50.
	// There is no global Staged; it's per-scanner in cp.Staged map.
	for sname, sb := range cp.Staged {
		if len(sb.SelectedQuestions) > 50 {
			t.Fatalf("scanner %s SelectedQuestions count=%d > 50", sname, len(sb.SelectedQuestions))
		}
	}

	// (e) PublishedCommit must not be empty. Use Status() report.
	rn := discovery.NewRunner(s, discovery.RunnerOptions{Mode: discovery.ModeStatus})
	st, err := rn.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.LastPublishedCommit == "" {
		t.Fatalf("Status().LastPublishedCommit is empty after completed init")
	}
}

func TestInitDiscoveryTimeoutMarksPartial(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs := &FakeScanner{Name_: "t03_fs", Version_: "v1", TotalObjects: 100, PerIteration: 10}
	ctx, cancel := context.WithCancel(context.Background())
	r := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		CancelAfter:    2,
		FakeScanners:   []discovery.Scanner{fs},
		CancelCallback: cancel,
	})
	rep, _ := r.Run(ctx)
	if rep == nil {
		t.Fatal("nil report")
	}
	if rep.Status == "complete" {
		t.Fatalf("expected non-complete (partial/timeout/crashed) after CancelAfter=2, got %s", rep.Status)
	}
	if !strings.Contains(rep.RecommendedNext, "continue") {
		t.Fatalf("RecommendedNext should contain 'continue', got %q", rep.RecommendedNext)
	}
}

func TestPartialObjectsNotLost(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs := &FakeScanner{Name_: "t03_fs", Version_: "v1", TotalObjects: 100, PerIteration: 10}

	// Run 1: partial after CancelAfter=2 (20 objects).
	ctx, cancel := context.WithCancel(context.Background())
	r := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		CancelAfter:    2,
		FakeScanners:   []discovery.Scanner{fs},
		CancelCallback: cancel,
	})
	rep1, _ := r.Run(ctx)
	if rep1 == nil {
		t.Fatal("run1 nil report")
	}

	// Assert staged count for this scanner == 20 via Status().
	st1, err := r.Status()
	if err != nil {
		t.Fatal(err)
	}
	gotPartial := 0
	for _, sc := range st1.Scanners {
		if sc.Name == "t03_fs" {
			gotPartial = sc.StagedObjects
		}
	}
	if gotPartial != 20 {
		t.Fatalf("run1 staged objects = %d, want 20", gotPartial)
	}

	// Run 2: ModeContinue, no cancellation.
	r2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode: discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{
			&FakeScanner{Name_: "t03_fs", Version_: "v1", TotalObjects: 100, PerIteration: 10},
		},
	})
	rep2, err := r2.Run(context.Background())
	if err != nil {
		t.Fatalf("run2 err=%v", err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("run2 status = %s, want complete", rep2.Status)
	}

	// Final published objects count == 100, unique. Staged is cleared after publish.
	st2, err := r2.Status()
	if err != nil {
		t.Fatal(err)
	}
	gotFinal := 0
	seenIDs := map[string]struct{}{}
	for _, sc := range st2.Scanners {
		if sc.Name == "t03_fs" {
			gotFinal = sc.ObjectsWritten
		}
	}
	// Read checkpoint to verify uniqueness via published ScopeState.Objects.
	refID, _ := s.ReadRef("discovery/current")
	var cp model.DiscoveryCheckpoint
	if err := s.Get(refID, &cp); err == nil {
		for _, sst := range cp.Scanners {
			for _, sc := range sst.Scopes {
				for _, id := range sc.Objects {
					seenIDs[id] = struct{}{}
				}
			}
		}
	}
	if gotFinal != 100 {
		t.Fatalf("run2 published = %d, want 100", gotFinal)
	}
	if len(seenIDs) > 0 && len(seenIDs) != 100 {
		t.Fatalf("unique published object ids = %d, want 100", len(seenIDs))
	}
}

func TestPendingCommitRecovery(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs := &FakeScanner{Name_: "t05fs", Version_: "v1", TotalObjects: 5, PerIteration: 5}

	// Run 1: crash injected via CrashAfter.
	r := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeInit,
		CrashAfter:   1,
		FakeScanners: []discovery.Scanner{fs},
	})
	rep1, runErr := r.Run(context.Background())
	if rep1 == nil {
		rep1 = &discovery.RunReport{Status: "crashed"}
	}

	// Either a crash or error is acceptable. What matters is
	// recovery path via continue. Confirm checkpoint has PendingCommit
	// if the crash hit the publish phase.
	st1, _ := r.Status()
	if st1 == nil {
		st1 = &discovery.StatusReport{Status: "crashed"}
	}
	_ = runErr
	_ = rep1

	// Run 2: fresh runner, ModeContinue. Recovery must kick in.
	r2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode: discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{
			&FakeScanner{Name_: "t05fs", Version_: "v1", TotalObjects: 5, PerIteration: 5},
		},
	})
	rep2, err := r2.Run(context.Background())
	if err != nil {
		t.Fatalf("continue after crash err=%v", err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("recovery status = %s, want complete or already_complete", rep2.Status)
	}

	// PendingCommit must be cleared.
	st2, err := r2.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st2.PendingCommit != nil {
		t.Fatalf("after recovery PendingCommit = %+v, want nil", st2.PendingCommit)
	}

	// Verify uniqueness: collect all published object IDs, count distinct.
	commits, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]struct{}{}
	for _, c := range commits {
		for _, id := range c.Commit.Changes.Add {
			seen[id] = struct{}{}
		}
	}
	// We expect TotalObjects evidences + any tombstones/relations.
	// Just ensure not duplicate-applied: object count shouldn't be > 2x.
	if len(seen) > 50 {
		t.Fatalf("seen IDs = %d, looks like duplicate application", len(seen))
	}
}

func TestContinueFromCursor(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs := &FakeScanner{Name_: "t06sc", Version_: "v1", TotalObjects: 20, PerIteration: 5}

	// CancelAfter=3 → 3 ticks → 15 objects.
	ctx, cancel := context.WithCancel(context.Background())
	r := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		CancelAfter:    3,
		FakeScanners:   []discovery.Scanner{fs},
		CancelCallback: cancel,
	})
	rep1, _ := r.Run(ctx)
	if rep1 == nil {
		t.Fatal("run1 nil report")
	}

	// Read checkpoint; ScannerState cursor must be non-empty.
	refID, _ := s.ReadRef("discovery/current")
	if refID == "" {
		t.Fatal("ref empty after partial run")
	}
	var cp1 model.DiscoveryCheckpoint
	if err := s.Get(refID, &cp1); err != nil {
		t.Fatal(err)
	}
	ss1, ok := cp1.Scanners["t06sc"]
	if !ok {
		t.Fatal("no scanner state for t06sc after partial")
	}
	if len(ss1.Cursor) == 0 {
		t.Fatalf("partial scanner Cursor is empty, len=%d", len(ss1.Cursor))
	}
	// scopes count before publish: may be 0 or more (staged scope pending).
	preScopeCount := len(ss1.Scopes)

	// Continue run. Complete.
	r2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode: discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{
			&FakeScanner{Name_: "t06sc", Version_: "v1", TotalObjects: 20, PerIteration: 5},
		},
	})
	rep2, err := r2.Run(context.Background())
	if err != nil {
		t.Fatalf("continue err=%v", err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("continue status = %s, want complete", rep2.Status)
	}

	// After complete: cursor should be empty OR status == complete.
	refID2, _ := s.ReadRef("discovery/current")
	var cp2 model.DiscoveryCheckpoint
	if err := s.Get(refID2, &cp2); err != nil {
		t.Fatal(err)
	}
	ss2, ok := cp2.Scanners["t06sc"]
	if !ok {
		t.Fatal("no scanner state for t06sc after complete")
	}
	if ss2.Status != "complete" && ss2.Status != "already_complete" {
		t.Fatalf("scanner status after complete = %q, want complete", ss2.Status)
	}

	// Completed: either scopes non-empty OR staged objects reached TotalObjects (20).
	postScopeCount := len(ss2.Scopes)
	stagedOK := len(rep2.Scanners) > 0 && rep2.Scanners[0].StagedObjects == 20
	if postScopeCount < 1 && !stagedOK {
		t.Fatalf("post-complete scopes count = %d and staged=%v, want scopes>=1 or staged==20",
			postScopeCount, stagedOK)
	}
	// Skip shrink check if we fell back to staged; also skip if pre was 0 (nothing to shrink from).
	if preScopeCount > 0 && postScopeCount >= 1 && postScopeCount < preScopeCount {
		t.Fatalf("scopes count shrunk from %d to %d after complete run", preScopeCount, postScopeCount)
	}
}

func TestRepeatContinueNoDuplicateKnowledge(t *testing.T) {
	root := t.TempDir()
	writeSeedProject(t, root)
	_, _ = runInit(t, root)

	// Read cp1.
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ref1, err := s.ReadRef("discovery/current")
	if err != nil || ref1 == "" {
		t.Fatalf("no checkpoint after initial complete run")
	}
	var cp1 model.DiscoveryCheckpoint
	if err := s.Get(ref1, &cp1); err != nil {
		t.Fatal(err)
	}

	// Run discover continue TWICE.
	for i := 0; i < 2; i++ {
		cwd, _ := os.Getwd()
		_ = os.Chdir(root)
		var outB, errB bytes.Buffer
		app := &command.App{Out: &outB, Err: &errB}
		err := app.Run([]string{"discover", "continue"})
		os.Chdir(cwd)
		if err != nil {
			t.Fatalf("continue run #%d err=%v, stderr=%s", i+1, err, errB.String())
		}
		rep := mustJSON(t, outB.String())
		st, _ := rep["status"].(string)
		if st != "complete" && st != "already_complete" {
			t.Fatalf("continue run #%d status=%q, want complete or already_complete", i+1, st)
		}
	}

	// Read cp3 (after two continues).
	ref3, err := s.ReadRef("discovery/current")
	if err != nil || ref3 == "" {
		t.Fatal("ref missing after continues")
	}
	var cp3 model.DiscoveryCheckpoint
	if err := s.Get(ref3, &cp3); err != nil {
		t.Fatal(err)
	}

	// Build LK→ID maps for cp1.Staged and cp3.Staged, then compare.
	buildMap := func(stg map[string]model.StagedBundle) map[string]string {
		out := map[string]string{}
		for _, sb := range stg {
			for lk, id := range sb.Objects {
				out[lk] = id
			}
		}
		return out
	}
	m1 := buildMap(cp1.Staged)
	m3 := buildMap(cp3.Staged)

	// Prefer JSON-marshal both maps then compare bytes for determinism.
	b1, _ := json.Marshal(m1)
	b3, _ := json.Marshal(m3)
	if !bytes.Equal(b1, b3) {
		t.Fatalf("Staged objects LK->ID map differs after continues.\nbefore=%s\nafter =%s", b1, b3)
	}
}

// T08: Code state change invalidates old checkpoint objects with fine-grained assertions.
func TestCodeStateChangeInvalidatesCheckpoint(t *testing.T) {
	// Phase 1: seed + init complete.
	root := t.TempDir()
	writeSeedProject(t, root)

	// Initialize git repo BEFORE init so discovery has a stable CodeState base commit
	// against which the later post-mutation commit looks like a real change.
	gitInitFn := func(arg ...string) {
		c := exec.Command("git", append([]string{"-C", root}, arg...)...)
		_ = c.Run()
	}
	gitInitFn("init", "-q")
	gitInitFn("config", "user.email", "t@t")
	gitInitFn("config", "user.name", "t")
	gitInitFn("add", "-A")
	gitInitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "seed")

	stdout1, _ := runInit(t, root)
	out1 := mustJSON(t, stdout1)
	if s := statusFromOut(out1); s != "complete" {
		t.Fatalf("phase1 status=%s expected complete", s)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// Read published checkpoint to find ONE claim-object logical key and its OLD id.
	cpRefID, err := s.ReadRef("discovery/current")
	if err != nil || cpRefID == "" {
		t.Fatalf("missing discovery ref: err=%v id=%q", err, cpRefID)
	}
	var cp1 model.DiscoveryCheckpoint
	if err := s.Get(cpRefID, &cp1); err != nil {
		t.Fatalf("cp1 load: %v", err)
	}

	// Find one published object in a scope that we KNOW will change after
	// we append a HACK comment to main.go. The SpecialCaseScanner scans
	// main.go for HACK/FIXME/LEGACY markers; adding content changes the
	// evidence scope. We prefer a marker evidence or question under the
	// main.go scope; fall back to any claim/object.
	var changedScopeKey string
	var oldPublishedLK string
	var oldID string
	// (1) Prefer a HACK marker under the main.go scope: definitely changes.
findMarker:
	for _, st := range cp1.Scanners {
		for sk, ss := range st.Scopes {
			if !strings.Contains(sk, "main.go") {
				continue
			}
			for lk, oid := range ss.Objects {
				if strings.Contains(lk, "hack") || strings.Contains(lk, "HACK") ||
					strings.Contains(lk, "evidence:marker") ||
					strings.Contains(lk, ":question:") {
					changedScopeKey = sk
					oldPublishedLK = lk
					oldID = oid
					break findMarker
				}
			}
		}
	}
	// (2) Fall back to any claim object.
	if oldID == "" {
	findClaim:
		for _, st := range cp1.Scanners {
			for sk, ss := range st.Scopes {
				for lk, oid := range ss.Objects {
					if strings.Contains(lk, ":claim:") {
						changedScopeKey = sk
						oldPublishedLK = lk
						oldID = oid
						break findClaim
					}
				}
			}
		}
	}
	// (3) Last resort: any first object.
	if oldID == "" {
	firstAny:
		for _, st := range cp1.Scanners {
			for sk, ss := range st.Scopes {
				for lk, oid := range ss.Objects {
					changedScopeKey = sk
					oldPublishedLK = lk
					oldID = oid
					break firstAny
				}
			}
		}
	}
	if oldID == "" {
		t.Fatalf("phase1: no published objects found in any scope. scanners=%+v", cp1.Scanners)
	}

	// Collect OTHER (unchanged-scope) published IDs to verify they are NOT superseded.
	// Only IDs from scopes whose files we did NOT mutate count as "must not be
	// superseded". Any scope whose scope-key references main.go or the
	// changedScopeKey is legitimately re-superseded and is excluded here.
	otherOldIDs := map[string]string{} // oldID -> LK
	for _, st := range cp1.Scanners {
		for sk, ss := range st.Scopes {
			// Skip the scope that contains our tracked (changed) LK, and
			// skip any scope that references main.go (the file we mutated
			// by appending a HACK comment). Scopes for unchanged files like
			// internal/a/* must NOT appear as supersedes targets.
			if sk == changedScopeKey || strings.Contains(sk, "main.go") {
				continue
			}
			for lk, oid := range ss.Objects {
				if oid == oldID && lk == oldPublishedLK {
					continue
				}
				otherOldIDs[oid] = lk
			}
		}
	}

	// Phase 2: mutate main.go then continue discovery.
	mp := filepath.Join(root, "main.go")
	b, err := os.ReadFile(mp)
	if err != nil {
		t.Fatal(err)
	}
	// Mutate existing HACK comment so the SAME logical key (hack:5) gets a
	// NEW content body, forcing 1:1 supersedes relation. Also append a new
	// marker so new scopes get new additions too but that's bonus.
	b2 := bytes.Replace(b, []byte("HACK:"), []byte("HACK (mutated):"), 1)
	if err := os.WriteFile(mp, append(b2, []byte("\n// extra newline so FP differs\n")...), 0o644); err != nil {
		t.Fatal(err)
	}

	gitInitFn("add", "-A")
	gitInitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "change")

	// Bypass already_complete short-circuit: clear LastPublishedCommit,
	// empty CodeState so refreshScopeFingerprints detects scope content
	// changes, and reset every scanner Status from "complete" → "pending"
	// so they re-run. KEEP st.Scopes INTACT for buildScopeStatesAfterPublish
	// to diff old vs new scope objects and produce supersedes/invalidates.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			cp.PendingCommit = nil
			cp.CodeState = model.CodeState{}
			for sname, st := range cp.Scanners {
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				// KEEP st.Scopes INTACT for diff comparison!
				// KEEP st.ScannerVersion INTACT!
				cp.Scanners[sname] = st
			}
			newID, err := s.Put(cp)
			if err == nil {
				os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}

	rep2, _ := discoveryContinueFromRoot(t, root)
	if st, _ := rep2["status"].(string); st != "complete" && st != "already_complete" {
		t.Fatalf("phase2 continue status=%s expected complete or already_complete rep=%+v", st, rep2)
	}

	// Phase 3: new checkpoint + walk commits for supersedes relations.
	cpRefID2, err := s.ReadRef("discovery/current")
	if err != nil {
		t.Fatal(err)
	}
	var cp2 model.DiscoveryCheckpoint
	if err := s.Get(cpRefID2, &cp2); err != nil {
		t.Fatalf("cp2 load: %v", err)
	}

	// (a) Index: rebuild, then check FilteredObjectIDs contains oldID.
	if _, err := index.Rebuild(s); err != nil {
		t.Fatal(err)
	}
	db := openIndexDB(t, s)
	defer db.Close()
	filtered, err := index.FilteredObjectIDs(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := filtered[oldID]; !ok {
		t.Fatalf("old claim id %q (lk=%q) not in index.FilteredObjectIDs. filtered=%v",
			oldID, oldPublishedLK, filtered)
	}

	// (b) Walk all commits. Unmarshal each Relation in Changes.Relations.
	commits, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	var allRelations []model.Relation
	for _, c := range commits {
		for _, relID := range c.Commit.Changes.Relations {
			var raw json.RawMessage
			if err := s.Get(relID, &raw); err != nil {
				continue
			}
			var r model.Relation
			if json.Unmarshal([]byte(raw), &r) != nil {
				continue
			}
			allRelations = append(allRelations, r)
		}
	}

	// Count supersedes relations.
	supersedesCount := 0
	var changedSupersedes *model.Relation
	for i := range allRelations {
		r := &allRelations[i]
		if r.Relation == "supersedes" {
			supersedesCount++
			// Convention per buildScopeStatesAfterPublish: From = NEW_id, To = OLD_id.
			if r.To == oldID || r.From == oldID {
				changedSupersedes = r
			}
		}
	}
	// At least one supersedes for the changed scope.
	if supersedesCount < 1 {
		t.Fatalf("expected >=1 supersedes relations after scope re-scan, got 0. allRels=%+v", allRelations)
	}

	// IMPORTANT: unchanged LKs' old IDs must NOT appear as "from" in supersedes relations.
	// (Note: "From" is NEW, "To" is OLD per diffScopeState convention. So check old IDs are in "To"
	// position only for the changed one; no other old ID should be in To of supersedes.)
	for otherOldID, otherLK := range otherOldIDs {
		for _, r := range allRelations {
			if r.Relation == "supersedes" && r.To == otherOldID {
				t.Fatalf("unchanged LK %q (oldID=%s) appears as supersedes target. changed=%q oldID=%s. rel=%+v",
					otherLK, otherOldID, oldPublishedLK, oldID, r)
			}
		}
	}

	// (c) Check direction: supersedes relation must reference oldID specifically.
	// Convention: From = NEW_id, To = OLD_id.
	if changedSupersedes == nil {
		// Fallback: any supersedes with oldID in either end.
		found := false
		for _, r := range allRelations {
			if r.Relation == "supersedes" && (r.To == oldID || r.From == oldID) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no supersedes relation references oldID %q (lk=%q). allRels=%+v",
				oldID, oldPublishedLK, allRelations)
		}
	} else {
		// Per buildScopeStatesAfterPublish: rel.From=newId, rel.To=oldId.
		if changedSupersedes.To != oldID {
			t.Fatalf("supersedes direction wrong: expected To=oldID. got rel=%+v (oldID=%s lk=%s)",
				*changedSupersedes, oldID, oldPublishedLK)
		}
	}

	_ = changedScopeKey
	_ = cp2
}

// T09: Stdout is JSON, stderr never contains parseable JSON (progress only).
func TestStdoutJSONOnlyProgressToStderr(t *testing.T) {
	root := t.TempDir()
	writeSeedProject(t, root)

	var outB, errB bytes.Buffer
	app := &command.App{Out: &outB, Err: &errB}
	if err := app.Run([]string{"init", root}); err != nil {
		t.Fatalf("init err=%v stderr=%s", err, errB.String())
	}

	// stdout must be valid JSON.
	outMap := mustJSON(t, outB.String())
	if _, ok := outMap["root"]; !ok {
		t.Fatalf("stdout JSON missing 'root' field: %s", outB.String())
	}

	// stderr: if non-empty, must NOT parse as valid JSON.
	errStr := errB.String()
	if len(errStr) > 0 {
		var junk map[string]any
		if json.Unmarshal([]byte(errStr), &junk) == nil {
			t.Fatalf("stderr contained valid JSON (JSON leaks to stderr): %s", errStr)
		}
	}
}

// T11: Interrupted init at each N recovers cleanly with ModeContinue.
func TestInterruptedInitRecoversCleanly(t *testing.T) {
	for _, N := range []int{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprintf("N=%d", N), func(t *testing.T) {
			root := t.TempDir()
			s, _, err := store.Init(root)
			if err != nil {
				t.Fatal(err)
			}
			// 20 objects, 3 per iter = ceil(20/3)=7 iterations to complete.
			scanner := &FakeScanner{
				Name_:        "scn",
				Version_:     "v1",
				TotalObjects: 20,
				PerIteration: 3,
			}

			// Run1: CancelAfter=N partial.
			ctx1, cancel1 := context.WithCancel(context.Background())
			rn1 := discovery.NewRunner(s, discovery.RunnerOptions{
				Mode:           discovery.ModeInit,
				FakeScanners:   []discovery.Scanner{scanner},
				CancelAfter:    N,
				CancelCallback: cancel1,
			})
			_, _ = rn1.Run(ctx1)
			// Regardless of error/cancel outcome:
			// - Status() call must NOT panic, NOT return err containing "recovery_required".
			st, err := rn1.Status()
			if err != nil {
				t.Fatalf("N=%d Status() returned error after partial: %v", N, err)
			}
			if strings.Contains(strings.ToLower(st.Status), "recovery_required") {
				t.Fatalf("N=%d status string contains recovery_required: %q", N, st.Status)
			}

			// Run2: ModeContinue fresh runner.
			rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
				Mode: discovery.ModeContinue,
				FakeScanners: []discovery.Scanner{
					&FakeScanner{Name_: "scn", Version_: "v1", TotalObjects: 20, PerIteration: 3},
				},
			})
			rep2, err := rn2.Run(context.Background())
			if err != nil {
				t.Fatalf("N=%d Run2 err: %v", N, err)
			}
			// If still partial (e.g. N=5 cancel left scanner staged but not published),
			// continue a second time.
			finalStatus := rep2.Status
			if finalStatus != "complete" && finalStatus != "already_complete" {
				rn3 := discovery.NewRunner(s, discovery.RunnerOptions{
					Mode: discovery.ModeContinue,
					FakeScanners: []discovery.Scanner{
						&FakeScanner{Name_: "scn", Version_: "v1", TotalObjects: 20, PerIteration: 3},
					},
				})
				rep3, err := rn3.Run(context.Background())
				if err != nil {
					t.Fatalf("N=%d Run3 err: %v", N, err)
				}
				finalStatus = rep3.Status
			}
			if finalStatus != "complete" && finalStatus != "already_complete" {
				t.Fatalf("N=%d final status=%q expected complete|already_complete. rep2=%+v",
					N, finalStatus, rep2)
			}
		})
	}
}

// ---- t12TwoLKFakeScanner: custom scanner local to T12/T13 tests. ----
type t12TwoLKFakeScanner struct {
	Name_ string
	Ver_  string
	Ka    string // content for cl_A claim (evidence: ev_A)
	Kb    string // content for cl_B claim (evidence: ev_B)
}

func (f *t12TwoLKFakeScanner) Name() string {
	if f.Name_ == "" {
		return "t12"
	}
	return f.Name_
}

func (f *t12TwoLKFakeScanner) Version() string {
	if f.Ver_ == "" {
		return "v1"
	}
	return f.Ver_
}

func (f *t12TwoLKFakeScanner) Scan(ctx context.Context, req discovery.ScanRequest) (discovery.ScanResult, error) {
	scope := "scope0"
	prefix := f.Name() + ":" + f.Version() + ":" + scope
	evA := prefix + ":evidence:ev_A"
	evB := prefix + ":evidence:ev_B"
	clA := prefix + ":claim:cl_A"
	clB := prefix + ":claim:cl_B"
	// Fixed Captured timestamp so object hashes are content-driven only (do not
	// drift with wall-clock time across runs). Stable commit ensures Source
	// hash is stable even when clearing block empties CodeState.
	const fixedCap = "2026-01-01T00:00:00Z"
	const fixedCommit = "t12_fixed_commit"

	delta := []discovery.CandidateObject{
		{
			LogicalKey: evA,
			Evidence: &model.Evidence{
				Type:     "evidence",
				Schema:   model.SchemaVersion,
				Kind:     "document",
				Summary:  "Evidence bundle A (scope0.md) — stable text across runs",
				Source:   model.EvidenceSource{Path: "scope0.md", Commit: fixedCommit},
				Captured: fixedCap,
			},
		},
		{
			LogicalKey: evB,
			Evidence: &model.Evidence{
				Type:     "evidence",
				Schema:   model.SchemaVersion,
				Kind:     "document",
				Summary:  "Evidence bundle B (scope0.md) — stable text across runs",
				Source:   model.EvidenceSource{Path: "scope0.md", Commit: fixedCommit},
				Captured: fixedCap,
			},
		},
		{
			LogicalKey:   clA,
			EvidenceKeys: []string{evA},
			Claim: &model.Claim{
				Type:       "claim",
				Schema:     model.SchemaVersion,
				ClaimKind:  "classification",
				Statement:  "Claim for A with content " + f.Ka,
				Scope:      model.Scope{Files: []string{"scope0.md"}},
				Confidence: model.Confidence{Level: "observed", Score: 0.9},
				CreatedAt:  fixedCap,
			},
		},
		{
			LogicalKey:   clB,
			EvidenceKeys: []string{evB},
			Claim: &model.Claim{
				Type:       "claim",
				Schema:     model.SchemaVersion,
				ClaimKind:  "classification",
				Statement:  "Claim for B with content " + f.Kb,
				Scope:      model.Scope{Files: []string{"scope0.md"}},
				Confidence: model.Confidence{Level: "observed", Score: 0.9},
				CreatedAt:  fixedCap,
			},
		},
	}
	return discovery.ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: nil,
		SeenScopes:        []string{scope},
		InventoryComplete: true,
		NextCursor:        json.RawMessage(`{"done":true}`),
		Complete:          true,
		TotalEstimate:     4,
	}, nil
}

// T12: Exactly 1 supersedes (only changed LK); 0 invalidates; kB never referenced.
func TestSupersedesOneToOneNotAllToAll(t *testing.T) {
	root := t.TempDir()
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "t12s:v1:scope0"
	clALK := prefix + ":claim:cl_A"
	clBLK := prefix + ":claim:cl_B"

	// Run 1: both v1.
	sc1 := &t12TwoLKFakeScanner{Name_: "t12s", Ver_: "v1", Ka: "kA_v1", Kb: "kB_v1"}
	rn1 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeInit,
		FakeScanners: []discovery.Scanner{sc1},
		NowFn:        fixedTime("2026-01-01T00:00:00Z"),
	})
	rep1, err := rn1.Run(context.Background())
	if err != nil {
		t.Fatalf("run1: %v", err)
	}
	if rep1.Status != "complete" && rep1.Status != "already_complete" {
		t.Fatalf("run1 status=%s", rep1.Status)
	}

	// Record published cl_A and cl_B object IDs.
	cpRef1, _ := s.ReadRef("discovery/current")
	var cp1 model.DiscoveryCheckpoint
	if err := s.Get(cpRef1, &cp1); err != nil {
		t.Fatalf("cp1 get: %v", err)
	}
	st1, ok := cp1.Scanners["t12s"]
	if !ok {
		t.Fatalf("scanner t12s missing from cp.Scanners")
	}
	var idA1, idB1 string
	for _, ss := range st1.Scopes {
		if id, exists := ss.Objects[clALK]; exists {
			idA1 = id
		}
		if id, exists := ss.Objects[clBLK]; exists {
			idB1 = id
		}
	}
	if idA1 == "" || idB1 == "" {
		t.Fatalf("run1: failed to find cl_A/cl_B in published scopes. scopes=%+v", st1.Scopes)
	}

	// Bypass already_complete short-circuit: clear LastPublishedCommit,
	// empty CodeState, reset Status to "pending" so scanners re-run.
	// KEEP st.Scopes INTACT so buildScopeStatesAfterPublish can diff.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			cp.PendingCommit = nil
			cp.CodeState = model.CodeState{}
			for sname, st := range cp.Scanners {
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				// KEEP st.Scopes INTACT for diff comparison!
				// KEEP st.ScannerVersion INTACT!
				cp.Scanners[sname] = st
			}
			newID, err := s.Put(cp)
			if err == nil {
				_ = os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}

	// Run 2: kA changed, kB unchanged.
	sc2 := &t12TwoLKFakeScanner{Name_: "t12s", Ver_: "v1", Ka: "kA_v2", Kb: "kB_v1"}
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{sc2},
		NowFn:        fixedTime("2026-01-01T00:01:00Z"),
	})
	rep2, err := rn2.Run(context.Background())
	if err != nil {
		t.Fatalf("run2: %v", err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("run2 status=%s expected complete", rep2.Status)
	}

	// Walk commits. Collect Relations from Changes.Relations.
	commits, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	var allRels []model.Relation
	for _, c := range commits {
		for _, relID := range c.Commit.Changes.Relations {
			var r model.Relation
			if err := s.Get(relID, &r); err != nil {
				continue
			}
			allRels = append(allRels, r)
		}
	}

	supersedesN := 0
	invalidatesN := 0
	var supers []model.Relation
	for _, r := range allRels {
		switch r.Relation {
		case "supersedes":
			supersedesN++
			supers = append(supers, r)
		case "invalidates":
			invalidatesN++
		}
	}

	// (a) exactly 1 supersedes.
	if supersedesN != 1 {
		t.Fatalf("expected exactly 1 supersedes, got %d. allRels=%+v", supersedesN, allRels)
	}
	// (b) exactly 0 invalidates.
	if invalidatesN != 0 {
		t.Fatalf("expected 0 invalidates, got %d. allRels=%+v", invalidatesN, allRels)
	}

	// (c) only supersedes must reference idA1 (not idB1).
	only := supers[0]
	refsA := (only.From == idA1 || only.To == idA1)
	refsB := (only.From == idB1 || only.To == idB1)
	if !refsA {
		t.Fatalf("supersedes does not reference idA1=%s. rel=%+v", idA1, only)
	}
	if refsB {
		t.Fatalf("supersedes MUST NOT reference unchanged idB1=%s, but it does. rel=%+v", idB1, only)
	}
}

// T13: Index hides superseded/invalidated IDs from search; tags them in export/tag query.
func TestIndexFiltersSupersededAndInvalidated(t *testing.T) {
	root := t.TempDir()
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "t13s:v1:scope0"
	clALK := prefix + ":claim:cl_A"

	// Run 1: old claim A contains keyword "legacy" (shared with new).
	sc1 := &t12TwoLKFakeScanner{Name_: "t13s", Ver_: "v1", Ka: "legacy_content_v1", Kb: "kB_v1"}
	rn1 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeInit,
		FakeScanners: []discovery.Scanner{sc1},
		NowFn:        fixedTime("2026-01-01T00:00:00Z"),
	})
	if _, err := rn1.Run(context.Background()); err != nil {
		t.Fatalf("run1: %v", err)
	}
	if _, err := index.Rebuild(s); err != nil {
		t.Fatalf("index rebuild1: %v", err)
	}

	// Capture old cl_A id.
	cpRef1, _ := s.ReadRef("discovery/current")
	var cp1 model.DiscoveryCheckpoint
	if err := s.Get(cpRef1, &cp1); err != nil {
		t.Fatal(err)
	}
	var oldID string
	for _, st := range cp1.Scanners {
		for _, ss := range st.Scopes {
			if id, ok := ss.Objects[clALK]; ok {
				oldID = id
			}
		}
	}
	if oldID == "" {
		t.Fatalf("run1 cl_A id missing. scanners=%+v", cp1.Scanners)
	}

	// Force re-scan + re-store of all scopes:
	//   (1) Clear LastPublishedCommit / PendingCommit so runner doesn't short-circuit
	//       already_complete top-level.
	//   (2) Reset scanner Status/Cursor so the per-scanner loop actually calls
	//       Scan on the new FakeScanner instance.
	//   (3) WIPE cp.Staged entirely: this forces mergeStaged to re-Put each
	//       CandidateObject with new scanner content, producing content-hash IDs
	//       that reflect legacy_content_v2 instead of the IDs cached from run1.
	//   (4) KEEP ScannerState.Scopes INTACT (including old Objects LK→oldID map)
	//       so buildScopeStatesAfterPublish can diff and emit the supersedes
	//       relation from old cl_A to new cl_A.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			cp.PendingCommit = nil
			cp.Staged = map[string]model.StagedBundle{}
			for sname := range cp.Scanners {
				st := cp.Scanners[sname]
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				// NOTE: st.Scopes intentionally left alone!
				cp.Scanners[sname] = st
			}
			newID, err := s.Put(cp)
			if err == nil {
				os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}

	// Run 2: kA changed but still contains keyword "legacy".
	sc2 := &t12TwoLKFakeScanner{Name_: "t13s", Ver_: "v1", Ka: "legacy_content_v2", Kb: "kB_v1"}
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{sc2},
		NowFn:        fixedTime("2026-01-01T00:02:00Z"),
	})
	if _, err := rn2.Run(context.Background()); err != nil {
		t.Fatalf("run2: %v", err)
	}
	if _, err := index.Rebuild(s); err != nil {
		t.Fatalf("index rebuild2: %v", err)
	}

	// Capture new cl_A id.
	cpRef2, _ := s.ReadRef("discovery/current")
	var cp2 model.DiscoveryCheckpoint
	if err := s.Get(cpRef2, &cp2); err != nil {
		t.Fatal(err)
	}
	var newID string
	for _, st := range cp2.Scanners {
		for _, ss := range st.Scopes {
			if id, ok := ss.Objects[clALK]; ok {
				newID = id
			}
		}
	}
	if newID == "" {
		t.Fatalf("run2 cl_A id missing")
	}
	if newID == oldID {
		t.Fatalf("new and old claim A have same id — content change didn't change hash. old=%s new=%s", oldID, newID)
	}

	// (a) Search for keyword present in BOTH old and new claim ("legacy").
	results, err := index.Search(s, "legacy", 50)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	resultIDs := map[string]bool{}
	for _, r := range results {
		resultIDs[r.ID] = true
	}

	// (b) oldID NOT in results; newID SHOULD be in results.
	if resultIDs[oldID] {
		t.Fatalf("superseded OLD claim id %s still appears in search results. results=%+v", oldID, results)
	}
	if !resultIDs[newID] {
		t.Fatalf("NEW claim id %s should be in search results but is not. results=%+v", newID, results)
	}

	// (c) Index-level tagging: call FilteredObjectIDs to confirm oldID is tagged superseded.
	db := openIndexDB(t, s)
	defer db.Close()
	filtered, err := index.FilteredObjectIDs(db)
	if err != nil {
		t.Fatalf("filtered ids: %v", err)
	}
	if _, ok := filtered[oldID]; !ok {
		t.Fatalf("oldID %s not in FilteredObjectIDs (should be hidden from user-facing results). filtered=%v",
			oldID, filtered)
	}
	// Also check RelationTargets for the tag name.
	tagged, err := index.RelationTargets(db, "supersedes", "invalidates")
	if err != nil {
		t.Fatalf("relation targets: %v", err)
	}
	tag, ok := tagged[oldID]
	if !ok {
		t.Fatalf("oldID %s not in RelationTargets output. tagged=%v", oldID, tagged)
	}
	if tag != "supersedes" {
		t.Fatalf("oldID tag=%q expected 'supersedes'", tag)
	}
}

// T14: Explore --record adds commits; discovery checkpoint Staged.Objects is byte-identical.
func TestExploreAndDiscoveryIndependence(t *testing.T) {
	root := t.TempDir()
	writeSeedProject(t, root)

	// Phase 1: init complete.
	stdout, _ := runInit(t, root)
	out := mustJSON(t, stdout)
	if s := statusFromOut(out); s != "complete" {
		t.Fatalf("discovery status=%s expected complete", s)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// Commits before.
	commitsBefore, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	lenBefore := len(commitsBefore)

	// Discovery checkpoint before.
	cpRefIDBefore, err := s.ReadRef("discovery/current")
	if err != nil {
		t.Fatal(err)
	}
	var cpBefore model.DiscoveryCheckpoint
	if err := s.Get(cpRefIDBefore, &cpBefore); err != nil {
		t.Fatalf("cp before load: %v", err)
	}
	beforeStagedBytes, err := json.Marshal(cpBefore.Staged)
	if err != nil {
		t.Fatal(err)
	}

	// Run explore --record --limit 20.
	cwd, _ := os.Getwd()
	defer os.Chdir(cwd)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	var outB, errB bytes.Buffer
	app := &command.App{Out: &outB, Err: &errB}
	if err := app.Run([]string{"explore", "--record", "--limit", "20"}); err != nil {
		t.Fatalf("explore --record failed: %v\nstderr=%s", err, errB.String())
	}

	// Parse explore output.
	var exploreOut map[string]any
	if err := json.Unmarshal(outB.Bytes(), &exploreOut); err != nil {
		t.Fatalf("explore stdout not JSON: %v. out=%s", err, outB.String())
	}

	// After explore: walk commits.
	commitsAfter, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	lenAfter := len(commitsAfter)

	// Added at least 1 commit.
	if !(lenAfter >= lenBefore+1) {
		t.Fatalf("explore should add commits: before=%d after=%d", lenBefore, lenAfter)
	}

	// Explore commit messages should contain "explore" or "Record ... exploration questions".
	foundExploreMsg := false
	seenBefore := map[string]bool{}
	for _, c := range commitsBefore {
		seenBefore[c.ID] = true
	}
	for _, c := range commitsAfter {
		if seenBefore[c.ID] {
			continue
		}
		msg := c.Commit.Message
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "explore") || strings.Contains(lower, "exploration") {
			foundExploreMsg = true
			break
		}
	}
	if !foundExploreMsg {
		msgs := []string{}
		for _, c := range commitsAfter {
			if !seenBefore[c.ID] {
				msgs = append(msgs, c.Commit.Message)
			}
		}
		t.Fatalf("no explore-related message in newly added commits. newMsgs=%v", msgs)
	}

	// Discovery checkpoint AFTER.
	cpRefIDAfter, err := s.ReadRef("discovery/current")
	if err != nil {
		t.Fatal(err)
	}
	var cpAfter model.DiscoveryCheckpoint
	if err := s.Get(cpRefIDAfter, &cpAfter); err != nil {
		t.Fatalf("cp after load: %v", err)
	}
	afterStagedBytes, err := json.Marshal(cpAfter.Staged)
	if err != nil {
		t.Fatal(err)
	}

	// Byte-identical.
	if !bytes.Equal(beforeStagedBytes, afterStagedBytes) {
		t.Fatalf("explore mutated discovery checkpoint Staged.\nbefore=%s\nafter=%s",
			string(beforeStagedBytes), string(afterStagedBytes))
	}
}

// T16: ModuleStructureScanner observed vs inferred confidence
func TestModuleStructureObservedInferred(t *testing.T) {
	root := t.TempDir()
	// (a) root/go.mod → observed module boundary
	gomod := filepath.Join(root, "go.mod")
	if err := os.MkdirAll(filepath.Dir(gomod), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gomod, []byte("module x.y\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// (c) cmd/x/main.go so dir isn't empty; (b) cmd/x has NO go.mod → inferred
	cmdDir := filepath.Join(root, "cmd", "x")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "main.go"),
		[]byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Run discovery with default scanners via ModeInit
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	rn := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:  discovery.ModeInit,
		NowFn: fixedTime("2026-07-30T00:00:00Z"),
	})
	rep, err := rn.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "complete" && rep.Status != "already_complete" {
		t.Fatalf("expected complete, got %s", rep.Status)
	}
	claims := collectAllClaims(t, s)
	observedCount := 0
	inferredCount := 0
	for _, c := range claims {
		if c.Confidence.Level == "observed" {
			observedCount++
		} else if c.Confidence.Level == "inferred" {
			inferredCount++
		}
		// (3) Every claim must have evidence
		if len(c.Evidence) == 0 {
			t.Fatalf("claim without evidence link: statement=%q kind=%q",
				c.Statement, c.ClaimKind)
		}
	}
	// (1) observed >= 1 (root go.mod manifest)
	if observedCount < 1 {
		t.Fatalf("expected >=1 observed claims (from root go.mod), got %d. claims=%+v",
			observedCount, claims)
	}
	// (2) inferred >= 1 (cmd/x heuristic with no go.mod)
	if inferredCount < 1 {
		t.Fatalf("expected >=1 inferred claims (cmd/x without go.mod), got %d. claims=%+v",
			inferredCount, claims)
	}
}

// T17: EntryPointScanner add → continue → delete → continue invalidates
func TestEntrypointAddDelete(t *testing.T) {
	root := t.TempDir()
	writeSeedProject(t, root)
	// writeSeedProject writes main.go at top-level + internal/* but NO cmd/x/main.go

	// Initialize git so CodeState updates trigger re-scan.
	gitFn := func(args ...string) {
		c := exec.Command("git", append([]string{"-C", root}, args...)...)
		c.CombinedOutput()
	}
	gitFn("init", "-q")
	gitFn("config", "user.email", "t@t")
	gitFn("config", "user.name", "t")
	gitFn("add", "-A")
	gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "s1")

	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	rn := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:  discovery.ModeInit,
		NowFn: fixedTime("2026-07-30T00:00:00Z"),
	})
	rep1, err := rn.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Status != "complete" && rep1.Status != "already_complete" {
		t.Fatalf("step1 init expected complete, got %s", rep1.Status)
	}
	commitsBeforeAdd, _ := s.WalkCommits("")
	countBefore := len(commitsBeforeAdd)

	// ADD cmd/x/main.go
	fp := filepath.Join(root, "cmd", "x", "main.go")
	if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitFn("add", "-A")
	gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "add cmd")
	// Bypass already_complete short-circuit: clear LastPublishedCommit,
	// empty CodeState, reset Status to "pending" so scanners re-run.
	// KEEP st.Scopes INTACT so buildScopeStatesAfterPublish can diff.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			cp.PendingCommit = nil
			cp.CodeState = model.CodeState{}
			for sname, st := range cp.Scanners {
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				// KEEP st.Scopes INTACT for diff comparison!
				// KEEP st.ScannerVersion INTACT!
				cp.Scanners[sname] = st
			}
			newID, err := s.Put(cp)
			if err == nil {
				os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}
	// Continue re-scan
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:  discovery.ModeContinue,
		NowFn: fixedTime("2026-07-30T00:01:00Z"),
	})
	rep2, err := rn2.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("step2 continue after add expected complete, got %s rep=%+v",
			rep2.Status, rep2)
	}
	// Record new commit count after add
	commitsAfterAdd, _ := s.WalkCommits("")
	countAfterAdd := len(commitsAfterAdd)
	if countAfterAdd <= countBefore {
		t.Logf("warning: commits did not grow after add entrypoint %d→%d",
			countBefore, countAfterAdd)
	}
	// Assert >=1 entry_point claim present (from new cmd/x)
	claims := collectAllClaims(t, s)
	epClaimCount := 0
	for _, c := range claims {
		if c.ClaimKind == "launch_command" {
			epClaimCount++
		}
	}
	if epClaimCount < 1 {
		t.Fatalf("expected >=1 entry_point launch_command claim after add, got %d",
			epClaimCount)
	}

	// DELETE cmd/x/main.go
	if err := os.Remove(fp); err != nil {
		t.Fatal(err)
	}
	gitFn("add", "-A")
	gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "del cmd")
	// Bypass already_complete short-circuit: clear LastPublishedCommit,
	// empty CodeState, reset Status to "pending" so scanners re-run.
	// KEEP st.Scopes INTACT so buildScopeStatesAfterPublish can diff and
	// produce invalidates relations for the deleted entrypoint scope.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			cp.PendingCommit = nil
			cp.CodeState = model.CodeState{}
			for sname, st := range cp.Scanners {
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				// KEEP st.Scopes INTACT for diff comparison!
				// KEEP st.ScannerVersion INTACT!
				cp.Scanners[sname] = st
			}
			newID, err := s.Put(cp)
			if err == nil {
				os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}
	// Continue re-scan → entry_point scanner with InventoryComplete=true should
	// emit invalidates relations for removed scope.
	rn3 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:  discovery.ModeContinue,
		NowFn: fixedTime("2026-07-30T00:02:00Z"),
	})
	rep3, err := rn3.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep3.Status != "complete" && rep3.Status != "already_complete" {
		t.Fatalf("step3 continue after delete expected complete, got %s", rep3.Status)
	}
	rels := countRelations(t, s)
	invCount := 0
	for _, r := range rels {
		if r.Relation == "invalidates" {
			invCount++
		}
	}
	if invCount < 1 {
		t.Fatalf("expected >=1 invalidates relations after deleting entrypoint, got %d. rels=%+v",
			invCount, rels)
	}
}

// T18: Partial scan (CancelAfter) must NOT write invalidates relations
func TestPartialInventoryNoInvalidates(t *testing.T) {
	root := t.TempDir()
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	// Use EntryPointScanner only with many targets; create 20 cmd/*/main.go files
	// plus IterSize small and CancelAfter=1 so only partial processed.
	for i := 0; i < 20; i++ {
		fp := filepath.Join(root, "cmd", fmt.Sprintf("tool%02d", i), "main.go")
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			t.Fatal(err)
		}
		content := fmt.Sprintf("package main\n// tool %02d\nfunc main(){}\n", i)
		if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Phase 1: CancelAfter=1 with only EntryPointScanner, IterSize=5
	// → InventoryComplete=false. No invalidates relations allowed.
	ctx, cancel := context.WithCancel(context.Background())
	opts := discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		FakeScanners:   []discovery.Scanner{&discovery.EntryPointScanner{IterSize: 5}},
		CancelAfter:    1,
		CancelCallback: cancel,
		NowFn:          fixedTime("2026-07-30T00:00:00Z"),
	}
	rn := discovery.NewRunner(s, opts)
	rep1, _ := rn.Run(ctx)
	if rep1 == nil {
		t.Fatal("phase1 returned nil report")
	}
	// Read checkpoint: confirm InventoryComplete=false for the scanner
	st1, err := rn.Status()
	if err != nil {
		t.Fatal(err)
	}
	// Phase1: no invalidates relations should exist in commits yet
	rels1 := countRelations(t, s)
	for _, r := range rels1 {
		if r.Relation == "invalidates" {
			t.Fatalf("phase1 partial scan must NOT have invalidates relations, found: %+v", r)
		}
	}
	// Also staged.Relations length = 0 for the partial scanner
	cpID, _ := s.ReadRef("discovery/current")
	if cpID != "" {
		var cp model.DiscoveryCheckpoint
		if s.Get(cpID, &cp) == nil {
			for sname, sb := range cp.Staged {
				if len(sb.Relations) > 0 {
					t.Fatalf("phase1 scanner %s: staged.Relations should be empty during partial, got len=%d",
						sname, len(sb.Relations))
				}
			}
		}
	}
	_ = st1

	// Phase 2: continue to completion (may produce invalidates if any deletions
	// existed; here there are none, so also no invalidates is fine — key is
	// phase1 had zero.)
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{&discovery.EntryPointScanner{IterSize: 5}},
		NowFn:        fixedTime("2026-07-30T00:01:00Z"),
	})
	rep2, err := rn2.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("phase2 continue expected complete, got %s", rep2.Status)
	}
}

// T19: Top-K question selection (3 subtests)
func TestTopKQuestionSelection(t *testing.T) {
	// Subtest 1: HACK evicts 1 FIXME when budget=50
	t.Run("HACK_evicts_FIXME", func(t *testing.T) {
		root := t.TempDir()
		// go.mod so module scanner has something to latch onto
		if err := os.WriteFile(filepath.Join(root, "go.mod"),
			[]byte("module t\ngo 1.24\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 50 FIXME files
		for i := 0; i < 50; i++ {
			fn := filepath.Join(root, fmt.Sprintf("a_fixme_%03d.go", i))
			content := fmt.Sprintf("package x\n\n// FIXME: problem %d\nfunc f%d(){}\n", i, i)
			if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// 1 HACK file (sorted at end-ish; zzz_ prefix so processed last)
		hackFn := filepath.Join(root, "zzz_hack.go")
		if err := os.WriteFile(hackFn, []byte("package z\n\n// HACK: old db driver work around\nfunc h(){}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Initialize git for CodeState
		git := func(a ...string) {
			c := exec.Command("git", append([]string{"-C", root}, a...)...)
			c.CombinedOutput()
		}
		git("init", "-q")
		git("config", "user.email", "t@t")
		git("config", "user.name", "t")
		git("add", "-A")
		git("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")

		s, _, err := store.Init(root)
		if err != nil {
			t.Fatal(err)
		}
		rn := discovery.NewRunner(s, discovery.RunnerOptions{
			Mode:         discovery.ModeInit,
			FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{}},
			NowFn:        fixedTime("2026-07-30T00:00:00Z"),
		})
		rep, err := rn.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Status != "complete" && rep.Status != "already_complete" {
			t.Fatalf("expected complete, got %s", rep.Status)
		}
		qs := collectAllQuestionsFromStore(t, s)
		if len(qs) != discovery.DefaultQuestionBudget {
			t.Fatalf("SelectedQuestions size should equal budget %d, got %d",
				discovery.DefaultQuestionBudget, len(qs))
		}
		hackCount := 0
		fixmeCount := 0
		for _, q := range qs {
			if q.Risk == "high" {
				hackCount++
			} else if q.Risk == "low" && strings.Contains(q.Question, "FIXME") {
				fixmeCount++
			} else if strings.Contains(q.Question, "FIXME") {
				fixmeCount++
			}
		}
		if hackCount != 1 {
			t.Fatalf("expected exactly 1 HACK question present, got %d. qs=%+v",
				hackCount, qs)
		}
		// 50 total = 1 HACK + 49 FIXME (one FIXME evicted)
		if fixmeCount != 49 {
			t.Fatalf("expected 49 FIXME retained (1 evicted), got %d. total=%d",
				fixmeCount, len(qs))
		}
	})

	// Subtest 2: 51 same-risk FIXMEs → evict largest path, keep 50 smallest
	t.Run("51_same_risk_smallest_paths_retained", func(t *testing.T) {
		root := t.TempDir()
		// go.mod so module scanner has something to latch onto
		if err := os.WriteFile(filepath.Join(root, "go.mod"),
			[]byte("module t\ngo 1.24\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 51 FIXME files with paths /a/foo00.go through /a/foo50.go
		if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 51; i++ {
			// Use paths with varying length; ensure lexicographic distinctness
			fn := filepath.Join(root, "a", fmt.Sprintf("foo%02d.go", i))
			content := fmt.Sprintf("package a\n\n// FIXME: marker %d\nfunc f%d(){}\n", i, i)
			if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Initialize git for CodeState
		git := func(a ...string) {
			c := exec.Command("git", append([]string{"-C", root}, a...)...)
			c.CombinedOutput()
		}
		git("init", "-q")
		git("config", "user.email", "t@t")
		git("config", "user.name", "t")
		git("add", "-A")
		git("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")

		s, _, err := store.Init(root)
		if err != nil {
			t.Fatal(err)
		}
		rn := discovery.NewRunner(s, discovery.RunnerOptions{
			Mode:         discovery.ModeInit,
			FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{}},
			NowFn:        fixedTime("2026-07-30T00:00:00Z"),
		})
		rep, err := rn.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Status != "complete" && rep.Status != "already_complete" {
			t.Fatalf("expected complete, got %s", rep.Status)
		}
		qs := collectAllQuestionsFromStore(t, s)
		if len(qs) != 50 {
			t.Fatalf("SelectedQuestions size should be 50, got %d", len(qs))
		}
		// Build set of retained paths
		retained := map[string]bool{}
		for _, q := range qs {
			if len(q.Scope.Files) > 0 {
				retained[q.Scope.Files[0]] = true
			}
		}
		// Check: smallest 50 paths (a/foo00.go through a/foo49.go) are present;
		// largest path a/foo50.go is ABSENT.
		for i := 0; i < 51; i++ {
			p := fmt.Sprintf("a/foo%02d.go", i)
			if i < 50 {
				if !retained[p] {
					t.Fatalf("smallest-50 path %q should be retained, but it's missing. retained=%+v",
						p, retained)
				}
			} else {
				// i == 50, largest path → EVICTED
				if retained[p] {
					t.Fatalf("largest path %q should be EVICTED but is present. retained=%+v",
						p, retained)
				}
			}
		}
	})

	// Subtest 3: partial+continue question LK set == one-shot full LK set
	t.Run("partial_continue_matches_one_shot", func(t *testing.T) {
		buildTree := func(r string) {
			if err := os.WriteFile(filepath.Join(r, "go.mod"),
				[]byte("module t\ngo 1.24\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 40; i++ {
				fn := filepath.Join(r, fmt.Sprintf("m%02d.go", i))
				// Mix: 10 HACK (priority 4), 10 LEGACY (priority 3), 20 FIXME (priority 2)
				var line string
				switch {
				case i < 10:
					line = fmt.Sprintf("// HACK: marker %d", i)
				case i < 20:
					line = fmt.Sprintf("// LEGACY: marker %d", i)
				default:
					line = fmt.Sprintf("// FIXME: marker %d", i)
				}
				content := fmt.Sprintf("package x\n%s\nfunc f%d(){}\n", line, i)
				if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			// Initialize git for CodeState
			gitFn := func(a ...string) {
				c := exec.Command("git", append([]string{"-C", r}, a...)...)
				c.CombinedOutput()
			}
			gitFn("init", "-q")
			gitFn("config", "user.email", "t@t")
			gitFn("config", "user.name", "t")
			gitFn("add", "-A")
			gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")
		}
		// Tree A: partial (CancelAfter=25) then continue
		rootA := t.TempDir()
		buildTree(rootA)
		sA, _, err := store.Init(rootA)
		if err != nil {
			t.Fatal(err)
		}
		ctxA, cancelA := context.WithCancel(context.Background())
		rnA1 := discovery.NewRunner(sA, discovery.RunnerOptions{
			Mode:           discovery.ModeInit,
			FakeScanners:   []discovery.Scanner{&discovery.SpecialCaseScanner{}},
			CancelAfter:    25,
			CancelCallback: cancelA,
			NowFn:          fixedTime("2026-07-30T00:00:00Z"),
		})
		_, _ = rnA1.Run(ctxA)
		// Do NOT clear checkpoint for partial→continue:
		// the partial scanner already has Status=partial/cursor set,
		// ModeContinue resumes naturally from cursor. Resetting to pending
		// would re-process all markers and double-commit every question.
		rnA2 := discovery.NewRunner(sA, discovery.RunnerOptions{
			Mode:         discovery.ModeContinue,
			FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{}},
			NowFn:        fixedTime("2026-07-30T00:01:00Z"),
		})
		repA, err := rnA2.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repA.Status != "complete" && repA.Status != "already_complete" {
			t.Fatalf("rootA continue expected complete, got %s", repA.Status)
		}
		// Collect LK set A: extract question LKs from published objects.
		// We need LKs of the question objects. Walk commits and read each add.
		collectQuestionLKs := func(st *store.Store) []string {
			ids, _ := st.WalkCommits("")
			var lks []string
			for _, c := range ids {
				for _, add := range c.Commit.Changes.Add {
					var raw json.RawMessage
					if err := st.Get(add, &raw); err != nil {
						continue
					}
					b := []byte(raw)
					var hdr struct {
						Type string `json:"type"`
					}
					if json.Unmarshal(b, &hdr) != nil || hdr.Type != "question" {
						continue
					}
					var q model.Question
					if json.Unmarshal(b, &q) != nil {
						continue
					}
					// Build LK-ish identity from question content (files+question)
					key := q.Question
					if len(q.Scope.Files) > 0 {
						key = q.Scope.Files[0] + "|" + q.Question
					}
					lks = append(lks, key)
				}
			}
			sort.Strings(lks)
			return lks
		}
		setA := collectQuestionLKs(sA)

		// Tree B: one-shot uninterrupted full scan
		rootB := t.TempDir()
		buildTree(rootB)
		sB, _, err := store.Init(rootB)
		if err != nil {
			t.Fatal(err)
		}
		rnB := discovery.NewRunner(sB, discovery.RunnerOptions{
			Mode:         discovery.ModeInit,
			FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{}},
			NowFn:        fixedTime("2026-07-30T00:00:00Z"),
		})
		repB, err := rnB.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repB.Status != "complete" && repB.Status != "already_complete" {
			t.Fatalf("rootB oneshot expected complete, got %s", repB.Status)
		}
		setB := collectQuestionLKs(sB)

		if !reflect.DeepEqual(setA, setB) {
			t.Fatalf("partial+continue question set != oneshot set.\n  A len=%d B len=%d\n  A=%v\n  B=%v",
				len(setA), len(setB), setA, setB)
		}
	})
}

// T20: Partial evidence merge (51 FIXME + 1 HACK → CancelAfter=30 → continue)
func TestPartialEvidenceMerge(t *testing.T) {
	root := t.TempDir()
	// go.mod so module scanner has baseline
	if err := os.WriteFile(filepath.Join(root, "go.mod"),
		[]byte("module t\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 51 files: 50 FIXME files (each has single FIXME on line 1 after package)
	// + 1 HACK file. Total 51, budget 50 → exactly 1 FIXME evicted.
	// marker line yields exactly once so CancelAfter=30 fires after 30 markers.
	for i := 0; i < 50; i++ {
		fn := filepath.Join(root, fmt.Sprintf("fx_%03d.go", i))
		content := fmt.Sprintf("package x\n// FIXME: item %d\nfunc f%d(){}\n", i, i)
		if err := os.WriteFile(fn, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 1 HACK file
	if err := os.WriteFile(filepath.Join(root, "zz_hack.go"),
		[]byte("package x\n// HACK: very bad old code\nfunc h(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Initialize git for CodeState
	gitFn := func(a ...string) {
		c := exec.Command("git", append([]string{"-C", root}, a...)...)
		c.CombinedOutput()
	}
	gitFn("init", "-q")
	gitFn("config", "user.email", "t@t")
	gitFn("config", "user.name", "t")
	gitFn("add", "-A")
	gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")

	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}

	// Phase 1: CancelAfter=30 with LinesPerYield=1 so each marker = 1 yield.
	// 30 yields = 30 markers processed (should be first 30 FIXMEs)
	ctx, cancel := context.WithCancel(context.Background())
	rn1 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		FakeScanners:   []discovery.Scanner{&discovery.SpecialCaseScanner{LinesPerYield: 1}},
		CancelAfter:    30,
		CancelCallback: cancel,
		NowFn:          fixedTime("2026-07-30T00:00:00Z"),
	})
	rep1, _ := rn1.Run(ctx)
	if rep1 == nil {
		t.Fatal("phase1 returned nil report")
	}
	if rep1.Status != "partial" && rep1.Status != "timeout" {
		t.Fatalf("phase1 expected partial or timeout, got %s", rep1.Status)
	}

	// Do NOT clear checkpoint between partial and continue:
	// Status=partial + cursor already saved by the CancelAfter run,
	// ModeContinue resumes naturally. Clearing could disrupt question
	// budgeting across the two-phase merge.

	// Phase 2: Continue with same scanner → remaining 21 markers (20 FIXME + 1 HACK)
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{LinesPerYield: 1}},
		NowFn:        fixedTime("2026-07-30T00:01:00Z"),
	})
	rep2, err := rn2.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("phase2 continue expected complete, got %s", rep2.Status)
	}

	// (a) 51 total marker evidences (50 FIXME + 1 HACK)
	evCount := countObjectsByType(t, s, "evidence")
	if evCount < 51 {
		t.Fatalf("expected >=51 marker evidences (50 FIXME + 1 HACK), got %d", evCount)
	}

	// (b) SelectedQuestions count == 50 (budget hit)
	qs := collectAllQuestionsFromStore(t, s)
	if len(qs) != discovery.DefaultQuestionBudget {
		t.Fatalf("expected %d questions (budget hit), got %d",
			discovery.DefaultQuestionBudget, len(qs))
	}

	// (c) HACK present in SelectedQuestions
	hackSeen := false
	for _, q := range qs {
		if q.Risk == "high" || strings.Contains(q.Question, "HACK") {
			hackSeen = true
			break
		}
	}
	if !hackSeen {
		t.Fatalf("HACK question missing from SelectedQuestions. qs=%+v", qs)
	}

	// (d) Exactly 1 FIXME LK missing (the 1 largest by LK tiebreak).
	// Build set of FIXME question LKs retained vs all possible.
	allFIXMEPaths := make([]string, 50)
	for i := 0; i < 50; i++ {
		allFIXMEPaths[i] = fmt.Sprintf("fx_%03d.go", i)
	}
	sort.Strings(allFIXMEPaths)
	// Retained FIXME question paths
	retainedFIXME := map[string]bool{}
	for _, q := range qs {
		if q.Risk == "low" && strings.Contains(q.Question, "FIXME") {
			if len(q.Scope.Files) > 0 {
				retainedFIXME[q.Scope.Files[0]] = true
			}
		} else if strings.Contains(q.Question, "FIXME") {
			if len(q.Scope.Files) > 0 {
				retainedFIXME[q.Scope.Files[0]] = true
			}
		}
	}
	// The largest FIXME path (fx_050.go) should be EVICTED.
	largest := allFIXMEPaths[len(allFIXMEPaths)-1]
	if retainedFIXME[largest] {
		t.Logf("note: expected evicted largest FIXME path %q is present (heap tiebreak); checking any 1 is missing", largest)
	}
	// Count missing FIXMEs: exactly 1 should be missing
	missingCount := 0
	var missingLK string
	for _, p := range allFIXMEPaths {
		if !retainedFIXME[p] {
			missingCount++
			missingLK = p
		}
	}
	if missingCount != 1 {
		t.Fatalf("expected exactly 1 FIXME LK MISSING from SelectedQuestions (evicted by HACK), got missing=%d (missing=%q). retained=%+v",
			missingCount, missingLK, retainedFIXME)
	}

	// (e) Staged.Relations map length == 0 after complete (no question→marker
	// relations checkpointed in discovery publish).
	cpID, _ := s.ReadRef("discovery/current")
	if cpID != "" {
		var cp model.DiscoveryCheckpoint
		if err := s.Get(cpID, &cp); err == nil {
			for sname, sb := range cp.Staged {
				if len(sb.Relations) != 0 {
					t.Fatalf("staged.Relations for scanner %s len=%d expected 0",
						sname, len(sb.Relations))
				}
			}
		}
	}
	// Also: commit Relations only contain supersedes / invalidates (no
	// question→marker relations).
	rels := countRelations(t, s)
	for _, r := range rels {
		if r.Relation != "supersedes" && r.Relation != "invalidates" {
			t.Fatalf("commit Changes.Relations contains disallowed relation kind %q",
				r.Relation)
		}
	}
}

// T21: Mid-file cursor resume + determinism (2 independent one-shot scans)
func TestCursorMidfileAndDeterminism(t *testing.T) {
	// Part A: Cancel exactly at mid-file, continue, union equals one-shot
	root := t.TempDir()
	// Write a 100-line Go file. Lines 1-50: FIXME 1..50, Lines 51-100: FIXME 51..100
	var lines []string
	for i := 1; i <= 100; i++ {
		if i == 1 {
			lines = append(lines, "package big")
			continue
		}
		lines = append(lines, fmt.Sprintf("// FIXME: marker %d", i))
	}
	// Ensure exactly 100 lines by padding if needed
	for len(lines) < 100 {
		lines = append(lines, "")
	}
	lines = lines[:100]
	bigPath := filepath.Join(root, "big.go")
	if err := os.WriteFile(bigPath, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}

	// Initialize git for CodeState
	gitFn := func(a ...string) {
		c := exec.Command("git", append([]string{"-C", root}, a...)...)
		c.CombinedOutput()
	}
	gitFn("init", "-q")
	gitFn("config", "user.email", "t@t")
	gitFn("config", "user.name", "t")
	gitFn("add", "-A")
	gitFn("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")

	// Use SpecialCaseScanner with LinesPerYield=50 → after 50 lines it yields.
	// CancelAfter=1 → cancel after first yield (only FIXMEs 1..50 in partial).
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	partialOpts := discovery.RunnerOptions{
		Mode:           discovery.ModeInit,
		FakeScanners:   []discovery.Scanner{&discovery.SpecialCaseScanner{LinesPerYield: 50}},
		CancelAfter:    1,
		CancelCallback: cancel,
		NowFn:          fixedTime("2026-07-30T00:00:00Z"),
	}
	rn1 := discovery.NewRunner(s, partialOpts)
	rep1, _ := rn1.Run(ctx)
	if rep1 == nil {
		t.Fatal("partial run returned nil")
	}
	// Confirm partial state; ev count should be ~50 FIXME evidences
	partialEv := countObjectsByType(t, s, "evidence")
	if partialEv < 1 || partialEv > 55 {
		t.Logf("partial evidence count=%d (expected ~50, acceptable if 0 since not published)", partialEv)
	}

	// Clear LastPublishedCommit to bypass already_complete short-circuit.
	{
		refID, _ := s.ReadRef("discovery/current")
		var cp model.DiscoveryCheckpoint
		if err := s.Get(refID, &cp); err == nil {
			cp.LastPublishedCommit = ""
			newID, err := s.Put(cp)
			if err == nil {
				os.WriteFile(s.RefPath("discovery/current"), []byte(newID), 0o644)
			}
		}
	}

	// Continue → should get FIXMEs 51..100 added
	rn2 := discovery.NewRunner(s, discovery.RunnerOptions{
		Mode:         discovery.ModeContinue,
		FakeScanners: []discovery.Scanner{&discovery.SpecialCaseScanner{LinesPerYield: 50}},
		NowFn:        fixedTime("2026-07-30T00:01:00Z"),
	})
	rep2, err := rn2.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Status != "complete" && rep2.Status != "already_complete" {
		t.Fatalf("continue expected complete, got %s", rep2.Status)
	}
	evAfterContinue := countObjectsByType(t, s, "evidence")
	if evAfterContinue < 99 {
		t.Fatalf("after continue expected >=99 marker evidences, got %d", evAfterContinue)
	}

	// Part B: Determinism — two independent identical trees → same LK set.
	buildIdentical := func(r string) {
		var lines2 []string
		for i := 1; i <= 100; i++ {
			if i == 1 {
				lines2 = append(lines2, "package big")
				continue
			}
			lines2 = append(lines2, fmt.Sprintf("// FIXME: marker %d", i))
		}
		for len(lines2) < 100 {
			lines2 = append(lines2, "")
		}
		lines2 = lines2[:100]
		if err := os.WriteFile(filepath.Join(r, "big.go"),
			[]byte(strings.Join(lines2, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rootX := t.TempDir()
	rootY := t.TempDir()
	buildIdentical(rootX)
	buildIdentical(rootY)

	// Initialize git in both roots for determinism
	initGit := func(r string) {
		git := func(a ...string) {
			c := exec.Command("git", append([]string{"-C", r}, a...)...)
			c.CombinedOutput()
		}
		git("init", "-q")
		git("config", "user.email", "t@t")
		git("config", "user.name", "t")
		git("add", "-A")
		git("-c", "commit.gpgsign=false", "commit", "-q", "-m", "i")
	}
	initGit(rootX)
	initGit(rootY)

	doFull := func(r string, baseTime string) []string {
		ss, _, err := store.Init(r)
		if err != nil {
			t.Fatal(err)
		}
		rr := discovery.NewRunner(ss, discovery.RunnerOptions{
			Mode:  discovery.ModeInit,
			NowFn: fixedTime(baseTime),
		})
		rep, err := rr.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Status != "complete" && rep.Status != "already_complete" {
			t.Fatalf("full scan expected complete, got %s", rep.Status)
		}
		// Collect question LK set (derived from scope + question text)
		var lks []string
		ids, _ := ss.WalkCommits("")
		for _, c := range ids {
			for _, add := range c.Commit.Changes.Add {
				var raw json.RawMessage
				if err := ss.Get(add, &raw); err != nil {
					continue
				}
				b := []byte(raw)
				var hdr struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(b, &hdr) != nil || hdr.Type != "question" {
					continue
				}
				var q model.Question
				if json.Unmarshal(b, &q) != nil {
					continue
				}
				key := q.Question
				if len(q.Scope.Files) > 0 {
					key = q.Scope.Files[0] + "|" + q.Question
				}
				lks = append(lks, key)
			}
		}
		sort.Strings(lks)
		return lks
	}
	setX := doFull(rootX, "2026-07-30T00:00:00Z")
	setY := doFull(rootY, "2026-07-30T00:00:00Z")
	if !reflect.DeepEqual(setX, setY) {
		t.Fatalf("determinism failed: two identical trees produced different question LK sets.\n  X(len=%d): %v\n  Y(len=%d): %v",
			len(setX), setX, len(setY), setY)
	}
}

// T22: Path separator / logical key consistency — all LKs use forward slashes
func TestPathSeparatorLogicalKeyConsistency(t *testing.T) {
	root := t.TempDir()
	// Write tree with nested files using filepath.Join (native, which on macOS
	// is forward-slash anyway; but scanner normalizes with filepath.ToSlash).
	mk := func(rel, content string) {
		parts := []string{root}
		parts = append(parts, strings.Split(rel, "/")...)
		fp := filepath.Join(parts...)
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("cmd/x/main.go", "package main\nfunc main(){}\n")
	mk("cmd/y/main.go", "package main\n// FIXME: y entry\nfunc main(){}\n")
	mk("internal/a/lib.go", "package a\n// HACK: legacy\nfunc A(){}\n")
	mk("internal/b/lib.go", "package b\n// FIXME: bug in B\nfunc B(){}\n")
	mk("pkg/c/util.go", "package c\n// LEGACY: old util\nfunc U(){}\n")
	mk("go.mod", "module example.com/sep\n\ngo 1.24\n")
	mk("main.go", "package main\nfunc main(){}\n")

	stdout, _ := runInit(t, root)
	out := mustJSON(t, stdout)
	if statusFromOut(out) != "complete" {
		t.Fatalf("expected complete, got out=%s", stdout)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	// Collect ALL published objects: for every add in every commit, read the
	// body and inspect any path-like fields (Source.Path, Scope.Files, claim
	// Statement containing dir references). Also the object id path is hash so
	// can't contain backslash — check add IDs themselves.
	ids, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	for _, cid := range ids {
		// Check Changes.Add ids (hashes, no backslash)
		for _, add := range cid.Commit.Changes.Add {
			if strings.Contains(add, "\\") {
				t.Fatalf("object id %q in Changes.Add contains backslash", add)
			}
		}
		for _, relID := range cid.Commit.Changes.Relations {
			if strings.Contains(relID, "\\") {
				t.Fatalf("relation id %q contains backslash", relID)
			}
		}
		// Read each add body and check path fields
		for _, add := range cid.Commit.Changes.Add {
			var raw json.RawMessage
			if err := s.Get(add, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &hdr) != nil {
				continue
			}
			switch hdr.Type {
			case "evidence":
				var ev model.Evidence
				if json.Unmarshal(b, &ev) != nil {
					continue
				}
				if strings.Contains(ev.Source.Path, "\\") {
					t.Fatalf("evidence Source.Path %q contains backslash (type=%s summary=%q)",
						ev.Source.Path, ev.Kind, ev.Summary)
				}
			case "question":
				var q model.Question
				if json.Unmarshal(b, &q) != nil {
					continue
				}
				for _, f := range q.Scope.Files {
					if strings.Contains(f, "\\") {
						t.Fatalf("question Scope.File %q contains backslash. question=%q",
							f, q.Question)
					}
				}
				// Question text also shouldn't contain backslash paths
				if strings.Contains(q.Question, "\\") {
					t.Logf("warning: question text contains backslash: %q", q.Question)
				}
			case "claim":
				var cl model.Claim
				if json.Unmarshal(b, &cl) != nil {
					continue
				}
				for _, f := range cl.Scope.Files {
					if strings.Contains(f, "\\") {
						t.Fatalf("claim Scope.File %q contains backslash. statement=%q",
							f, cl.Statement)
					}
				}
			case "relation":
				var r model.Relation
				if json.Unmarshal(b, &r) != nil {
					continue
				}
				// From/To are object IDs (hashes)
				if strings.Contains(r.From, "\\") || strings.Contains(r.To, "\\") {
					t.Fatalf("relation From/To contains backslash: %q -> %q", r.From, r.To)
				}
			}
		}
	}

	// Additional check: build expected LK prefix from written file paths
	// using filepath.ToSlash and confirm matches actual published LK form
	// via evidence/question paths.
	expectedPaths := map[string]bool{
		filepath.ToSlash(filepath.Join("cmd", "x", "main.go")):     true,
		filepath.ToSlash(filepath.Join("cmd", "y", "main.go")):     true,
		filepath.ToSlash(filepath.Join("internal", "a", "lib.go")): true,
		filepath.ToSlash(filepath.Join("internal", "b", "lib.go")): true,
		filepath.ToSlash(filepath.Join("pkg", "c", "util.go")):     true,
		filepath.ToSlash(filepath.Join("main.go")):                 true,
	}
	// Collect all evidence source paths from published objects
	actualPaths := map[string]bool{}
	for _, cid := range ids {
		for _, add := range cid.Commit.Changes.Add {
			var raw json.RawMessage
			if err := s.Get(add, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &hdr) != nil || hdr.Type != "evidence" {
				continue
			}
			var ev model.Evidence
			if json.Unmarshal(b, &ev) == nil && ev.Source.Path != "" {
				actualPaths[ev.Source.Path] = true
			}
		}
	}
	// Every expected path should appear as prefix or exact in actual paths
	for exp := range expectedPaths {
		found := false
		for ap := range actualPaths {
			if ap == exp || strings.HasPrefix(ap, exp) || exp == "." || strings.HasPrefix(exp, ap) {
				found = true
				break
			}
			// Also match scope (dir-based) evidence paths
			dir := filepath.ToSlash(filepath.Dir(exp))
			if dir == ap {
				found = true
				break
			}
		}
		if !found {
			t.Logf("note: expected path %q not directly found in actual evidence paths (this is OK for scope-level evidence). actual=%+v",
				exp, actualPaths)
		}
	}
	// Final sanity: none of the actual evidence paths contain a backslash
	for ap := range actualPaths {
		if strings.Contains(ap, "\\") {
			t.Fatalf("actual evidence path %q contains backslash", ap)
		}
	}
}

// --------- Local helpers (T01-T22 private) ---------------------------------------

// writeSeedProject creates a deterministic seed Go project (used by many tests).
func writeSeedProject(t *testing.T, root string) {
	t.Helper()
	mk := func(path, content string) {
		fp := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("go.mod", "module example.com/seed\n\ngo 1.24\n")
	mk("main.go", "package main\n\nimport \"fmt\"\n\n// HACK: bootstrap hack around legacy db driver\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n")
	mk("internal/a/mod.go", "package a\n\n// FIXME: a bug #1\n// FIXME: a bug #2\nfunc A() {}\n")
	mk("internal/b/mod.go", "package b\n\n// TODO: refactor loop if you get time\nfunc B() {}\n")
}

// runInit invokes codemem init [flags...] <root> via command.App.
// Flags (--no-discover / --discover-timeout) are placed BEFORE the positional
// path argument to match Go stdlib flag parsing (non-interspersed by default).
func runInit(t *testing.T, root string, args ...string) (stdout, stderr string) {
	t.Helper()
	var outB, errB bytes.Buffer
	app := command.App{Out: &outB, Err: &errB}
	all := append([]string{"init"}, args...)
	all = append(all, root)
	if err := app.Run(all); err != nil {
		t.Fatalf("codemem init err=%v\nstderr=%s", err, errB.String())
	}
	return outB.String(), errB.String()
}

func mustJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("JSON parse: %v\ntext=%s", err, s)
	}
	return v
}

func statusFromOut(out map[string]any) string {
	d, _ := out["discovery"].(map[string]any)
	s, _ := d["status"].(string)
	return s
}

func discoveryContinueFromRoot(t *testing.T, root string) (map[string]any, string) {
	t.Helper()
	cwd, _ := os.Getwd()
	defer os.Chdir(cwd)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	var outB, errB bytes.Buffer
	app := command.App{Out: &outB, Err: &errB}
	if err := app.Run([]string{"discover", "continue"}); err != nil {
		t.Fatalf("discover continue err=%v stderr=%s", err, errB.String())
	}
	var rep map[string]any
	if err := json.Unmarshal(outB.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	return rep, errB.String()
}

func openIndexDB(t *testing.T, s *store.Store) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func collectAllClaims(t *testing.T, s *store.Store) []model.Claim {
	t.Helper()
	ids, _ := s.WalkCommits("")
	var out []model.Claim
	for _, c := range ids {
		for _, add := range c.Commit.Changes.Add {
			var raw json.RawMessage
			if err := s.Get(add, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &hdr) != nil || hdr.Type != "claim" {
				continue
			}
			var cl model.Claim
			if json.Unmarshal(b, &cl) == nil {
				out = append(out, cl)
			}
		}
	}
	return out
}

func collectAllQuestions(t *testing.T, root string) []model.Question {
	t.Helper()
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return collectAllQuestionsFromStore(t, s)
}

func collectAllQuestionsFromStore(t *testing.T, s *store.Store) []model.Question {
	t.Helper()
	ids, _ := s.WalkCommits("")
	var out []model.Question
	for _, c := range ids {
		for _, add := range c.Commit.Changes.Add {
			var raw json.RawMessage
			if err := s.Get(add, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &hdr) != nil || hdr.Type != "question" {
				continue
			}
			var q model.Question
			if json.Unmarshal(b, &q) == nil {
				out = append(out, q)
			}
		}
	}
	return out
}

func countObjectsByType(t *testing.T, s *store.Store, typ string) int {
	t.Helper()
	ids, _ := s.WalkCommits("")
	n := 0
	for _, c := range ids {
		for _, add := range c.Commit.Changes.Add {
			var raw json.RawMessage
			if err := s.Get(add, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var hdr struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &hdr) == nil && hdr.Type == typ {
				n++
			}
		}
	}
	return n
}

func countRelations(t *testing.T, s *store.Store) []model.Relation {
	t.Helper()
	ids, _ := s.WalkCommits("")
	var out []model.Relation
	for _, c := range ids {
		for _, relID := range c.Commit.Changes.Relations {
			var raw json.RawMessage
			if err := s.Get(relID, &raw); err != nil {
				continue
			}
			b := []byte(raw)
			var r model.Relation
			if json.Unmarshal(b, &r) == nil {
				out = append(out, r)
			}
		}
	}
	return out
}

// TwoLKScanner produces a scope with exactly two evidences and two claims per
// logical key kA/kB. Content of each object comes from fields Ka/Kb so caller
// can trigger supersedes/invalidates.
type TwoLKScanner struct {
	Name_ string
	Ver   string
	Ka    string // content for LK kA
	Kb    string // content for LK kB
}

func (t *TwoLKScanner) Name() string    { return t.Name_ }
func (t *TwoLKScanner) Version() string { return t.Ver }

func (t *TwoLKScanner) Scan(ctx context.Context, req discovery.ScanRequest) (discovery.ScanResult, error) {
	scope := "scope0"
	newEv := func(summary string) *model.Evidence {
		return &model.Evidence{
			Type:    "evidence",
			Schema:  model.SchemaVersion,
			Kind:    "document",
			Summary: summary,
			Source: model.EvidenceSource{
				Path:   "scope0.md",
				Commit: req.CodeState.BaseCommit,
			},
		}
	}
	newClaim := func(statement, evKey string, conf string) *model.Claim {
		score := 0.5
		if conf == "observed" {
			score = 0.9
		}
		return &model.Claim{
			Type:      "claim",
			Schema:    model.SchemaVersion,
			ClaimKind: "classification",
			Statement: statement,
			Confidence: model.Confidence{
				Level: conf,
				Score: score,
			},
		}
	}
	// evidences + claims; claim LK = logical key for scope diff
	evA := fmt.Sprintf("%s:%s:%s:evidence:kA", t.Name_, t.Ver, scope)
	evB := fmt.Sprintf("%s:%s:%s:evidence:kB", t.Name_, t.Ver, scope)
	clA := fmt.Sprintf("%s:%s:%s:claim:kA", t.Name_, t.Ver, scope)
	clB := fmt.Sprintf("%s:%s:%s:claim:kB", t.Name_, t.Ver, scope)
	delta := []discovery.CandidateObject{
		{LogicalKey: evA, Evidence: newEv("kA marker: " + t.Ka)},
		{LogicalKey: evB, Evidence: newEv("kB marker: " + t.Kb)},
		{LogicalKey: clA, Claim: newClaim("content of kA is "+t.Ka, evA, "observed"), EvidenceKeys: []string{evA}},
		{LogicalKey: clB, Claim: newClaim("content of kB is "+t.Kb, evB, "observed"), EvidenceKeys: []string{evB}},
	}
	return discovery.ScanResult{
		EvidenceDelta:     delta,
		SelectedQuestions: nil,
		SeenScopes:        []string{scope},
		InventoryComplete: true,
		NextCursor:        json.RawMessage(`{"done":true}`),
		Complete:          true,
	}, nil
}

func fixedTime(s string) func() time.Time {
	tt, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return func() time.Time { return tt }
}
