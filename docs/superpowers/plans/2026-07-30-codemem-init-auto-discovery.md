# codemem init auto-discovery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Upgrade `codemem init` to auto-deposit high-value baseline knowledge on first init (directory structure scopes, entry points, special-case markers), with staged partial publishing, recoverable checkpoint, deterministic crash-safety, cross-platform lock, 1-to-1 supersedes on re-scans, CLI discover continue/status, and all **22 mandatory acceptance tests (T01–T22) + Windows build gate (T15)** passing.

**Architecture:** Pipeline model: pure Scanner interface returns CandidateObjects with stable LogicalKeys. Runner holds the only *store.Store write handle, runs scanners sequentially, stages partial results in DiscoveryCheckpoint (refs/discovery/current), and only publishes a scanner's objects to the immutable knowledge HEAD once that scanner reports Complete. On rescan, per-ScopeState.objects logical_key map enables 1:1 supersedes/invalidates. EvidenceDelta (merge, never drop) is separate from SelectedQuestions (full-snapshot replace, evict on LK mismatch). Cross-platform advisory lock + expected-old-value CAS on both refs prevent concurrent clobber. index.Search filters out superseded/invalidated targets from user-facing queries.

**Tech Stack:** Go 1.24, standard library, existing modernc.org/sqlite, golang.org/x/sys/windows (new dep, Windows-only build tag), no new non-test binaries. Single binary `codemem` for Unix and Windows.

---

## Global Constraints (INVARIANT — all tasks must satisfy)

- Go version floor: `go.mod` already declares `go 1.24`; use no features newer.
- `modernc.org/sqlite v1.38.2` already in go.mod; reuse, no new DB or SQL engine.
- **Stdout of init/discover-continue/discover-status is pure JSON only.** Progress, hints, recovery instructions to stderr exclusively. See invariant I7 / test T09.
- Canonical JSON object IDs are SHA-256. `store.Put` is the only write path for new objects.
- All new objects are plain struct → `json.Marshal` (existing `store.Put` uses canonical); `CreatedAt` / `CapturedAt` are filled **only by Runner.Publish stage**, never by scanners (keeps candidate content stable for SHA-256 deduplication across runs).
- **Deterministic output:** paths always `filepath.ToSlash()`; all arrays (EvidenceDelta, SelectedQuestions, SeenScopes, Additions, Relations) must be sorted by stable key (LogicalKey ASC or scope ASC) before returning/writing.
- **Windows build gate (T15):** `GOOS=windows GOARCH=amd64 go build ./cmd/codemem` MUST exit 0. No `syscall.Flock` or `unix.Flock` outside `lock_unix.go`. No `golang.org/x/sys/windows` import outside `lock_windows.go`.
- **22 mandatory tests (spec §8 T01–T22) + gate T15 MUST pass.** No tests marked skipped or optional. See §8 below for exact test names and assertions.
- **EvidenceKeys resolution rule (strict):** Runner resolves each candidate's EvidenceKeys from the union of (a) this batch's EvidenceDelta LK→ID, (b) checkpoint.Staged[s].Objects LK→ID, (c) published checkpoint.Scanners[s].Scopes[*].Objects LK→ID. Any unresolved key → hard error, never silent drop.
- **No question→marker relation objects.** Question evidence linkage uses Question.Evidence[] array populated from EvidenceKeys. StagedBundle.Relations contains ONLY supersedes/invalidates graph relations (enforced by invariant I14 test).

---

### File structure (before writing any task code)

| File | Role |
|---|---|
| **Modify** `internal/model/model.go` | Append `DiscoveryCheckpoint`, `ScannerState`, `ScopeState`, `ScopeFingerprint`, `StagedBundle`, `PendingCommit`, `DiscoveryTombstone`. Add `encoding/json` import. |
| **Create** `internal/discovery/better.go` | Single source of truth: `better(a,b) bool`, `RiskPriority(kind) int`, `topKHeap` (heap.Interface, root = worst candidate). |
| **Create** `internal/discovery/scanner.go` | `Scanner` interface (+ Version), `ScanRequest`, `ScanResult` (EvidenceDelta + SelectedQuestions + SeenScopes + InventoryComplete), `CandidateObject` + `EvidenceKeys`, `Runner` + `RunnerOptions` (NowFn, CancelAfter, FakeScanners, CrashAfterPut). |
| **Create** `internal/discovery/checkpoint.go` | Load/save checkpoint, refs CAS helpers, PendingCommit recovery, scope-diff 1:1 → supersedes/invalidates, fingerprint utilities (git-blob / sha256, full 64-hex), mergeStaged (evidence merge + question replace), InventoryComplete gate. |
| **Create** `internal/discovery/lock.go` | `DiscoveryLock` interface + factory, `ErrLocked`. |
| **Create** `internal/discovery/lock_unix.go` | `//go:build !windows`. syscall.Flock + LOCK_EX\|LOCK_NB. |
| **Create** `internal/discovery/lock_windows.go` | `//go:build windows`. golang.org/x/sys/windows LockFileEx with exclusive+fail-immediately. |
| **Create** `internal/discovery/modules.go` | `ModuleStructureScanner` (scanner v1). Dynamic EvidenceKeys. Root dir Evidence.Kind="git" when tracked; else "document". |
| **Create** `internal/discovery/entrypoint.go` | `EntryPointScanner` (scanner v1). Dynamic EvidenceKeys: append manifestReadsKey only if evidence exists. |
| **Create** `internal/discovery/special_case.go` | `SpecialCaseScanner` (scanner v1). Bounded top-K streaming, marker tiering, cursor saves full heap, InventoryComplete gates scope-delete. |
| **Modify** `internal/command/command.go` | `init()` add flags + dispatch. Add `discover(args)` subcommand for `continue`/`status`. Update usage string. |
| **Modify** `internal/index/index.go` | `Rebuild`/`Search` add a CTE/filter: drop any result whose object id is the target of `supersedes` or `invalidates` relation. Add helper `FilteredObjectIDs(db *sql.DB) (map[string]struct{}, error)`. |
| **Modify** `internal/command/command.go:export` loop | Prepend `**[superseded]**` / `**[invalidated]**` tag for target objects; keep history visible. |
| **Modify** `internal/command/command_test.go` | Add all T01–T22 tests + shared test fixtures (FakeScanner, ctx hooks). Keep existing tests; no removal or weakening. |
| **Modify** `go.mod` / `go.sum` | Add `golang.org/x/sys` as dep. Build-tagged; Unix path compiles with stdlib only. |

---

## Task 1: Model layer — add canonical JSON types

**Files:**
- Modify: `internal/model/model.go` (append after existing KnowledgeCommit; keep existing types untouched)
- Test: `internal/command/command_test.go` → `TestModelDiscoveryTypesRoundTrip` (T01 helper)

**Interfaces:**
- Consumes: existing `CodeState`, `Now()`, `SchemaVersion = 1`.
- Produces: structs used verbatim by `store.Put` (Go struct field order = canonical JSON key order).

- [ ] **Step 1: Write the failing test.**

Add to command_test.go:

```go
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
                            Scope: "foo.go", Algo: "sha256",
                            Hash: "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
                        },
                        Objects: map[string]string{"k1": "obj1"},
                    },
                },
            },
        },
        Staged: map[string]model.StagedBundle{
            "s2": {
                Objects: map[string]string{"e1": "oid1", "q1": "oidq1"},
                SelectedQuestions: map[string]struct{}{"q1": {}},
                Relations: map[string]string{"r1": "rid1"},
                CreatedAt: model.Now(),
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
        if err != nil { t.Fatal(err) }
        raw := map[string]any{}
        if err := json.Unmarshal(b, &raw); err != nil { t.Fatal(err) }
        if raw["type"] == nil { t.Fatalf("type missing: %s", b) }
    }
    // StagedBundle invariant: Objects LK must include every SelectedQuestions LK
    for sname, sb := range cp.Staged {
        for qlk := range sb.SelectedQuestions {
            if _, ok := sb.Objects[qlk]; !ok {
                t.Fatalf("scanner %s selected question %q not in Objects map", sname, qlk)
            }
        }
    }
}
```

- [ ] **Step 2: Run test — expect compile error (`undefined: model.DiscoveryCheckpoint`).**

```bash
go test ./internal/command -run TestModelDiscoveryTypesRoundTrip -v
```

- [ ] **Step 3: Implement model additions.**

Append to `internal/model/model.go` after `type KnowledgeCommit struct {...}`:

```go
import "encoding/json"

type DiscoveryCheckpoint struct {
    Type                string                  `json:"type"`
    Schema              int                     `json:"schema"`
    CodeState           CodeState               `json:"code_state"`
    StartedAt           string                  `json:"started_at"`
    UpdatedAt           string                  `json:"updated_at"`
    Scanners            map[string]ScannerState `json:"scanners"`
    LastPublishedCommit string                  `json:"last_published_commit,omitempty"`
    Staged              map[string]StagedBundle `json:"staged,omitempty"`
    PendingCommit       *PendingCommit          `json:"pending_commit,omitempty"`
}

type ScannerState struct {
    Status         string                `json:"status"`
    ScannerVersion string                `json:"scanner_version"`
    Cursor         json.RawMessage       `json:"cursor,omitempty"`
    Scopes         map[string]ScopeState `json:"scopes,omitempty"`
    TotalEstimate  int                   `json:"total_estimate,omitempty"`
    DurationMs     int                   `json:"duration_ms,omitempty"`
    Error          string                `json:"error,omitempty"`
}

type ScopeState struct {
    Fingerprint ScopeFingerprint  `json:"fingerprint"`
    Objects     map[string]string `json:"objects"` // logicalKey → objectID (published)
}

type ScopeFingerprint struct {
    Scope string `json:"scope"` // slash-normalized relative path
    Algo  string `json:"algo"`  // "git-blob" | "sha256"
    Hash  string `json:"hash"`  // full 64-hex
}

type StagedBundle struct {
    Objects           map[string]string    `json:"objects"`            // LK→objectID; evidence merge, never overwritten
    SelectedQuestions map[string]struct{}  `json:"selected_questions"` // full-snapshot replace set
    Relations         map[string]string    `json:"relations"`          // ONLY supersedes/invalidates; NEVER question→marker
    CreatedAt         string               `json:"created_at"`
}

type PendingCommit struct {
    CommitID     string   `json:"commit_id"`
    Additions    []string `json:"additions"`
    Relations    []string `json:"relations"`
    Message      string   `json:"message"`
    CheckpointID string   `json:"checkpoint_id"`
}

type DiscoveryTombstone struct {
    Type      string    `json:"type"`
    Schema    int       `json:"schema"`
    Reason    string    `json:"reason"` // "scope_deleted" | "scope_rescanned"
    Scanner   string    `json:"scanner"`
    CodeState CodeState `json:"code_state"`
    CreatedAt string    `json:"created_at"`
}
```

Also add `encoding/json` to the imports block of model.go.

- [ ] **Step 4: Run test — verify PASS.**

```bash
go test ./internal/command -run TestModelDiscoveryTypesRoundTrip -v
```

- [ ] **Step 5: Commit.**

```bash
git add internal/model/model.go internal/command/command_test.go
git commit -m "feat(model): add discovery checkpoint, scanner state, tombstone types"
```

---

## Task 2: Cross-platform lock (Unix + Windows build gate)

**Files:**
- Create: `internal/discovery/lock.go`, `lock_unix.go`, `lock_windows.go`
- Modify: `go.mod` / `go.sum` → add `golang.org/x/sys`
- Test: T15 (Windows build gate), T10 embedded lock contention.

- [ ] **Step 1: Write failing tests.**

```go
func TestWindowsBuildGate(t *testing.T) {
    if _, err := exec.LookPath("go"); err != nil { t.Skip("go tool missing") }
    cmd := exec.Command("go", "build", "./cmd/codemem")
    cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
    out, err := cmd.CombinedOutput()
    if err != nil {
        if bytes.Contains(out, []byte("loading module")) && bytes.Contains(out, []byte("not found")) {
            t.Skipf("module download unavailable: %s", out)
        }
        t.Fatalf("windows build gate failed: %v\n%s", err, out)
    }
    _ = os.Remove("codemem.exe")
}

func TestLockBlocksConcurrently(t *testing.T) {
    dir := t.TempDir()
    l1, err := discovery.NewLock(dir)
    if err != nil { t.Fatal(err) }
    l2, err := discovery.NewLock(dir)
    if err != nil { t.Fatal(err) }
    if err := l1.Lock(); err != nil { t.Fatal(err) }
    defer l1.Unlock()
    if err := l2.Lock(); err == nil {
        t.Fatal("second non-blocking lock expected to fail")
    }
    if err := l1.Unlock(); err != nil { t.Fatal(err) }
    if err := l2.Lock(); err != nil { t.Fatal(err) }
    l2.Unlock()
}
```

- [ ] **Step 2: Run tests — expect compile error (package discovery doesn't exist).**

- [ ] **Step 3: Implement lock files.**

lock.go:
```go
package discovery

import (
    "errors"
    "os"
    "path/filepath"
)

var ErrLocked = errors.New("another discovery process is running (lock held)")

type Lock interface {
    Lock() error
    Unlock() error
}

func NewLock(dir string) (Lock, error) {
    lockDir := filepath.Join(dir, ".codemem", "locks")
    if err := os.MkdirAll(lockDir, 0o755); err != nil { return nil, err }
    path := filepath.Join(lockDir, "discovery.lock")
    f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
    if err != nil { return nil, err }
    return &fileLock{f: f}, nil
}
```

lock_unix.go (`//go:build !windows`):
```go
//go:build !windows

package discovery

import (
    "os"
    "syscall"
)

type fileLock struct{ f *os.File }

func (l *fileLock) Lock() error {
    err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
    if err != nil {
        _ = l.f.Close()
        if err == syscall.EWOULDBLOCK { return ErrLocked }
        return err
    }
    return nil
}

func (l *fileLock) Unlock() error {
    err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
    cerr := l.f.Close()
    if err != nil { return err }
    return cerr
}
```

lock_windows.go (`//go:build windows`):
```go
//go:build windows

package discovery

import (
    "os"
    "unsafe"

    "golang.org/x/sys/windows"
)

type fileLock struct{ f *os.File }

func (l *fileLock) Lock() error {
    var ov windows.Overlapped
    const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
    // lock entire file: len=max uint64 split into low/high 32-bit
    err := windows.LockFileEx(windows.Handle(l.f.Fd()), flags, 0, 0xFFFFFFFF, 0xFFFFFFFF, &ov)
    if err != nil {
        _ = l.f.Close()
        if err == windows.ERROR_LOCK_VIOLATION { return ErrLocked }
        return err
    }
    return nil
}

func (l *fileLock) Unlock() error {
    var ov windows.Overlapped
    err := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 0xFFFFFFFF, 0xFFFFFFFF, &ov)
    cerr := l.f.Close()
    if err != nil { return err }
    return cerr
}
```

Add dep:
```bash
go mod edit -require=golang.org/x/sys@v0.34.0
go mod tidy
```

- [ ] **Step 4: Run tests + Windows gate.**

```bash
go test ./internal/command -run "TestLockBlocksConcurrently" -v
go test ./internal/command -run "TestWindowsBuildGate" -v
```

Expected: both PASS. Windows gate verifies no `syscall.Flock` on public paths.

- [ ] **Step 5: Commit.**

```bash
git add go.mod go.sum internal/discovery/lock.go internal/discovery/lock_unix.go internal/discovery/lock_windows.go internal/command/command_test.go
git commit -m "feat(discovery): cross-platform advisory lock for discovery runner"
```

---

## Task 3: Scanner interface + Candidate + better()/topKHeap + Runner skeleton

**Files:**
- Create: `internal/discovery/scanner.go`, `internal/discovery/better.go`
- Test: command_test.go → FakeScanner + TestFakeScannerCursorResume + T19 (heap tie-break + HACK-evicts-FIXME subtests) + T20 (partial evidence)

**Core interfaces (EXACT — do not deviate):**

```go
// CandidateObject: scanner output, never contains CreatedAt/CapturedAt
type CandidateObject struct {
    Claim        *model.Claim
    Evidence     *model.Evidence
    Question     *model.Question
    Relation     *model.Relation
    LogicalKey   string   // scanner:version:scope:kind:suffix, paths ToSlash()
    EvidenceKeys []string // Runner resolves via strict 3-source union
}

// ScanResult: EvidenceDelta = merge-increment; SelectedQuestions = full-snapshot replace
type ScanResult struct {
    EvidenceDelta     []CandidateObject // sorted by LK; NEVER dropped in runner merge
    SelectedQuestions []CandidateObject // sorted by better DESC; full snapshot, replace
    SeenScopes        []string          // sorted, slash-normalized
    InventoryComplete bool              // gates scope-delete inference
    NextCursor        json.RawMessage
    Complete          bool
    TotalEstimate     int
}

type ScanRequest struct {
    Root            string
    CodeState       model.CodeState
    Cursor          json.RawMessage
    CompletedScopes []ScopeFingerprint
}

type Scanner interface {
    Name() string
    Version() string
    Scan(context.Context, ScanRequest) (ScanResult, error)
}
```

**better() + heap invariant (EXACT — single source of truth):**
- `RiskPriority(HACK)=4, LEGACY/COMPAT/risky-TODO=3, FIXME=2, TODO-evidence-only=0`
- `better(a,b)` returns true iff a is STRICTLY BETTER: risk DESC, path ASC, line ASC, LK ASC
- `topKHeap implements heap.Interface` with `Less(i,j) = better(heap[j], heap[i])` → root = WORST in current K
- Replacement condition: `better(candidate, heap[0])` → Pop+Push.

- [ ] **Step 1: Write failing tests.**

```go
func TestBetterAndHeapRootIsWorst(t *testing.T) {
    // K=2; insert HACK(path z), FIXME(path a), FIXME(path m).
    // Final top-2 = HACK(z) + FIXME(a); root = FIXME(a) (worst of the two).
    h := &discovery.TopKHeap{K: 2}
    heap.Init(h)
    hz := mkMarker(t, "hack", "z.go", 1)
    fa := mkMarker(t, "fixme", "a.go", 2)
    fm := mkMarker(t, "fixme", "m.go", 3)
    for _, m := range []discovery.Marker{hz, fa, fm} {
        q := mkQFromMarker(t, m)
        if h.Len() < h.K || better(q, (*h)[0]) {
            if h.Len() == h.K { heap.Pop(h) }
            heap.Push(h, q)
        }
    }
    if h.Len() != 2 { t.Fatalf("len=%d", h.Len()) }
    // root (worst) must be FIXME(a) — higher path a < m so a has better path, but both FIXME same risk.
    // Actually tie-break: same risk → path ASC better. So better(FIXME(a), FIXME(m)) = true.
    // Root = worst → FIXME(m) NOT in heap! Final top: HACK(z) + FIXME(a).
    // Worse of the two: FIXME(a) (risk 2 < HACK's risk 4). Root = FIXME(a).
    root := (*h)[0]
    if !strings.Contains(root.LogicalKey, "a.go") {
        t.Fatalf("expected root=worst=FIXME(a.go), got LK=%s", root.LogicalKey)
    }
    // Verify both present
    var gotHACK, gotFIXMEA bool
    for _, e := range *h {
        if strings.Contains(e.LogicalKey, "hack") && strings.Contains(e.LogicalKey, "z.go") { gotHACK = true }
        if strings.Contains(e.LogicalKey, "fixme") && strings.Contains(e.LogicalKey, "a.go") { gotFIXMEA = true }
    }
    if !gotHACK || !gotFIXMEA { t.Fatal("missing entries") }
}

func TestTopKTiebreakSameRisk(t *testing.T) {
    // T19 subtest 2: K=50, 51 input same risk, paths scanned REVERSE lex order
    // Output: 50 retained are the LEX SMALLEST 50; root is the LARGEST among retained (worst of best-50)
    K := 50
    h := &discovery.TopKHeap{K: K}
    heap.Init(h)
    // Insert in reverse path order: zzz_050.go, ..., aaa_001.go
    for i := 51; i >= 1; i-- {
        m := mkMarker(t, "fixme", fmt.Sprintf("aaa_%03d.go", i), 1)
        q := mkQFromMarker(t, m)
        if h.Len() < h.K || discovery.Better(q, (*h)[0]) {
            if h.Len() == h.K { heap.Pop(h) }
            heap.Push(h, q)
        }
    }
    if h.Len() != K { t.Fatalf("want %d got %d", K, h.Len()) }
    // Collect all paths in heap
    got := map[string]bool{}
    for _, e := range *h { got[e.LogicalKey] = true }
    // aaa_001.go (smallest) … aaa_050.go must ALL be present; aaa_051.go (largest) ABSENT
    for i := 1; i <= 51; i++ {
        lk := fmt.Sprintf("sc:v1:aaa_%03d.go:question:fixme", i)
        if i <= 50 && !got[lk] { t.Fatalf("expected %s in heap", lk) }
        if i == 51 && got[lk] { t.Fatalf("aaa_051.go must be evicted") }
    }
    // Root = WORST = LARGEST path among retained = aaa_050.go
    rootPath := logicalKeyToPath(t, (*h)[0].LogicalKey)
    if rootPath != "aaa_050.go" { t.Fatalf("root=worst should be largest retained, got %s", rootPath) }
}

func TestFakeScannerCursorResume(t *testing.T) {
    fs := &FakeScanner{TotalObjects: 20, PerIteration: 5}
    req := discovery.ScanRequest{Root: t.TempDir()}
    r1, err := fs.Scan(ctxWithCancelAfterIters(context.Background(), 2), req)
    if err != nil { t.Fatal(err) }
    if r1.Complete { t.Fatal("incomplete expected") }
    if len(r1.EvidenceDelta)+len(r1.SelectedQuestions) != 10 { t.Fatal("10 objects") }
    r2, err := fs.Scan(context.Background(), discovery.ScanRequest{Root: req.Root, Cursor: r1.NextCursor})
    if err != nil { t.Fatal(err) }
    if !r2.Complete { t.Fatal("complete on resume") }
    // union uniqueness: 20
    seen := map[string]bool{}
    for _, o := range append(r1.EvidenceDelta, r1.SelectedQuestions...) {
        seen[o.LogicalKey] = true
    }
    for _, o := range append(r2.EvidenceDelta, r2.SelectedQuestions...) {
        seen[o.LogicalKey] = true
    }
    if len(seen) != 20 { t.Fatalf("20 unique, got %d", len(seen)) }
}
```

- [ ] **Step 2: Run tests — compile errors.**

- [ ] **Step 3: Implement scanner.go + better.go.**

`better.go` exports:
```go
func RiskPriority(kind string) int // HACK=4, LEGACY/COMPAT=3, FIXME=2, TODO=0
func Better(a, b CandidateObject) bool
type TopKHeap struct { K int; Items []CandidateObject } // heap.Interface; root = worst
```

`scanner.go` defines Scanner/ScanRequest/ScanResult/CandidateObject plus Runner skeleton with:
```go
type Runner struct {
    Store    *store.Store
    Scanners []Scanner
    Options  RunnerOptions
}
type RunnerOptions struct {
    Mode         string // "init" | "continue"
    NowFn        func() time.Time
    CancelAfter  int // cancel context after N scanner ticks; -1 = never
    CrashAfter   int // panic after N Put objects in transaction (for T05/T11 tests)
    FakeScanners map[string]Scanner // override default scanners in tests
}
```

Implement `ctxWithCancelAfterIters` via context.WithCancel + test injection channel into RunnerOptions.CancelAfter.

- [ ] **Step 4: Run tests — PASS.**

```bash
go test ./internal/command -run "TestBetterAndHeapRootIsWorst|TestTopKTiebreakSameRisk|TestFakeScannerCursorResume" -v
```

- [ ] **Step 5: Commit.**

```bash
git add internal/discovery/better.go internal/discovery/scanner.go internal/command/command_test.go
git commit -m "feat(discovery): scanner interface, candidate, better+topK heap, runner skeleton"
```

---

## Task 4: Checkpoint + scope diff + mergeStaged + 2-phase publish

**Files:**
- Create: `internal/discovery/checkpoint.go`
- Test: T02 (checkpoint ref updates), T05 (pending commit recovery), T12 (1:1 supersedes), T19 subtest 1 (50 FIXME + 1 HACK), T20 (partial evidence), T21 (idempotency+determinism)

**Exported items — EXACT signatures:**

```go
type RunReport struct {
    Status           string          // complete | partial | timeout | recovery_required | already_complete
    Scanners         []ScannerReport
    StartedAt        string
    UpdatedAt        string
    PublishedCommit  string
    RecommendedNext  string
}
type ScannerReport struct {
    Name                      string
    Status                    string
    ScannerVersion            string
    ScopesProcessed           int
    ObjectsWritten            int
    StagedObjects             int
    EvidenceDeltaSize         int
    SelectedQuestionsSize     int
    TotalEstimate             int
    DurationMs                int
    Error                     string
    // For SpecialCaseScanner
    EligibleQuestionsSeen     *int   `json:"eligible_questions_seen,omitempty"`
    Truncated                 *bool  `json:"truncated,omitempty"`
    TruncatedRemaining        *int   `json:"truncated_remaining_questions,omitempty"` // null if InventoryComplete=false
    InventoryComplete         *bool  `json:"inventory_complete,omitempty"`
}
```

Runner methods:
```go
func (r *Runner) Run(ctx context.Context) (*RunReport, error)
func (r *Runner) Status() (*StatusReport, error)
```

StatusReport (read-only — NEVER writes; recovery_required returns init/continue-recommended, DOES NOT perform recovery writes):
```go
type StatusReport struct {
    Status              string                      // complete | partial | recovery_required | not_started
    CodeStateMatch      bool
    StartedAt           string
    UpdatedAt           string
    LastPublishedCommit string
    PendingCommit       *PendingCommitReport `json:"pending_commit,omitempty"`
    RecommendedCommand  string               `json:"recommended_command,omitempty"`
    Scanners            []ScannerReport
}
type PendingCommitReport struct {
    CommitID       string `json:"commit_id"`
    Message        string `json:"message"`
    AdditionsCount int    `json:"additions_count"`
    RelationsCount int    `json:"relations_count"`
}
```

**Unexported helper functions (all directly testable via Runner.Run + injected crashes):**
1. `readCheckpoint(s *store.Store) (*model.DiscoveryCheckpoint, string, error)`
2. `casDiscoveryRef(s, expectedOldID, newID string) error` → returns `ErrConcurrentUpdate`
3. `casKnowledgeHead(s, expectedOldHead, newHead string) error`
4. `scopeFingerprint(root, path string, trackedFileOnly bool) model.ScopeFingerprint` — tracked → `Algo="git-blob"`, else `Algo="sha256"`; hash full 64-hex
5. `diffScopeState(oldMap, newMap map[string]string) (supersedes []pair, invalidates []pair, onlyNew []pair)` — **per-LK 1:1**. old+new → supersedes; old-only → invalidates; new-only → onlyNew. NEVER N×M.
6. `mergeStaged(staged *model.StagedBundle, result ScanResult, batchLKToID map[string]string)` — (a) merge `EvidenceDelta`: for each newLK, if absent → add; if present → keep existing ID (no overwrite). (b) replace `SelectedQuestions` ENTIRELY with SelectedQuestions LKs: for each kept-LK → if new LK not in Objects → add from batch; for evicted LK (old selected LK not in new set) → DELETE evicted LK from staged.Objects ONLY IF it's a QUESTION LK (evidence never deleted). Relations updated ONLY by diffScopeState (supersedes/invalidates).
7. `publishScannerComplete(...)` — 2-phase publish (8-step): objects Put → commit object create (no HEAD update) → checkpoint Put (records PendingCommit) → CAS discovery ref → CAS knowledge HEAD → rebuild index.
8. `recoverPendingCommit(...)` — only in Mode=init/continue; checks checkpoint.PendingCommit then performs remaining CAS steps if needed. **NEVER called by Status().**
9. `putCandidate(store, candidate, now string) (string, error)` — fills CreatedAt/CapturedAt, then store.Put.

**Scope-delete invalidates gate (§6.3):**

```
For each scanner s:
  If result.InventoryComplete == false:
    Skip ALL scope-delete inferences; keep all old Scopes states copy-forward.
  Else:
    For every LK in old Scopes[s].Scopes not in result.SeenScopes:
      produce invalidates relation (old_published_obj_lk_id → tombstone or checkpoint-based invalidates record)
```

- [ ] **Step 1: Write failing tests (T02, T05, T12 skeletons already declared; add T19 sub 1 + T20).**

T19 sub 1: K=50, 50 FIXME first files + last 1 HACK. HACK in top-K; 1 FIXME evicted.
T20: K=50, scan 30 FIXME → CancelAfter → Continue with 20 FIXME + 1 HACK. Final 51 evidence ALL present; only 50 questions staged; HACK present; evicted FIXME question absent; staged.Relations EMPTY.
T02: full run complete, refs/discovery/current points to checkpoint whose ID matches object containing updatedAt=completedAt scopes.

- [ ] **Step 2: Compile → errors. Confirm.**

- [ ] **Step 3: Implement checkpoint.go (≈500–650 lines).**

Implement all 9 helpers + Run + Status.

**Strict 8-step publish order per complete scanner:**
1. Put all published candidate objects (evidence + claim/question + supersedes/invalidates relation bodies)
2. Assemble Additions (sorted LK→id list) and Relations (sorted)
3. Create `model.KnowledgeCommit` object WITHOUT updating HEAD; store Put only → get commitID
4. Write `checkpoint.PendingCommit = {CommitID, Additions, Relations, Message, CheckpointID=currentCP}`
5. Store Put updated checkpoint → newCPID
6. CAS `refs/discovery/current`: expected oldID = pre-write checkpoint id; new = newCPID → on fail: ErrConcurrentUpdate
7. CAS `refs/knowledge/HEAD`: expected = old HEAD; new = commitID → on fail: retry with new parent-commit chain (new commit wraps old expected-head) until success or retry-limit=fail
8. Remove PendingCommit from checkpoint; write final checkpoint → CAS discovery ref → Rebuild index

**PendingCommit recovery (only in init/continue Run(), NEVER in Status()):**
If checkpoint.PendingCommit != nil:
  a. Verify knowledge HEAD == PendingCommit.ExpectedNewHead → if already advanced → just remove PendingCommit and return; steps 1-7 already done
  b. Else → perform steps 6,7,8 with the recorded checkpoint/commit IDs; if CAS fails (concurrent), fail fast with ErrConcurrentUpdate (caller retries).

- [ ] **Step 4: Run tests.**

```bash
go test ./internal/command -run "TestCheckpointRefUpdates|TestPendingCommitRecovery|TestSupersedesOneToOneNotAllToAll|TestTopKHackBeatsEarlierFixme|TestPartialEvidencePreservesAllMarkers|TestRepeatContinueNoDuplicateKnowledge" -v -timeout 120s
```

- [ ] **Step 5: Commit.**

```bash
git add internal/discovery/checkpoint.go internal/command/command_test.go
git commit -m "feat(discovery): checkpoint CAS, scope diff 1:1, 2-phase publish, pending recovery"
```

---

## Task 5: Three default scanners

**Files:** Create modules.go, entrypoint.go, special_case.go.
**Test:** T16 (modules observed/inferred + evidence association), T17 (entrypoint add/delete), T18 (partial inventory no invalidates), T19 scanner-level (topK correct), T20, T21 (cursor mid-file), T22 (path-separator consistency + repeat scan).

### §5.1 ModuleStructureScanner

- WalkDir rooted at request.Root. SkipDir for the exact set: `.git`, `.codemem`, `vendor`, `node_modules`, `dist`, `build`, `.next`, `.turbo`.
- For each directory that contains at least one non-skip child file:
  - Evidence 1: dir snapshot. **Kind: git if using ls-files; else document.** Paths ToSlash.
  - Evidence 2: extension-counts doc (count per extension type)
  - Claim: package.language — Confidence OBSERVED if dir contains manifest file (go.mod, package.json, …); INFERRED if heuristic (cmd/*, internal/*, pkg/*, apps/*).
  - **Dynamic EvidenceKeys:** always include dirSnapshotKey; include extCountsKey if ext count > 0; include manifestReadsKey only if manifest exists.
- Scope fingerprint per dir = sorted child-name concat → sha256.

### §5.2 EntryPointScanner

- Produces for each scope (each launch target):
  - Evidence: `target:exists` (e.g., main.go found)
  - Evidence: `manifest:reads` **only if manifest was actually found & parsed (package.json.main / setup.cfg entry_points)**
  - Claim: `launch:command` — inferred. Go=go build ./cmd/<n>, JS=node <main>, py=python -m <pkg>, make default=make.
  - **Dynamic EvidenceKeys:** `keys := []string{existsKey}; if parsedManifestEvidenceExists { keys = append(keys, manifestKey) }`
- Scope fingerprint per entry = per-file tracked → git-blob; else sha256.

### §5.3 SpecialCaseScanner

- Extension whitelist: `.go, .ts, .tsx, .js, .jsx, .py, .rs, .c, .h, .cc, .cpp, .hpp, .java, .kt, .rb, .php, .swift, .cs, .md, .sh, .bash, .zsh, .yaml, .yml, .toml, .cfg, .ini, .conf`.
- **Marker tiering rules:**
  - HACK → evidence + risk=high question (priority 4)
  - LEGACY, COMPAT → evidence + risk=medium question (priority 3)
  - FIXME → evidence + risk=low question (priority 2)
  - TODO → default evidence ONLY; if line matches `(?i)(compatib|data.?loss|security|inject|auth|leak|race|deadlock|panic|crash|retry|timeout|data.?corrupt|privacy|gdpr|pii|credit.?card|ssn|password|secret|token|key.?leak|xss|sqli|csrf|deserial|overflow|integer.?overflow|buffer.?overflow|rce|command.?inject|path.?traversal|open.?redirect|ssrf|xxe|dos|denial.?of.?service|memory.?leak|segfault)` → promote to risk=medium question (priority 3)
- **Bounded top-K streaming (K=50 default):**
  - During scan: maintain `TopKHeap{K}` for question candidates; heap[0]=worst
  - Eviction: add only if `better(cand, root)` → pop+push or push
  - `EvidenceDelta`: every call returns ALL newly-visited-file marker evidences (never trimmed)
  - `SelectedQuestions`: return current TOP-K full snapshot EVERY call (not delta)
- **Cursor = heap + visited files** (not marker evidences themselves; those go to EvidenceDelta). Cursor saves: `{visited_files: [...], heap_entries: [{lk,path,line,marker}], eligible_seen: int}`.
- **InventoryComplete = false** mid-scan; only true after final file fully processed.
- **Truncated output rules:**
  - InventoryComplete=false → JSON: `{eligible_questions_seen: N, selected_questions: len(topK), truncated: len(topK)==K, truncated_remaining_questions: null, inventory_complete: false}`
  - InventoryComplete=true → truncated_remaining = max(0, eligible_seen - K).
- **Staged merge = EvidenceDelta merge + SelectedQuestions replace.**

- [ ] **Step 1: Write failing tests (T16, T17, T18, T21, T22 already declared; add body).**

```
T16 sub: module boundary = go.mod → observed, cmd/* subpackage → inferred.
T16 sub: claim Evidence[] populated with EvidenceKeys (runner populated)
T17: add main.go → entry appears; delete → invalidates.
T18: CancelAfter → InventoryComplete=false; scopes not seen in partial scan → SCOPE NOT INVALIDATED.
T21: cursor mid-file (CancelAfter at line 50 of 100 in same file); continue resumes from same line; evidence + question idempotent.
T22: On Unix, test with path containing backslash in input (Windows path): paths converted to slash; LK same for both path forms; checkpoint IDs byte-identical across Windows-style-path and Unix-style-path runs.
```

- [ ] **Step 2: Compile errors → verify.**

- [ ] **Step 3-5: Implement modules.go, entrypoint.go, special_case.go.**

special_case.go helper flow:
```
for each file in sorted-paths order:
  for each line in sorted-lines:
    match marker word
    produce marker evidence candidate (goes into EvidenceDelta batch)
    if marker tier allows question:
      eligible_seen++
      mk q candidate; if better(q, topKHeap[0]) → Pop+Push or Push
    every N lines / end-of-file → yield current batch:
      return ScanResult{EvidenceDelta, SelectedQuestions (snapshot), SeenScopes, InventoryComplete=false, NextCursor=saveHeap+Visited, Complete=false}
final: InventoryComplete=true, Complete=true.
```

All file paths in scope/LK: `filepath.ToSlash(relPath)`.

- [ ] **Step 6: Run scanner-level tests.**

```bash
go test ./internal/command -run "TestModuleStructure|TestEntrypointScanner|TestSpecialCaseScanner|TestPartialInventoryNoInvalidates|TestCursorMidfileResumption|TestPathSeparatorConsistency" -v -timeout 120s
```

- [ ] **Step 7: Commit.**

```bash
git add internal/discovery/modules.go internal/discovery/entrypoint.go internal/discovery/special_case.go internal/command/command_test.go
git commit -m "feat(discovery): three default scanners (modules, entrypoint, special-case markers)"
```

---

## Task 6: Command layer — init flags + discover continue/status

**Files:**
- Modify `internal/command/command.go` init function and Run switch.
- Test: T01, T03, T04, T06, T07, T09, T10, T14.

Command changes:

1. Imports: add `context`, `time`, `discovery` package.
2. Run switch at ~line 61: add `case "discover": return a.discover(args[1:])` before default.
3. `usage()`: append 2 lines:
   ```
   codemem discover status               Show discovery status (read-only)
   codemem discover continue             Resume an interrupted discovery run
   ```
4. **init(args):**
   - Flagset adds: `--no-discover bool`; `--discover-timeout time.Duration` (default 30s).
   - Parse.
   - If dir exists and `.codemem` present:
     - Open store; load checkpoint; if ALL scanners complete → print already_complete JSON; return 0 (idempotent).
     - If partial OR checkpoint.PendingCommit != nil → print partial JSON; STDERR single-line: `"Discovery incomplete. Run: codemem discover continue"`; return 0 (do NOT overwrite).
   - Else → `store.Init(path)` as today.
   - If `!noDiscover` AND (fresh store OR checkpoint absent) → Mode=init. Run Runner with timeout. Recovery logic handled by Runner.Run.
   - `index.Rebuild`. Output JSON: `{root, head, index, discovery: report}`.

5. **discover(args):**
   - Subcommand: `status` and `continue`.
   - `discover status [--json]`: call Runner.Status(). Always read-only → NEVER writes. If `status == recovery_required`: JSON shows `recommended_command: "codemem discover continue"`; stderr single line hint.
   - `discover continue [--discover-timeout 30s]`: Mode=continue; Run Runner → Rebuild → output JSON matching init's discovery sub-key shape. On ErrLocked → stderr lock message; return error exit. On ErrConcurrentUpdate → stderr: "Concurrent discovery update detected. Rerun." Exit 1.

- [ ] **Step 1: Add command-level test bodies for T01, T03, T04, T06, T07, T09.**

- [ ] **Step 2: Compile → error.**

- [ ] **Step 3: Edit command.go per plan above.**

- [ ] **Step 4: Run command tests.**

```bash
go test ./internal/command -run "TestInitRunsDiscoveryByDefault|TestInitDiscoveryTimeoutMarksPartial|TestPartialObjectsNotLost|TestContinueFromCursor|TestRepeatContinueNoDuplicateKnowledge|TestStdoutJSONOnlyProgressToStderr|TestConcurrentLockBlocks|TestExploreAndDiscoveryIndependence" -v -timeout 180s
```

- [ ] **Step 5: Commit.**

```bash
git add internal/command/command.go internal/command/command_test.go
git commit -m "feat(command): init auto-discover + codemem discover continue/status"
```

---

## Task 7: Index filter + export tagging for superseded/invalidated

**Files:** index.go, command.go:export loop. Test: T08 (state change + T13)

Changes:
1. Add helper `FilteredObjectIDs(db *sql.DB) (map[string]struct{}, error)` returning set of object IDs that are TARGET of any `supersedes` or `invalidates` relation row.
2. In `Search()`: after FTS results, drop any result whose ID is in the filtered set.
3. `preflight` / `context` both use index.Search today — auto inherit filtering.
4. `export` loop: for each object, if ID ∈ filtered set → prepend tag `**[superseded]**` or `**[invalidated]**` (priority supersedes > invalidates if both); keep history content visible.

- [ ] **Step 1: Write T08 + T13 tests — Runner twice with changed scope. Assertions:**
   - First run objects present in index.Search.
   - Second run (changed scope) → old object NOT in Search; new object in Search.
   - Export shows old object WITH `[superseded]` prefix.
   - Relations exactly 1 supersedes per changed-LK; 0 for unchanged LKs; 1 invalidates per dropped-LK; 0 N×M.

- [ ] **Step 2: Compile → logic fail.**

- [ ] **Step 3: Implement index + export.**

- [ ] **Step 4: Run T08 + T13.**

```bash
go test ./internal/command -run "TestCodeStateChangeInvalidatesCheckpoint|TestIndexFiltersSupersededAndInvalidated" -v -timeout 60s
```

- [ ] **Step 5: Commit.**

```bash
git add internal/index/index.go internal/command/command.go internal/command/command_test.go
git commit -m "feat(index+export): filter superseded/invalidated; tag in export"
```

---

## Task 8: Fill remaining test bodies + all 23 tests run

Test matrix (§8 spec) — **MANDATORY 22 + build gate T15**. No downgrade.

| Test | Task | Key assertions |
|---|---|---|
| T01 `TestInitRunsDiscoveryByDefault` | T6 | tiny Go project → init → status=complete; published commits present |
| T02 `TestCheckpointRefUpdates` | T4 | refs/discovery/current points to checkpoint; scanners complete; updatedAt set |
| T03 `TestInitDiscoveryTimeoutMarksPartial` | T6 | CancelAfter mid-run → JSON.status=partial; RecommendedNext=continue |
| T04 `TestPartialObjectsNotLost` | T6 | partial count == returned; evidence ids preserved across step |
| T05 `TestPendingCommitRecovery` | T4 | CrashAfter N puts → restart → recovers PendingCommit → final consistent |
| T06 `TestContinueFromCursor` | T6 | CancelAfter + Continue → completed scopes fingerprint match; continue advances |
| T07 `TestRepeatContinueNoDuplicateKnowledge` | T6 | twice full continues → checkpoint.Scopes deep-equal LK→id maps |
| T08 `TestCodeStateChangeInvalidatesCheckpoint` | T7 | scope change → re-scan → index drops old; export tags; 1:1 supersedes |
| T09 `TestStdoutJSONOnlyProgressToStderr` | T6 | stdout pure JSON; stderr contains progress lines; JSON.Unmarshal(stdout) succeeds |
| T10 `TestConcurrentLockBlocks` | T2 + T6 | two Apps same root → 2nd fails with Lock; 1st succeeds; CAS concurrent → ErrConcurrentUpdate |
| T11 `TestInterruptedInitRecoversCleanly` | T4 | SIGINT-approx via CancelAfter at 5 different positions → continue always recovers |
| T12 `TestSupersedesOneToOneNotAllToAll` | T4 | exact per-LK; 1 supersedes per changed; 1 invalidates per dropped; 0 N×M |
| T13 `TestIndexFiltersSupersededAndInvalidated` | T7 | Search returns 0 old; export contains both with tag |
| T14 `TestExploreAndDiscoveryIndependence` | T6 | init (deposit) + explore --record → both commits in WalkCommits; checkpoint untouched |
| T15 `TestWindowsBuildGate` | T2 | GOOS=windows build → exit 0; no syscall.Flock outside unix; no windows/x-sys outside windows |
| T16 `TestModuleStructureScannersObservedInferred` | T5 | modules with go.mod → observed confidence; cmd/* → inferred; claim Evidence[] non-empty (runner filled) |
| T17 `TestEntrypointAddDelete` | T5 | add main → claim+evidence exist; rm → invalidates produced on rescan |
| T18 `TestPartialInventoryNoInvalidates` | T5 | CancelAfter → InventoryComplete=false → NO scope-delete invalidates emitted |
| T19 `TestTopKQuestionSelection` | T5 | sub1: 50 FIXME + 1 HACK last → HACK in, 1 FIXME out. sub2: 51 same risk, reverse paths → smallest 50 kept; root=largest kept. sub3: CancelAfter at mid-scan top-K → Continue → final = one-shot identical |
| T20 `TestPartialEvidenceMerge` | T5 | 30 FIXME cancel → continue 20 FIXME + 1 HACK → 51 evidences ALL staged; 50 questions; HACK present; evicted FIXME question absent; staged.Relations empty |
| T21 `TestCursorMidfileAndDeterminism` | T5 | CancelAfter at line 50/100 in single 100-line file → continue yields identical final to one-shot; deterministic paths regardless WalkDir order (pre-sorted paths) |
| T22 `TestPathSeparatorLogicalKeyConsistency` | T5 | Windows `\` input → ToSlash → LK same as `/`; checkpoint byte-identical IDs |

- [ ] **Step 1: Fill all empty test bodies (skeletons only for T01–T22 were added during Tasks 1-7; ensure all assertions exist).**

- [ ] **Step 2: Run the FULL suite with verbose.**

```bash
go test ./... -timeout 300s -count=1
```

Expected: ALL pass. Manually verify T01–T22 + T15 names all appear in output with `-v` (count 23 unique test names PASSing).

- [ ] **Step 3: Manual Windows gate (standalone):**

```bash
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/codemem.exe ./cmd/codemem
rm -f /tmp/codemem.exe codemem.exe
# Expected: exit 0, no stderr.
```

- [ ] **Step 4: Any bugfixes found during suite run → git commit.** No feature expansion.

```bash
git add internal/command/command_test.go
# + any source files if fixes applied
git commit -m "test(discovery): wire full 22-test acceptance suite + bugfixes"
```

---

## Task 9: README + CLI usage verification

**Files:** README.md.

- [ ] **Step 1: Edit README.md:**
  - Quick start: after `codemem init` → append "(auto-deposits baseline knowledge; interrupted init is resumable with `codemem discover continue`)".
  - Commands: add subsection:
    ```
    codemem discover status               Show discovery status (read-only)
    codemem discover continue             Resume an interrupted discovery run
    ```
  - MVP limits: append "Discovery auto-scan uses default 30s budget per init and may be partial — progress and completion information is deterministic and resumable. Question budget is top-50 globally ranked by risk priority; default question budget and scanners may expand in future versions."

- [ ] **Step 2: Rebuild binary, run help.**

```bash
go build -o ./bin/codemem ./cmd/codemem && ./bin/codemem help
```
Expected: lines contain `codemem discover continue` and `codemem discover status`.

- [ ] **Step 3: Sanity end-to-end on a fresh minimal checkout.**

```bash
cd /tmp && rm -rf sanitytest && mkdir sanitytest && cd sanitytest
cat > go.mod <<'EOF'
module example.com/sanity
go 1.24
EOF
mkdir -p cmd/sanity
cat > cmd/sanity/main.go <<'EOF'
package main
import "fmt"
// HACK: quick entry
// FIXME: clean up
// TODO: later
func main(){ fmt.Println("ok") }
EOF
<path-to-codemem>/bin/codemem init . 2>/tmp/sanity.err > /tmp/sanity.json
echo "EXIT=$?"
cat /tmp/sanity.json | python3 -m json.tool | head -40
```

Verify: discovery.status="complete"; discovery.scanners lists 3 scanners; questions ≤ 50; HACK question appears (high risk); FIXME appears (low); TODO no question but evidence present.

- [ ] **Step 4: Commit README.**

```bash
git add README.md
git commit -m "docs: document codemem init auto-discovery + discover subcommands"
```

---

## Self-review checklist (before handing to agent executor)

1. **Spec coverage:** All 8 sections covered. §8 22 mandatory tests T01–T22 + T15 windows gate all listed with assertions.
2. **Placeholder scan:** All steps have exact code blocks or clear filenames. No "TBD", no vague "write appropriate tests".
3. **Type consistency:**
   - `StagedBundle.Objects` map LK→id (evidence merge; selected questions replace sync with deletes for evicted question LKs only).
   - `ScanResult.EvidenceDelta` / `SelectedQuestions` two fields.
   - `CandidateObject.EvidenceKeys` with strict 3-source resolve.
   - `ScopeFingerprint.Algo` ∈ {git-blob, sha256}; hash = 64-hex full.
4. **Cross-platform:** lock build tags correct; windows gate T15 compiles full binary.
5. **Transaction order (8-step 2-phase publish):** explicitly listed in Task 4 step 3. Status() read-only with recovery_required but NO writes.
6. **InventoryComplete gate on scope-delete:** Task 5 T18 forces the gate to be exercised.
7. **Heap invariant (root = worst) + better() single source of truth** in Task 3 with tests T19 sub1 + sub2.
8. **No question→marker relation objects** enforced by T20 asserting staged.Relations empty on pure marker scan.

Plan has no gaps against design spec. Proceed to TDD execution (Task 1 onwards).
