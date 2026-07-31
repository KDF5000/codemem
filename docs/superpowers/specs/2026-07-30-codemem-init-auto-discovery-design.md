# codemem init auto-discovery Design Spec

> **Date:** 2026-07-30 (finalized §4-§5 corrections applied)
> **Scope:** First MVP iteration of codemem init + codemem discover. Covers only:
> directory structure, entry points, and special-case markers (TODO/FIXME/HACK/LEGACY/COMPAT).
> Additional scanners (README, git facts, config/conventions) explicitly deferred to v2.
> **Key contract on confidence (mixed observed + inferred, strategy A):**
> evidence = observed always; claims backed by manifest/git ls-files = observed (score 0.9);
> classificatory or heuristic claims = inferred (score 0.5).

## 1. Problem & success criteria

### 1.1 Problem

`codemem init` today creates only empty directory scaffolding + initial empty knowledge
commit. The very first `codemem preflight` or `codemem context` returns empty results
because nothing has ever been deposited into the knowledge graph. A new user / coding
agent gets zero baseline knowledge about the project even though the code is right
there on disk.

### 1.2 Success criteria

After running `codemem init` in a moderately sized Go project:

1. `codemem context "directory structure"` returns ≥5 claims about module boundaries
   and language composition, each Claim with a non-empty Evidence[] array pointing at
   concrete Evidence objects (directory listing, manifest reads) that the runner
   deposited.
2. `codemem context "entry point"` returns a `main:exists` evidence + a `launch:command`
   claim. The claim's EvidenceKeys resolve to the concrete evidence ids via the runner
   strict-lookup rule (see §4.2).
3. `codemem questions` lists ≤50 questions (default budget) with risk levels: HACK =
   high, LEGACY/COMPAT + risky-TODO = medium, FIXME = low. Plain TODO with no risk
   keywords never appear as questions (marker evidence only).
4. Re-running `codemem init` is fully idempotent: complete → reports `already_complete`;
   partial → reports `partial` + stderr pointer → `codemem discover continue`.
5. Interrupting init (SIGINT, kill -9, OOM) at any point between object writes and
   HEAD updates never leaves the knowledge graph in a state where `discover continue`
   cannot deterministically resume. No duplicate knowledge. No silent evidence loss.
6. Preflight / context / search never return half-written, staged, *or superseded /
   invalidated* objects. Staged data only becomes reachable via HEAD after its owning
   scanner transitions to `complete`.
7. Top-K question selection is globally correct independent of file-iteration order.
   Running the same input twice with CancelAfter injected at different points produces
   the identical final selected-question set (byte-identical LK→ID mapping, modulo time).

## 2. Non-goals

- No remote storage. No object packing. Same MVP constraint as README.md.
- No LLM-backed reasoning. All deposited knowledge comes from deterministic file/line
  scanning and a fixed set of rules.
- No AST-level symbol tracking. Scope fingerprints are per-file (content hash).
- No README/docs/config scanning in this iteration. Listed as v2 explicitly.
- No CI pipeline integration, no GitHub hooks. Purely local filesystem + Git CLI.
- No Windows runtime behaviour testing. Windows build is gated (compile-only check);
  runtime tests run on Unix only.
- No question→marker relation objects. Claim/Question evidence linkage lives inside
  Claim.Evidence[] / Question.Evidence[] arrays only; Relations are reserved for graph
  links that cannot be represented inline (supersedes, invalidates, completes, resolves).

## 3. Architecture

### 3.1 Component layout (file-level)

- `internal/model/model.go` — appends `DiscoveryCheckpoint`, `ScannerState`,
  `ScopeState`, `ScopeFingerprint`, `StagedBundle`, `PendingCommit`, `DiscoveryTombstone`.
  All are canonical JSON, addressable by SHA-256 via the existing store.
- `internal/discovery/scanner.go` — `Scanner`, `ScanRequest`, `ScanResult`
  (EvidenceDelta / SelectedQuestions split), `CandidateObject` + `EvidenceKeys` strict
  resolution, `Runner` / `RunnerOptions` (deterministic test injection hooks).
- `internal/discovery/better.go` — single source of truth for `better(a,b)` and the
  top-K `topKHeap` with `heap.Less(root) == worst-candidate` invariant.
- `internal/discovery/checkpoint.go` — checkpoint load/CAS, PendingCommit recovery,
  scope fingerprint helpers (`git-blob` vs `sha256`, full 64-hex), scope-diff 1:1
  algorithm → supersedes / invalidates + DiscoveryTombstone, `mergeStaged` using
  EvidenceDelta (merge, never overwrite evidence) + SelectedQuestions (full-snapshot
  replace, never append), InventoryComplete gate for scope-deletion invalidates.
- `internal/discovery/lock.go` + `lock_unix.go` + `lock_windows.go` — cross-platform
  advisory lock on `.codemem/locks/discovery.lock`. Unix: syscall.Flock. Windows:
  LockFileEx via `golang.org/x/sys/windows`. Windows build gate test enforced.
- `internal/discovery/modules.go` — `ModuleStructureScanner` (3 objects per scope:
  snapshot evidence + ext-count evidence + boundary claim; each claim's EvidenceKeys
  built dynamically from *what evidence actually exists*).
- `internal/discovery/entrypoint.go` — `EntryPointScanner` (dynamic EvidenceKeys:
  always mainExistsKey, append manifestReadsKey only if manifest was found).
- `internal/discovery/special_case.go` — `SpecialCaseScanner` with bounded top-K
  streaming, inventory-gated scope-delete, marker-vs-question tiered production,
  truncated remaining = null until InventoryComplete.
- `internal/command/command.go` — `init()` adds `--no-discover`, `--discover-timeout`;
  new `discover(args)` dispatches `continue` / `status`; usage text updated.
- `internal/index/index.go` — `Rebuild` / `Search` filter targets of `supersedes` and
  `invalidates` out of user-facing query results. Exports and log keep them with tags.
- `internal/command/command_test.go` — 20 mandatory tests (§8) + Windows build gate.

### 3.2 Two-stage publish (staged → HEAD) with final ordered commit

```
 ┌────────────────────────────────────────────────────────────────────┐
 │ Partial scan (scanner returns before Complete=true)                │
 │   1. Put EvidenceDelta objects → evidence IDs                      │
 │   2. Put SelectedQuestions objects → question IDs (after filling   │
 │      EvidenceKeys via strict LK→ID lookup incl. staged history)    │
 │   3. mergeStaged:                                                  │
 │        • staged.Objects merge EvidenceDelta (append-only)          │
 │        • staged.SelectedQuestions ← full snapshot (replace)       │
 │        • staged.Relations = {} (none; Q→E lives in Question.Evi-  │
 │          dence[] array, no relation objects)                      │
 │   4. checkpoint.ScannerState[name].Status = "staged" + cursor     │
 │   5. Put checkpoint → CAS refs/discovery/current                  │
 │   → knowledge HEAD does NOT advance. Staged objects are query-    │
 │     invisible until scanner completes via publish below.          │
 └────────────────────────────────────────────────────────────────────┘
                                    │
                                    ▼ (scanner eventually completes)
 ┌────────────────────────────────────────────────────────────────────┐
 │ Publish (scanner Complete && InventoryComplete=true/false handled │
 │ differently by diff step).                                         │
 │   1. Assemble final scanner-scoped object set S from staged:       │
 │        all LKs in staged.Objects ∪ SelectedQuestions.             │
 │   2. Runner.scopeDiff(S, scanner.Seenscopes, InventoryComplete)   │
 │      produces per-LK 1:1 list of supersedes, per-deleted-scope    │
 │      invalidates (tombstone-From).                                 │
 │   3. Put tombstones + relation objects.                            │
 │   4. Build KnowledgeCommit{Changes.Add = S sorted, Relations =    │
 │      supersedes+invalidates sorted, Parents = [current HEAD]}      │
 │      → Put without updating HEAD (pending commit).                 │
 │   5. Assemble new checkpoint:                                      │
 │        Scopes[*].Objects map updated per-LK from diff,            │
 │        ScannerState.Status = "complete" / "timeout" (see below),  │
 │        PendingCommit = {commit_id, additions, relations, msg,     │
 │                          old_checkpoint_id}                        │
 │      → Put checkpoint → CAS refs/discovery/current                │
 │   6. CAS knowledge HEAD. Retry parents-mismatch by rebuilding      │
 │      KnowledgeCommit with new HEAD as parent (go to 4).           │
 │   7. Clear PendingCommit on checkpoint, set LastPublishedCommit.  │
 │      → Put → CAS discovery ref.                                    │
 │   8. index.Rebuild.                                                │
 └────────────────────────────────────────────────────────────────────┘
```

For the "InventoryComplete=false" publish case (special-case scanner finished via
timeout but files left): scopeDiff step MUST NOT emit invalidates for any scope key
that existed in the previous checkpoint but does not appear in current SeenScopes.
Missing scopes are treated as "not scanned yet" — only `InventoryComplete=true` on
the scannername enables delete inference. The scanner's Status becomes "timeout" with
error text `"inventory incomplete, scope-delete inference skipped"`.

Crash points between any two arrows are individually recoverable; matrix in §6.2.

## 4. Object model additions

### 4.1 New canonical JSON types in `internal/model`

```
DiscoveryCheckpoint
  type                = "discovery_checkpoint"
  schema              = SchemaVersion
  code_state          CodeState
  started_at          RFC3339
  updated_at          RFC3339
  scanners            map[name → ScannerState]
  last_published_commit string (HEAD-ref of most recent successful publish, for auditing)
  staged              map[name → StagedBundle]   (partial bundles, NOT in HEAD)
  pending_commit      PendingCommit | null        (transaction-in-progress recovery)

ScannerState
  status              pending | running | staged | complete | timeout | error
  scanner_version     per-Scanner.Version() string ("v1" for all default)
  cursor              opaque json.RawMessage (scanner-owned)
  scopes              map[scopeKey → ScopeState]
  total_estimate      int
  duration_ms         int
  error               string | null

ScopeState
  fingerprint         ScopeFingerprint
  objects             map[logical_key → object_id]  (persistent, cross-run, 1:1)

ScopeFingerprint
  scope               string (path or module key; scanner-defined)
  algo                "git-blob" | "sha256"
  hash                full 64-hex (NEVER prefix)

StagedBundle
  objects             map[logical_key → object_id]  (merge-accumulated evidences +
                                                     selected-question objects;
                                                     never replaced wholesale)
  selected_questions  map[logical_key → empty struct]  (full top-K snapshot; replaced
                                                         on every scan return)
  relations           map[relation_key → object_id]    (supersedes/invalidates only;
                                                         no question→marker here)
  created_at          RFC3339

PendingCommit
  commit_id           object_id of KnowledgeCommit (already Put to objects)
  additions           [object_id] (sorted for SHA stability)
  relations           [object_id] (sorted)
  message             string
  checkpoint_id       object_id of checkpoint BEFORE writing pending (for CAS guard)

DiscoveryTombstone
  type                = "discovery_tombstone"
  schema              SchemaVersion
  reason              e.g. "scope_deleted" | "inventory_drop_on_complete"
  scanner             scanner name (which scanner inferred the deletion)
  code_state          CodeState
  created_at          RFC3339
```

### 4.2 Scanner interface — pure, no *store.Store; strict EvidenceKeys resolution

```go
// ---------------- Candidate & request/response ------------------------------

type CandidateObject struct {
    // Exactly one of Claim/Evidence/Question/Relation is non-nil.
    // CreatedAt / CapturedAt must be empty at this stage. Runner fills these
    // right before store.Put to keep candidate-content SHA stable across runs.
    Claim    *model.Claim
    Evidence *model.Evidence
    Question *model.Question
    Relation *model.Relation

    // Stable logical key = "scanner:version:scope:kind:unique_suffix".
    // All paths inside the key are normalized with filepath.ToSlash.
    LogicalKey string

    // Strict LK references. Runner resolves each to an object_id by looking up:
    //   (a) current in-progress batch EvidenceDelta (newly written evidences)
    //   (b) checkpoint.Staged[name].Objects (accumulated evidences across resumptions)
    //   (c) published checkpoint.Scopes[*].Objects (any scope, cross-scanner reach-back)
    // If any key cannot be resolved from any of the three, Runner returns a
    // hard error with the textual unresolved LK and referencing LK — no silent drop.
    EvidenceKeys []string
}

type ScanRequest struct {
    Root            string
    CodeState       model.CodeState       // current live snapshot
    PrevCodeState   model.CodeState       // from checkpoint (for scanner self-validation)
    Cursor          json.RawMessage       // as returned by ScanResult.NextCursor
    CompletedScopes []model.ScopeFingerprint
}

// ScanResult is FINAL (§4 correction). "Top-K之外的证据丢失" is impossible because:
//   (1) EvidenceDelta carries every newly produced evidence across the full call,
//       independently of whether its question was selected or evicted.
//   (2) SelectedQuestions carries the CURRENT TOP-K SNAPSHOT as a whole object list,
//       so Runner can replace staged.selected_questions atomically.
//   (3) Cursor needs only TopHeap + visited + mid-file progress; marker evidences are
//       the Runner's responsibility to persist (via staged merge) not the Scanner's.
type ScanResult struct {
    EvidenceDelta     []CandidateObject // all evidence produced this scan call; sorted by Candidate.LogicalKey
    SelectedQuestions []CandidateObject // current top-K full snapshot; sorted by better() DESC
    SeenScopes        []string          // scope keys touched or resumed; sorted slash-normalized
    InventoryComplete bool              // only true if scannername saw every file to EOF
    NextCursor        json.RawMessage   // opaque resume state (includes TopHeap + K + EligibleSeen + mid-file)
    Complete          bool              // scanner finished (ctx not cancelled)
    TotalEstimate     int               // 0 allowed

    // For internal Runner use only: expose heap so tests can assert root=worst.
    // Not serialized or stored anywhere outside the scan call.
    DebugTopHeap any `json:"-"`
}

// ---------------- Scanner contract -----------------------------------------

type Scanner interface {
    Name() string            // e.g. "directory_structure"
    Version() string         // e.g. "v1"
    Scan(ctx context.Context, req ScanRequest) (ScanResult, error)
}
```

EvidenceKeys strict-resolution rule (Runner implementation):

```
ResolveEvidenceLKs(referencingLK string, lks []string,
                   batch map[LK]id, staged map[LK]id, published map[LK]id) ([]id, error):
    out := make([]id, 0, len(lks))
    for _, lk := range lks {
        if id, ok := batch[lk]; ok {
            out = append(out, id); continue
        }
        if id, ok := staged[lk]; ok {
            out = append(out, id); continue
        }
        if id, ok := published[lk]; ok {
            out = append(out, id); continue
        }
        return nil, fmt.Errorf(
            "discovery unresolved evidence key: ref=%q missing=%q",
            referencingLK, lk)
    }
    return out, nil
```

EntryPointScanner and ModuleStructureScanner both construct EvidenceKeys **dynamically**
based on which evidences they actually produced in the same scope — never hard-coding a
key that may not exist (see §5 for the dynamic patterns).

### 4.3 better() / top-K heap (single source of truth)

File `internal/discovery/better.go`. All comparison goes through here. Tests export
`BetterForTest(a, b HeapEntryShape) bool` and `HeapRootIsWorst() bool` helpers.

```go
// HeapEntryShape is the fixed tuple used for ordering. It is the same across
// Scanner cursor storage, heap operations, and test assertions.
type HeapEntryShape struct {
    RiskPriority int    // 4=HACK(high), 3=LEGACY/COMPAT/risky-TODO(medium), 2=FIXME(low)
    Path         string // slash-normalized, relative
    Line         int
    LogicalKey   string
}

// better(a, b) returns true iff a is STRICTLY BETTER than b:
//   risk priority DESC, path ASC, line ASC, logical_key ASC.
func better(a, b HeapEntryShape) bool {
    if a.RiskPriority != b.RiskPriority { return a.RiskPriority > b.RiskPriority }
    if a.Path != b.Path { return a.Path < b.Path }
    if a.Line != b.Line { return a.Line < b.Line }
    return a.LogicalKey < b.LogicalKey
}

// topKHeap is a min-heap by "goodness" — the element at index 0 is the WORST
// element currently inside the K. heap.Pop therefore returns the worst eligible
// for eviction when a better candidate arrives.
type topKHeap []HeapEntryShape

func (h topKHeap) Len() int { return len(h) }
func (h topKHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h topKHeap) Less(i, j int) bool {
    bi, bj := better(h[i], h[j]), better(h[j], h[i])
    if bi != bj {
        return bj // j is strictly better → i is strictly worse → i should sit closer to root (min-heap invariant)
    }
    // Tie for exact equivalence: fall back to reverse(Less-tiebreak) to keep
    // the heap deterministic regardless of push order. We deliberately use the
    // reverse of the Path/Line/LK ASC pattern so equal goodness keeps the "worst"
    // (largest path/line/lk) at root, which is exactly what we'll evict.
    if h[i].Path != h[j].Path { return h[i].Path > h[j].Path }
    if h[i].Line != h[j].Line { return h[i].Line > h[j].Line }
    return h[i].LogicalKey > h[j].LogicalKey
}
func (h *topKHeap) Push(x any) { *h = append(*h, x.(HeapEntryShape)) }
func (h *topKHeap) Pop() any   { n := len(*h); x := (*h)[n-1]; *h = (*h)[:n-1]; return x }
```

Replacement rule (every scanner that does top-K, currently only SpecialCaseScanner,
uses this one shared helper):

```go
// pushCandidate evicts heap[0] if candidate is strictly better than heap[0].
// It returns true if the candidate was admitted.
func pushCandidate(h heap.Interface, K int, cand HeapEntryShape /* + full Candidate pair */) bool {
    if h.Len() < K {
        heap.Push(h, cand)
        return true
    }
    root := (*h.(*topKHeap))[0] // safe: h.Len() >= K > 0
    if better( /*cand shape*/ cand, root) {
        heap.Pop(h)
        heap.Push(h, cand)
        return true
    }
    return false
}
```

### 4.4 Confidence rules (mixed observed + inferred)

| Object produced | Confidence level / Risk level | Source rule |
|---|---|---|
| Any `CandidateObject.Evidence` | (Evidence has no confidence; Evidence.Kind is code/doc/git/test/runtime; CapturedAt filled by Runner) | Observed fact from disk. |
| Claim backed by `:entries:snapshot` evidence (root-dir listing from `git ls-files` at root scope) OR `:manifest:reads` evidence | `observed` score 0.9 | Literal content of a manifest or git output. |
| Claim backed only by `files:ext_count` (ext-heuristic language), `module:boundary` heuristic (cmd/internal/pkg/apps dirnames), `launch:command` suggestion | `inferred` score 0.5 | Classification or interpretation. |
| HACK markers → question | Risk `high`. RiskPriority 4. | §5.3 tiering. |
| LEGACY / COMPAT markers → question | Risk `medium`. RiskPriority 3. | §5.3 tiering. |
| TODO markers matching `(?i)(compatib\|data.?loss\|securit\|retry\|dead.?lock\|race.?cond\|panic\|data.?corrupt\|memory.?leak\|credential\|secret\|data.?race\|use.?after.?free\|double.?free\|buffer.?overflow\|integer.?overflow\|null.?dereference\|injection\|xss\|sqli\|csrf\|ssrf\|deserialize\|unserialize\|permission\|privilege\|authoriz\|authenticat\|crypto\|cipher\|hash\|salt\|nonce\|iv \|rand \|rng \|timing\|side.?channel\|denial.?of.?service\|dos \|exploit\|vulnerab\|cve- )` → question | Risk `medium`. RiskPriority 3. | §5.3 tiering. |
| FIXME markers → question | Risk `low`. RiskPriority 2. | §5.3 tiering. |
| Plain TODO markers without risk keywords | **question NOT produced**. Only `:marker` evidence written (always, regardless of budget). | §5.3 tiering. |

## 5. Three built-in scanners (all §5 corrections finalized; no expansion)

### 5.1 ModuleStructureScanner

- Name: `"directory_structure"`. Version: `"v1"`.
- Scope unit: one relative directory; skip-dir set: `.git/.codemem/vendor/node_modules/dist/build/.next/.turbo/.idea/.vscode/venv/.venv/__pycache__`.
- Fingerprint per scope: sorted direct-children names+modes concatenated → SHA-256 full hex, algo `"sha256"`.
- **For the root scope only, Evidence.Kind switches to `"git"` when the listing comes from `git ls-files`**:
  - `root scope + git worktree + --exclude-standard` applied → Evidence.Kind = `"git"`.
    Evidence.Source.Symbol = `"git ls-files --exclude-standard"`; Commit = CodeState.BaseCommit.
  - Non-root dirs OR no git → Evidence.Kind = `"document"` (directory listing is a
    factual enumeration, but not produced by git).
- Every scope produces up to 3 objects. Each claim's EvidenceKeys is **dynamically**
  constructed from what the same scope actually produced (never references a key the
  scanner didn't output for that scope):

  | Suffix / LK unique part | Object form | Confidence/Risk | EvidenceKeys |
  |---|---|---|---|
  | `modules:<dir>:entries:snapshot` | Evidence | Kind=git or document (see rule above) | — |
  | `modules:<dir>:files:ext_count` | Evidence (Summary = `.go:12 .md:2 …`) | Kind=code | — |
  | `modules:<dir>:entries:claim` | Claim (Statement = "Repository root contains: …, sorted") | **observed 0.9** | dynamic: if snapshot produced → `["…entries:snapshot"]`; else → (claim not produced, no need to key-claim without evidence — skip this claim) |
  | `modules:<dir>:package:language` | Claim (Statement = "`<dir>` predominantly contains `<Go/TS/…>` source") | **inferred 0.5** | dynamic: only if ext_count produced → `["…files:ext_count"]`; else skip claim |
  | `modules:<dir>:manifest:reads` | Evidence (Summary = go.mod module=X / package.json name=Y / pyproject.toml project.name …) | Kind=document | — |
  | `modules:<dir>:module:boundary` | Claim (Statement = "`<dir>` forms a `<lang>` module boundary (found `<manifest name>`)". OR heuristic version for cmd/internal/pkg/apps dirnames without manifest) | manifest present → **observed 0.9**; heuristic → **inferred 0.5** | dynamic: `["…manifest:reads"]` if manifest evidence present; heuristic case → `["…files:ext_count"]` (the evidence that supported classification). **No hard-coded pairs.** Either EvidenceKeys is non-empty and all resolve, or the claim is simply skipped for that scope. |

- Scanner-level InventoryComplete: always true for this scanner (WalkDir runs to EOF or
  ctx cancels → if cancelled → Complete=false InventoryComplete=false → no scope-delete
  inference on publish).
- Cursor JSON:
  ```json
  {"visited_dirs":["internal","internal/command"], "pending_queue":["internal/store","cmd"]}
  ```
- Yield: ctx.Done() check after every 50 dirs.
- **Determinism** (tested per Scanner §5 list):
  - Slash-normalize all paths entering LKs, SeenScopes, Evidence.Summary, Claim text.
  - Sort extension-count output keys ascending before writing evidence Summary bytes so
    the same (path, content) yields identical JSON across runs and across Windows/Unix.
  - Sort resulting CandidateObjects slice by LogicalKey before returning from Scan().
  - Sort SeenScopes slice by scope key before returning.

### 5.2 EntryPointScanner

- Name: `"entry_points"`. Version: `"v1"`.
- Scope unit: one entry candidate per "discovered" entry pattern:
  - `cmd/*/main.go` matched via `filepath.Glob("cmd/*/main.go")` → one scope per matched main.go
  - top-level `main.go`
  - `package.json` → scope for the referenced `main:` file (if the pointed-to file exists)
  - `setup.cfg` section `[options.entry_points]` (regex parse, simplified for MVP: ignore complex extras, only console_scripts → take first module target as scope)
  - `Makefile` first real target (after `.PHONY`/comments stripping) as pseudo-scope `Makefile:<target-name>`
- Fingerprint per file-scope (non-pseudo): tracked → `git hash-object` (algo = `"git-blob"`, full hex); untracked/dirty → `SHA-256` file content (algo = `"sha256"`, full hex). For pseudo-Makefile scope, fingerprint = `SHA-256` of whole Makefile content.
- Per scope, produce:

  | Suffix | Object form | Kind / Confidence | EvidenceKeys (dynamic — only if LK exists) |
  |---|---|---|---|
  | `entry:<path>:main:exists` | Evidence (Source.Path, LineFrom/To = exact `func main` / package.json#main line number / Makefile target line) | Kind=code for Go/JS/Python mains; Kind=document for Makefile pseudo-scopes | — |
  | `entry:<path>:manifest:reads` | Evidence (Summary = go.mod module line, package.json name+main, setup.cfg line, Makefile target) | Kind=document | — (this evidence only produced if there is a manifest; i.e. Makefile always has it; package scope always has it; a top-level `main.go` without any manifest does NOT produce a manifest evidence) |
  | `entry:<path>:launch:command` | Claim (Statement = "Binary/script for `<path>` builds/runs via `<build-or-run cmd>`"; e.g. Go: `go build ./cmd/<name>`; JS: `node <main>`; Python: `python -m <pkg>`; Make: `make <tgt>`) | **inferred 0.5** always (command suggestion is always interpretation) | Dynamic: build a slice starting with the `main:exists` key; **append manifest:reads key ONLY if that evidence was produced for this scope** (i.e. if a manifest exists). Never blindly append 2 keys if the manifest evidence was skipped. |

- InventoryComplete: true iff every candidate pattern was fully evaluated (no ctx cancel
  mid-loop), else false.
- Cursor: `{"processed_entries":["cmd/codemem/main.go", "Makefile:install"], "pending":["package.json main",...], "candidates_evaluated":N}`.
- Yield: ctx.Done() check per candidate entry.
- Determinism: slash-normalize paths in LKs; sort candidates by LK before returning;
  SeenScopes sorted.

### 5.3 SpecialCaseScanner (bounded top-K final)

- Name: `"special_case_markers"`. Version: `"v1"`.
- File extension whitelist = exact current explore set: `.go, .rs, .c, .cc, .cpp, .h, .hpp, .py, .java, .kt, .ts, .tsx, .js, .jsx, .rb, .php, .swift`. Skip-dir set exactly as ModuleStructureScanner.
- Scope = one source file (full slash-normalized relative path). Fingerprint algo per
  file same as EntryPointScanner (git-blob / sha256, full hex).
- Line-level marker production **TIERED QUESTION vs evidence-only** rules:

  | Line substring | Match | Output | RiskPriority / Risk |
  |---|---|---|---|
  | `(?i)\bhack\b` | HACK | `todo:<p>:<L>:marker` evidence + `todo:<p>:<L>:question` candidate (admitted into top-K or evicted) | 4 / high |
  | `(?i)\blegacy\b` | LEGACY | evidence + candidate | 3 / medium |
  | `(?i)\bcompat\b` | COMPAT | evidence + candidate | 3 / medium |
  | `(?i)\bfixme\b` | FIXME | evidence + candidate | 2 / low |
  | `(?i)\btodo\b` + risk-keyword-regex match at whole line (§4.4 white-list) | risky TODO | evidence + candidate | 3 / medium |
  | `(?i)\btodo\b` plain (no risk keywords) | plain TODO | evidence ONLY. Candidate never enters heap. | N/A. |

- **Bounded top-K streaming replacement** (`better()` + `pushCandidate` helpers shared from
  §4.3; Scanner does not duplicate the logic). Budget K = 50 default; overridable in
  `RunnerOptions.QuestionBudgetOverride` for tests; MVP no CLI flag exposed.

- **Cursor (stored in Checkpoint.ScannerState.cursor, not duplicated into staged.Objects
  at all, because marker evidences live in staged merge, not in scanner cursor)** —
  serialization of `specialCaseCursor`:

  ```jsonc
  {
    "visited_scopes": [  // scopes fully scanned to EOF with matching FP on resume → skip
      {"scope":"internal/command/command.go","fp":{"algo":"git-blob","hash":"<64 hex>"}},
      …
    ],
    "current_scope": "internal/store/store.go", // null if none
    "current_line": 1482,
    "k": 50,
    "eligible_questions_seen": 73, // monotonic, never reset on resume
    "top_heap": [ /* array of HeapEntryShape + attached Candidate objects (marker + question pair).
                     Length ≤ K. heap order preserved; heap.Init is run on deserialization
                     to restore invariants regardless of JSON key order. */ ]
  }
  ```

- **ScanResult split (final, to eliminate "top-K之外evidence丢失")**:
  - `EvidenceDelta`: EVERY marker evidence produced since the resume point (or start
    if first call), sorted by LogicalKey. Includes: HACK LEGACY COMPAT FIXME TODO risky
    + TODO plain. Plain TODOs' evidence is always here even though no candidate exists.
    No eviction affects EvidenceDelta.
  - `SelectedQuestions`: full SNAPSHOT of current top-K question CandidateObjects,
    sorted by `better()` DESC. If the scanner was CancelAfter'd mid-run, this is the
    best K so far. Resume correctly continues heap admission on top of exactly the same
    in-cursor heap because heap is serialized & heap.Init reorders.
  - `SeenScopes`: sorted slash-normalized scope keys that either match visited_scopes
    and were skipped as complete OR were re-scanned this call. InventoryComplete flag
    below gates any future scope-delete inference.
  - `InventoryComplete`: true only when WalkDir hits end of last file at EOF with no
    ctx error; otherwise false (including Cancel).
  - `NextCursor`: the serialized cursor, including eligible_questions_seen counter so
    partial JSON can report `eligible_questions_seen` even on timeout.
  - `Complete`: `InventoryComplete && ctx.Err() == nil`.

- **Truncated / remaining-count semantics (strictly per InventoryComplete)**:

  At the ScannerReport level, Runner fills these JSON fields:
  ```json
  // Case 1: InventoryComplete=false (timeout happened; files still unread or mid-file)
  {
    "inventory_complete": false,
    "eligible_questions_seen": 73,
    "selected_questions": 50,
    "truncated": true,
    "truncated_remaining_questions": null   // can't know the future unread files
  }

  // Case 2: InventoryComplete=true, eligible ≤ K
  {
    "inventory_complete": true,
    "eligible_questions_seen": 12,
    "selected_questions": 12,
    "truncated": false,
    "truncated_remaining_questions": 0
  }

  // Case 3: InventoryComplete=true, eligible > K  (full picture, precise remainder)
  {
    "inventory_complete": true,
    "eligible_questions_seen": 223,
    "selected_questions": 50,
    "truncated": true,
    "truncated_remaining_questions": 173   // eligible - K
  }
  ```

- **Staged bundle merge direction (final, no regressions allowed by question eviction)**:

  mergeStaged(specialCaseScanner) does **exactly three things**:

  1. EvidenceDelta → `staged.Objects[cand.LogicalKey] = id` (merge, NEVER REPLACE).
     Any marker evidence ever produced in any resume step accumulates. Deletion from
     staged.Objects NEVER happens for evidence keys (only for question keys that
     leave the top-K; see step 2).
  2. SelectedQuestions → rebuild `staged.SelectedQuestions` map from full snapshot
     (whole-map REPLACE on every scan return, not append). The question LKs that leave
     top-K between resume step N and N+1 get **removed from staged.Objects** too so that
     final `Changes.Add` (= `staged.Objects values ∪ SelectedQuestions` union) never
     includes a discarded question object.
  3. Relations map for this scanner stays EMPTY for fresh discovery (no supersedes yet).
     Only the Runner-level scopeDiff phase writes supersedes/invalidates relations.

- **Question.Evidence resolution order (strict, never produces dangling LK refs)**.
  Recall that question candidate. EvidenceKeys = `["todo:<p>:<L>:marker"]`. Runner fills
  Question.Evidence after **all** Put steps. Lookup order is batch EvidenceDelta IDs
  first (same resume step new marker) → staged.Objects (earlier resume step) →
  Scopes[*].Objects (previously published). Hard error if unresolved, never silent.

- **Yield & determinism**
  - ctx check after every 25 files OR 200 lines, whichever triggers first.
  - File iteration order: sorted by filepath.ToSlash(relpath) ascending; WalkDir order is
    OS-dependent, so the scanner explicitly collects candidate paths first, sorts them,
    and then opens files in sorted order. This guarantees that EligibleQuestionsSeen
    counter advances in the same order across platforms and CancelAfter deterministic
    hooks see the same marker at the same iteration number on any host.
  - All LKs, paths, and SeenScopes entries use filepath.ToSlash.
  - Output EvidenceDelta sorted by LogicalKey ascending. SelectedQuestions sorted by
    `better(...)` DESC (best first; ties path ASC, line ASC, LK ASC). This sorted
    snapshot is what goes into the StagedBundle.SelectedQuestions map (order does not
    matter for the map itself but the CandidateObject pair array must be stable for
    SHA-256 of candidate content in Runner.Put).

## 6. Correctness invariants & recovery

### 6.1 Invariants (14; increased from 12 to capture EvidenceKeys, LK resolve, relation purity)

| ID | Invariant |
|---|---|
| I1  | discovery checkpoint ref → checkpoint object exists; its LastPublishedCommit and PendingCommit.CommitID (if non-null) all exist in objects/. |
| I2  | If non-empty, checkpoint.LastPublishedCommit is an ancestor of (or equal to) the current knowledge HEAD. |
| I3  | Every id stored anywhere in `Scopes[*].Objects[*]` AND `Staged[*].Objects[*]` is either reachable via WalkCommits (published) OR still inside the same-named StagedBundle (staged). No orphan LK→ID mappings in either place. |
| I4  | Every ScopeFingerprint.hash is full-length 64-hex. algo ∈ {"git-blob","sha256"}. |
| I5  | Every `supersedes` relation is 1:1 and identified by matching LK in the SAME scope (scope key equality + old/new published scopes). No N:M. No cross-scope supersedes. |
| I6  | index.Search / preflight / context drop every object whose id is the TARGET of a supersedes or invalidates relation. Export + `codemem log` include them with `**[superseded]**` / `**[invalidated]**` prefix tags. |
| I7  | init / discover continue / discover status stdout is pure JSON (entire buffer json.Unmarshals without trimming). Progress/warnings/hints only to stderr. |
| I8  | `GOOS=windows GOARCH=amd64 go build ./cmd/codemem` exits 0. No `syscall.Flock` / `unix.Flock` outside `lock_unix.go`. No `golang.org/x/sys/windows` imports outside `lock_windows.go` / build-tag-windows-only helpers. |
| I9  | Two concurrent Runners: exactly one succeeds; the other returns lock-held error and writes 0 refs/objects. Final on-disk state equals single-run state. |
| I10 | After code_state changes, `discover continue` rescans scopes whose fingerprint no longer matches AND skips unchanged ones; never blindly reuses old cursor for a changed scope. |
| I11 | Two consecutive full `discover continue` runs on identical code yield identical byte-serialized checkpoint.Scopes maps. No accumulating supersedes / relations (idempotent if nothing changed). |
| I12 | `explore --record` and SpecialCaseScanner operate on independent scope-state namespace keys (special-case scannername prefix disambiguates). Neither flow invalidates the other's checkpoint data. |
| I13 | (EvidenceKeys strict) Every claim and every question produced by the three default scanners has Claim.Evidence / Question.Evidence non-empty and length EQUALS the number of EvidenceKeys declared on the candidate. All referenced IDs exist in objects (walk staged or published). No empty Evidence arrays ever slipped through for a claim that declared EvidenceKeys. |
| I14 | (No question→marker relation objects) For every completed SpecialCaseScanner publish, Changes.Relations contains ONLY supersedes / invalidates. No relation object with Relation ∈ {"supported_by","has_evidence","question_of_marker"} or any other inline-evidence encoding exists. Claim/Question linkage is in .Evidence arrays only. |

### 6.2 Crash recovery matrix (10 points; 8 arrows + 2 additional mid-publish crash points)

Crash anywhere is non-destructive. `discover continue` deterministically repairs.

1. Before any Put: nothing written → continue restarts the scanner step cleanly.
2. After Put EvidenceDelta / SelectedQuestions objects, BEFORE checkpoint write:
   orphan objects. On resume, same scope fingerprint re-encountered → Scanner cursor
   skips scope if CompletedScopes already has it (no duplicate evidence produced),
   OR candidate content is byte-identical after normalization → SHA dedup in store.Put
   transparently avoids creating a second object with identical canonical JSON.
3. After checkpoint `Put`, BEFORE `refs/discovery/current` CAS: the new checkpoint is
   orphan; discovery ref still points at the old one. Continue re-enters based on the
   old checkpoint's cursor, replays any work that wasn't recorded (newer LK-based PUTs
   dedup via SHA).
4. Discovery ref CAS SUCCESS, HEAD not advanced (the normal partial case): continue
   loads cursor + staged bundle, resumes Scan with heap, mergeStaged step 1/2/3 correctly
   merge EvidenceDelta (append) + SelectedQuestions (replace).
5. Between publish-step 3 Put tombstones/relations and step 4 Put pending commit
   object: orphans only. Continue replays publish; objects dedup.
6. Between step 4 Put pending KnowledgeCommit and step 5 Put PendingCommit= on
   checkpoint: knowledge commit object orphan. Continue restarts publish; no ref leaked.
7. Between step 5 CAS discovery ref (PendingCommit!=null checkpoint) and step 6 CAS
   HEAD: next init/continue enters PendingCommit recovery path, confirms parents chain,
   retries HEAD CAS until success, then continues.
8. HEAD CAS success but step 7 hasn't cleared PendingCommit field: continue sees
   checkpoint.PendingCommit.CommitID == HEAD → clear PendingCommit without touching
   HEAD. No double-publish.
9. HEAD CAS and PendingCommit cleared, but index.Rebuild killed mid-way: index is a
   disposable cache; `codemem rebuild-index` restores it. continue or next init are
   both safe (store/objects are correct; only SQLite index was half-written).
10. CAS discovery ref on clearing PendingCommit fails (concurrent): retry full clear
   step up to N times with backoff; return ErrConcurrentUpdate if it fails repeatedly.

### 6.3 Scope-state diff algorithm (1:1 LK, InventoryComplete gate)

```
Inputs:
  scanner_name string
  oldScopes    map[scopeKey]ScopeState       (previous checkpoint.Scopes)
  newScopeMap  map[scopeKey]ScopeState       (newly assembled from staged LK→ID after publishing)
  seenScopes   []string                      (from the final ScanResult)
  inventoryComplete bool

Outputs (written into Changes.Relations for the publish commit, along with tombstone puts):
  addRelations []object_id  (all supersedes + invalidates)

Procedure:
  (0) Determine the scope universe we can reason about for deletions:
      If inventoryComplete:
          inference_universe = keys(oldScopes) ∪ seenScopes     (union)
      Else:
          inference_universe = seenScopes ∩ keys(oldScopes)    (only scopes that we DID
                     re-examine this run can produce invalidates/supersedes; untouched
                     old scopes remain untouched — no "deleted by missing" inference.)

  (1) For each scope S ∈ inference_universe:
        oldLKs := oldScopes[S].Objects if S∈old else {}
        newLKs := newScopeMap[S].Objects   if S∈new else {}

        (a) LK ∈ oldLKs ∩ newLKs:
              if oldLKs[LK] == newLKs[LK]: no-op.
              else: add relation supersedes{From:new, To:old}. Update state.
        (b) LK ∈ oldLKs only:
              if S∈seenScopes or inventoryComplete:    (S was examined or full universe known)
                  put DiscoveryTombstone → ts_id
                  add relation invalidates{From:ts_id, To:old}.
                  remove LK from new published ScopeState[S].Objects.
              else:
                  retain old LK→oldID mapping in ScopeState (scope not re-examined;
                  cannot say the old knowledge is invalid yet). Copy forward as-is.
        (c) LK ∈ newLKs only:
              add LK→newID to ScopeState[S].Objects (first-time or resurrected).
```

### 6.4 Concurrency

- Lock path: `.codemem/locks/discovery.lock`. Open flags `O_CREATE|O_RDWR`. Mode 0644.
  Unix: `syscall.Flock(fd, LOCK_EX|LOCK_NB)`. Windows: `LockFileEx(handle, LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY, reserved=0, size=MAXDWORD_low, MAXDWORD_high, &OVERLAPPED{})`.
  Fail-hold returns `ErrLocked` immediately, no block.
- Lock held from Runner.Run entry through final index.Rebuild exit.
- Both refs (`refs/discovery/current` AND `refs/heads/main` for knowledge HEAD) additionally compare old value on write (compare-and-swap). If compare fails while lock is still held by us, crash-safe restart of the specific write is possible (only one holder), so concurrency errors only arise if non-Runner code writes HEAD concurrently (e.g. user runs `codemem add` in parallel); in that case Runner returns ErrConcurrentUpdate rather than overwriting. Orphaned objects (already Put) are acceptable as long as refs stay consistent.

## 7. CLI surface

### 7.1 Commands

```
codemem init [path] [--no-discover] [--discover-timeout <duration|30s>]
codemem discover continue [--discover-timeout <duration|30s>]
codemem discover status [--json]
```

### 7.2 Status → response matrix

| Scenario | `discovery.status` field in JSON | stderr hint | writes? |
|---|---|---|---|
| Fresh repo, all 3 scanners complete | `complete` | none | yes |
| Any scanner timed out OR aborted via ctx (any partial) | `partial` | `Discovery incomplete. Recommended: codemem discover continue` | yes (staged writes + checkpoint CAS) |
| `--no-discover` passed | `skipped` | none | no discovery writes; only store.Init + index rebuild |
| Re-init; existing checkpoint all complete → already done | `already_complete` | none | no writes |
| Re-init; existing checkpoint partial | `partial` | `Discovery is in progress with partial results. Refusing to overwrite checkpoint. Run: codemem discover continue` | no writes |
| `discover status` normal partial | `partial` | none | no writes (read-only mode enforced; no lock held for status) |
| `discover status` and `PendingCommit != null` in checkpoint | `recovery_required` plus `recommended_command: "codemem discover continue"` plus human-readable PendingCommit fields | `Recovery required. Run: codemem discover continue` | no writes (status strictly read-only; recovery is init/continue job) |
| `discover continue`, PendingCommit!=null → HEAD recover → scanners continue | `complete` eventually, or `partial` if new timeout occurs | `"Recovering pending publish…"` single line on stderr | yes |
| `discover continue` all scanners already completed in stored checkpoint | `already_complete` | none | no writes |
| `discover continue` lock held by another process | error `"another discovery process is running (lock held)"` | none | error exit |

### 7.3 Output conventions (enforced by tests T09 and JSON schema shape)

- `[✓]/[⏱]/[?]` lines — stderr only.
- Scanner count once on close — stderr.
- stdout JSON: snake_case keys. Consistent structure `{root, head, index, discovery:{status, started_at, updated_at, scanners:[…], recommended_next_command, last_published_commit, pending_commit}}`.
- `index` field always included on init.
- Partial scanner reports always include `inventory_complete: bool` and `eligible_questions_seen: int`. `truncated_remaining_questions` is present only when the owning scanner reports `InventoryComplete=true` and `eligible_questions_seen > selected_questions_budget_K`. Otherwise it's serialized as JSON `null` explicitly.

## 8. Tests (20 mandatory; NO downgrade to optional. T01–T20 + T-WindowsGate)

All MUST pass. No skips on the Unix happy path. WindowsBuildGate may SKIP only if the host Go toolchain cannot produce the cross-compile (network/cache error detected) and the test prints a clear SKIP line rather than PASS/FAIL.

| # | Name | What it asserts |
|---|---|---|
| T01 | TestInitRunsDiscoveryByDefault | Seed minicodebase. Init produces status=complete; HEAD WalkCommits ≥3 scanner-publish commits (modules / entry / special-case). |
| T02 | TestInitNoDiscoverSkips | `--no-discover`. HEAD has only initial commit. `refs/discovery/current` does not exist. `codemem discover status` errors (no checkpoint). |
| T03 | TestInitDiscoveryTimeoutMarksPartial | CancelAfter after N files. `discovery.status == "partial"`. WalkCommits does NOT include any publish commit for the timed-out scanner (staged only, not advanced HEAD). `codemem questions` still 0 because nothing published. |
| T04 | TestPartialObjectsNotLost | Same partial. `discover status --json` → `staged_objects_by_kind.marker_evidence == Fake/RealScanner.EvidenceDelta.length from partial step`. No evidence count gap. |
| T05 | TestCheckpointRefUpdates | CrashAfterPut (mock) writes checkpoint object but skips discovery-ref CAS. On next continue, `refs/discovery/current` still points to the OLD checkpoint ID (via cat file), continue completes and the final result ID set equals the uninterrupted run. |
| T06 | TestContinueFromCursor | CancelAfter → continue full. CompletedScopes (per-scanner) with matching FP must contribute ZERO new EvidenceDelta on second call (mergeStaged only). |
| T07 | TestRepeatContinueNoDuplicateKnowledge | Two consecutive full continues on identical code → checkpoint.Scopes byte-serialized identical. No new supersedes relations on the second run (scope diff finds every LK unchanged). |
| T08 | TestCodeStateChangeInvalidatesCheckpoint | Mutate one file, make a new git commit, continue. Unchanged scopes skip (no new objects). Changed scope: exactly `supersedes` for LKs whose content changed, `invalidates` via tombstone for LKs dropped. |
| T09 | TestStdoutJSONOnlyProgressToStderr | Entire stdout `json.Unmarshal` without post-processing; stderr matches regex `\[(✓|⏱|\\?)\]` at least once and never contains an outer JSON object bracket *pair* that parses as a top-level value. |
| T10 | TestConcurrentLockBlocks | Two goroutines same root same time. One success one lock error. Final published HEAD = single-run HEAD byte-identical. |
| T11 | TestPendingCommitRecovery | Crash injected after checkpoint with PendingCommit written and before HEAD CAS (mock). Continue must first advance HEAD once then run remaining scanners. Final HEAD chain lists both commits in chronological order. |
| T12 | TestSupersedesOneToOneNotAllToAll | Two LKs inside one scope. Change only LK1 content → exactly 1 supersedes relation (LK1new→LK1old); zero for LK2; zero invalidates; zero cross-scope. Counts asserted with exact integers. |
| T13 | TestIndexFiltersSupersededAndInvalidated | After running T08 scenario, `index.Search(…) for old text` returns ZERO results for superseded/invalidated targets; returns new objects. Simultaneously `codemem export` output contains both versions with `[superseded]`/`[invalidated]` tag strings present for old. |
| T14 | TestExploreAndDiscoveryIndependence | Run discover + `explore --record`. Final `codemem log` has commits from BOTH flows. Neither's checkpoint.Scopes touch keys owned by the other (distinct scannername). |
| T15 (gate) | TestWindowsBuildGate | `GOOS=windows GOARCH=amd64 go build ./cmd/codemem` exit 0 OR (network/toolchain unavailable → explicitly SKIP). No silent "pass by not running". |
| T16 | TestModuleBoundaryAndConfidence | Go project with 2 scopes: one with go.mod (expected boundary claim confidence=observed) and one plain internal/<name> (classification confidence=inferred). Both claims have non-empty Evidence[] matching their EvidenceKeys. |
| T17 | TestClaimEvidenceLinkCorrect | For every claim produced by all three scanners in a seeded project, verify len(claim.Evidence) equals len(candidate.EvidenceKeys) and every referenced ID exists and stores the correct Evidence.Kind. |
| T18 | TestEntrypointAddRemove | Three passes: (1) initial entries A+B complete; (2) add entry C continue; (3) remove entry A, keep B+C, complete. Correctly produces adds/removes only for changed scopes. No invalidates on untouched scopes. No invalidates on mid-scan InventoryComplete=false. |
| T19 | TestTopKLastFileHACKDisplacesFirstFIXME + TieBreakSameRisk (two subtests). (i) 50 FIXMEs then one HACK last file → HACK admitted, one FIXME evicted. heap.Root is the worst FIXME inside top-K. (ii) K=50, 51 FIXMEs, paths from largest to smallest inserted. Retained = 50 smallest-path FIXMEs; root = worst retained; largest path (51st) evicted entirely. |
| T20 | TestPartialResumeAllEvidencePreservedNoDanglingRelations | K=50; 50 FIXME + 1 HACK; CancelAfter=30 FIXMEs → continue final: (a) 51 marker evidences all present in final staged.Objects; (b) SelectedQuestions len=50 1 HACK 49 FIXME; (c) 51-50=1 evicted FIXME question absent from staged.Objects; (d) final Changes.Relations.Len = 0 (no stale question→marker relation ever written). |
| T21 | TestCursorMidFileResume | 1000-line file 20 TODO; CancelAfter line 487; resume + finish. Final marker evidence count = 20; question set (top-K) equals uninterrupted run. Both runs (resumed vs non-resumed) produce exactly identical final LK→object mapping modulo timestamps (use candidate-content SHA; verify identical). Slash-normalization: feed `\` path set + `/` path set → same LK set. |
| T22 | TestDeterministicSortAndSameSweep | Same seed code scanned twice in process (cold). LogicalKey sets, EvidenceDelta contents, SelectedQuestions contents all deeply equal (after excluding time fields via canonical JSON). |

(T-WindowsGate is still counted; numbering above exceeds 15 intentionally because of the new
scanner-level tests and extra relation invariants.)

## 9. Future extensions (explicitly out of scope for v1; do not implement)

- New scanners.
- SpecialCaseScanner v2 context-hash LK (avoid line-move invalidates).
- Per-scanner user-facing CLI budget flags.
- Incremental fingerprint-only diff as first-class (optimization).
- Remote checkpoint push/pull.
