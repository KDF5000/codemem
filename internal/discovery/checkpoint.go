package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

// CrashPointPanic panics if r's CrashAfter option has been consumed down to
// zero. It decrements r's crash counter on every call. Used exclusively by
// acceptance tests to simulate mid-publish crashes that leave a PendingCommit
// on the discovery ref.
func (r *Runner) CrashPointPanic() {
	r.mu.Lock()
	if r.options.CrashAfter > 0 {
		r.options.CrashAfter--
		left := r.options.CrashAfter
		r.mu.Unlock()
		if left == 0 {
			panic("discovery: injected CrashAfter crash")
		}
		return
	}
	r.mu.Unlock()
}

// --- Ref names (internal, stable) ----------------------------------------------------

const (
	refDiscoveryCurrent = "discovery/current"
)

// --- Checkpoint low-level helpers ----------------------------------------------------

// readCheckpoint loads the current discovery checkpoint via
// refs/discovery/current. If the ref is empty, it returns (nil, "", nil).
func readCheckpoint(s *store.Store) (cp *model.DiscoveryCheckpoint, cpID string, err error) {
	id, err := s.ReadRef(refDiscoveryCurrent)
	if err != nil {
		return nil, "", err
	}
	if id == "" {
		return nil, "", nil
	}
	var loaded model.DiscoveryCheckpoint
	if err := s.Get(id, &loaded); err != nil {
		return nil, "", err
	}
	return &loaded, id, nil
}

// newInitialCheckpoint creates a fresh empty checkpoint for the given
// CodeState and timestamp.
func newInitialCheckpoint(codeState model.CodeState, now string) *model.DiscoveryCheckpoint {
	return &model.DiscoveryCheckpoint{
		Type:      "discovery_checkpoint",
		Schema:    model.SchemaVersion,
		CodeState: codeState,
		StartedAt: now,
		UpdatedAt: now,
		Scanners:  map[string]model.ScannerState{},
		Staged:    map[string]model.StagedBundle{},
	}
}

// putCheckpoint persists a checkpoint and returns its SHA-256 object id.
func putCheckpoint(s *store.Store, cp *model.DiscoveryCheckpoint) (string, error) {
	return s.Put(cp)
}

// updateDiscoveryRef CASes refs/discovery/current from expectedOldID to
// newID. On mismatch it returns ErrConcurrentUpdate.
func updateDiscoveryRef(s *store.Store, expectedOldID, newID string) error {
	ok, err := s.CASRef(refDiscoveryCurrent, expectedOldID, newID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrConcurrentUpdate
	}
	return nil
}

// --- putCandidate + EvidenceKeys resolution ------------------------------------------

// putCandidate fills CreatedAt / CapturedAt timestamps on the candidate's
// concrete body (Claim / Question / Evidence / Relation) and then stores the
// object, returning its SHA-256 id.
// deterministicTimestampFromBytes hashes the canonical content bytes and
// returns a stable RFC3339 timestamp derived from that hash. Two identical
// byte slices always produce the same timestamp; different content yields
// distinct (but still parseable) timestamps. This prevents wall-clock
// CreatedAt / Captured fill from causing content-addressed object IDs to
// drift across re-scans of semantically identical knowledge.
func deterministicTimestampFromBytes(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	// Map 6 bytes of the hash into a valid RFC3339 date inside a generous
	// 2020–2083 range so JSON/RFC3339 parsers never reject it.
	y := 2020 + int(sum[0])%64
	mo := time.Month(1 + int(sum[1])%12)
	d := 1 + int(sum[2])%28
	h := int(sum[3]) % 24
	mi := int(sum[4]) % 60
	se := int(sum[5]) % 60
	return time.Date(y, mo, d, h, mi, se, 0, time.UTC).Format(time.RFC3339)
}

// putCandidate materialises a CandidateObject into the store. For bodies
// missing CreatedAt / Captured, it derives a deterministic timestamp from
// the canonical body bytes (the same JSON that would be serialised if the
// timestamp were already set). This keeps content-addressed IDs stable
// across runs for identical semantic knowledge.
func putCandidate(s *store.Store, c *CandidateObject, fallbackNow string) (string, error) {
	switch {
	case c.Evidence != nil:
		if c.Evidence.Captured == "" {
			// Marshal without Captured to get canonical bytes.
			orig := c.Evidence.Captured
			tmp := *c.Evidence
			tmp.Captured = ""
			b, err := json.Marshal(tmp)
			if err != nil {
				return "", err
			}
			c.Evidence.Captured = orig
			c.Evidence.Captured = deterministicTimestampFromBytes(b)
			if c.Evidence.Captured == "" {
				c.Evidence.Captured = fallbackNow
			}
		}
		return s.Put(c.Evidence)
	case c.Claim != nil:
		if c.Claim.CreatedAt == "" {
			orig := c.Claim.CreatedAt
			tmp := *c.Claim
			tmp.CreatedAt = ""
			b, err := json.Marshal(tmp)
			if err != nil {
				return "", err
			}
			c.Claim.CreatedAt = orig
			c.Claim.CreatedAt = deterministicTimestampFromBytes(b)
			if c.Claim.CreatedAt == "" {
				c.Claim.CreatedAt = fallbackNow
			}
		}
		return s.Put(c.Claim)
	case c.Question != nil:
		if c.Question.CreatedAt == "" {
			orig := c.Question.CreatedAt
			tmp := *c.Question
			tmp.CreatedAt = ""
			b, err := json.Marshal(tmp)
			if err != nil {
				return "", err
			}
			c.Question.CreatedAt = orig
			c.Question.CreatedAt = deterministicTimestampFromBytes(b)
			if c.Question.CreatedAt == "" {
				c.Question.CreatedAt = fallbackNow
			}
		}
		return s.Put(c.Question)
	case c.Relation != nil:
		if c.Relation.CreatedAt == "" {
			orig := c.Relation.CreatedAt
			tmp := *c.Relation
			tmp.CreatedAt = ""
			b, err := json.Marshal(tmp)
			if err != nil {
				return "", err
			}
			c.Relation.CreatedAt = orig
			c.Relation.CreatedAt = deterministicTimestampFromBytes(b)
			if c.Relation.CreatedAt == "" {
				c.Relation.CreatedAt = fallbackNow
			}
		}
		return s.Put(c.Relation)
	}
	return "", fmt.Errorf("discovery putCandidate: empty candidate %q", c.LogicalKey)
}

// resolveEvidenceKeys maps each EvidenceKeys entry to an object id using the
// 3-source strict union: (a) this-batch LK→id, (b) staged.Objects, (c)
// published scopes' Objects. If any key cannot be resolved, it returns an
// error. The resolved ids are also written into c.Claim.Evidence or
// c.Question.Evidence depending on the candidate type.
func resolveEvidenceKeys(c *CandidateObject, unionMap map[string]string) ([]string, error) {
	if len(c.EvidenceKeys) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(c.EvidenceKeys))
	for _, k := range c.EvidenceKeys {
		id, ok := unionMap[k]
		if !ok {
			return nil, fmt.Errorf(
				"discovery unresolved evidence key: ref=%q missing=%q",
				c.LogicalKey, k)
		}
		out = append(out, id)
	}
	switch {
	case c.Claim != nil:
		c.Claim.Evidence = append([]string(nil), out...)
	case c.Question != nil:
		c.Question.Evidence = append([]string(nil), out...)
	}
	return out, nil
}

// --- mergeStaged ---------------------------------------------------------------------

// isQuestionLK uses the simple convention: a logical key that contains
// ":question:" identifies a question object. Everything else is treated as
// evidence/claim/relation and never deleted from staged.Objects during
// SelectedQuestions replace.
func isQuestionLK(lk string) bool {
	return strings.Contains(lk, ":question:")
}

// mergeStaged applies (a) the EvidenceDelta merge-into-Objects (keep old on
// collision) and (b) the full-snapshot SelectedQuestions replace. Evicted
// question LKs that used to be in staged.SelectedQuestions but are not in
// the new snapshot get removed from staged.Objects only when they match the
// :question: convention. Evidence keys are never deleted. Relations are
// untouched.
func mergeStaged(staged *model.StagedBundle, result ScanResult, batchLKToID map[string]string) {
	// (a) EvidenceDelta merge: new batch is authoritative for its LKs
	// because it reflects the current scanner output for THIS run. If a
	// logical key already exists from a PREVIOUS run's stale staged
	// bundle (e.g. after re-scan on invalidated scope), the freshly
	// Put id from batchLKToID must overwrite. Within the same run,
	// repeated iterations for the same LK also batch-reflect the latest
	// body (putCandidate always returns content-addressed id, so
	// overwrite is idempotent & safe).
	for _, c := range result.EvidenceDelta {
		lk := c.LogicalKey
		if id, ok := batchLKToID[lk]; ok {
			staged.Objects[lk] = id
		}
	}
	// (b) SelectedQuestions: replace wholesale.
	newSelected := map[string]struct{}{}
	for _, c := range result.SelectedQuestions {
		lk := c.LogicalKey
		newSelected[lk] = struct{}{}
		// Batch-authoritative overwrite (same reasoning as EvidenceDelta).
		if id, ok := batchLKToID[lk]; ok {
			staged.Objects[lk] = id
		}
	}
	// For question LKs previously selected but now evicted, remove only
	// the question object, never evidence.
	oldSelected := staged.SelectedQuestions
	for oldLK := range oldSelected {
		if _, keep := newSelected[oldLK]; !keep {
			if isQuestionLK(oldLK) {
				delete(staged.Objects, oldLK)
			}
		}
	}
	staged.SelectedQuestions = newSelected
}

// --- scopeFingerprint helper ---------------------------------------------------------

// scopeFingerprint returns the ScopeFingerprint for path under root.
// If trackedFileOnly is true and git ls-files lists the path → Algo="git-blob"
// and Hash = git hash-object. Otherwise Algo="sha256" with full content SHA256
// 64-hex hash. Path stored is always filepath.ToSlash(relative).
func scopeFingerprint(root, path string, trackedFileOnly bool) (model.ScopeFingerprint, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	rel = filepath.ToSlash(rel)
	fp := model.ScopeFingerprint{Scope: rel, Algo: "sha256", Hash: ""}
	tracked := false
	if trackedFileOnly {
		if inGit(root) {
			if lsFileTracked(root, rel) {
				tracked = true
			}
		}
	}
	if tracked {
		h, err := gitHashObject(root, rel)
		if err == nil {
			fp.Algo = "git-blob"
			fp.Hash = h
			return fp, nil
		}
	}
	// Fallback: read file + sha256
	b, err := readFileSmall(path, 8<<20) // 8MB cap
	if err != nil {
		return fp, err
	}
	sum := sha256.Sum256(b)
	fp.Hash = hex.EncodeToString(sum[:])
	return fp, nil
}

func inGit(root string) bool {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.CombinedOutput()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func lsFileTracked(root, rel string) bool {
	cmd := exec.Command("git", "-C", root, "ls-files", "--error-unmatch", rel)
	return cmd.Run() == nil
}

func gitHashObject(root, rel string) (string, error) {
	cmd := exec.Command("git", "-C", root, "hash-object", rel)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w", out, err)
	}
	h := strings.TrimSpace(string(out))
	if len(h) != 40 {
		return "", fmt.Errorf("unexpected git hash-object output: %q", h)
	}
	return h, nil
}

func readFileSmall(path string, max int) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > max {
		return nil, fmt.Errorf("file %s too large (%d bytes) for fingerprint", path, len(data))
	}
	return data, nil
}

// --- pair for scope diff -------------------------------------------------------------

type kv struct {
	LogicalKey string
	ObjectID   string
}

// diffScopeState produces per-LK 1:1 relations between old and new LK→ID maps.
// old ∩ new → supersedes (new → old).
// old only → invalidates (new checkpoint/tombstone → old).
// new only → onlyNew.
// Never emits N×M pairs.
func diffScopeState(oldMap, newMap map[string]string) (supersedes []kv, invalidates []kv, onlyNew []kv) {
	// Iterate sorted keys for determinism.
	oldKeys := sortedKeys(oldMap)
	newKeys := sortedKeys(newMap)
	newSet := map[string]struct{}{}
	for _, k := range newKeys {
		newSet[k] = struct{}{}
	}
	oldSet := map[string]struct{}{}
	for _, k := range oldKeys {
		oldSet[k] = struct{}{}
	}
	for _, k := range newKeys {
		nid := newMap[k]
		if _, ok := oldSet[k]; ok {
			oid := oldMap[k]
			if oid != nid {
				supersedes = append(supersedes, kv{LogicalKey: k, ObjectID: oid})
			}
		} else {
			onlyNew = append(onlyNew, kv{LogicalKey: k, ObjectID: nid})
		}
	}
	for _, k := range oldKeys {
		if _, ok := newSet[k]; !ok {
			invalidates = append(invalidates, kv{LogicalKey: k, ObjectID: oldMap[k]})
		}
	}
	return
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeysStruct(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- publishScannerComplete (8-step 2-phase publish) --------------------------------

// publishScannerComplete runs the strict 8-step publish for a single scanner
// that has just finished (Complete=true). Returns the new HEAD commit id or
// error.
//
// Parameters:
//   - r: the Runner (for Store, Now, CrashAfter bookkeeping)
//   - scannerName: owning scanner name (for tombstone / scoped checkpoint state)
//   - scopes: newly built ScopeState map (with updated Objects per scope, sorted)
//   - additionsSorted: final object ids that should go into Changes.Add (already
//     de-duplicated & sorted in LK order → object-id order)
//   - relationsSorted: relation object ids (supersedes + invalidates) for Changes.Relations
//   - oldCPID: checkpoint id just before we started writing the PendingCommit step
//   - message: commit message (e.g. "discovery: scanner X complete")
//
// Strict 8-step order:
//  1. Objects & relations are already Put (in merge step / scope diff step).
//  2. Assemble additions (caller already built relationsSorted).
//  3. Create KnowledgeCommit with Parents=[HEAD], CodeState, message; Put → commitID (no HEAD update).
//  4. Set checkpoint.PendingCommit = {CommitID, Additions, Relations, Message, CheckpointID=oldCPID}.
//  5. Put updated checkpoint → newCPID.
//  6. CAS refs/discovery/current: expected=oldCPID, new=newCPID.
//  7. CAS knowledge HEAD. Retry if HEAD moved (wrap pending into new parent commit).
//  8. Remove PendingCommit from checkpoint; set LastPublishedCommit. Put → CAS discovery ref.
func publishScannerComplete(
	r *Runner,
	scannerName string,
	scopes map[string]model.ScopeState,
	additionsSorted []string,
	relationsSorted []string,
	oldCPID string,
	message string,
	cp *model.DiscoveryCheckpoint,
) (string, error) {
	s := r.Store
	now := r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)

	// Step 1: objects / relations already Put previously.
	// Step 2: additions already assembled by caller.

	// Step 3: create & Put KnowledgeCommit WITHOUT updating HEAD.
	currentHEAD, err := s.Head()
	if err != nil {
		return "", err
	}
	commit := model.KnowledgeCommit{
		Type:      "knowledge_commit",
		Schema:    model.SchemaVersion,
		Parents:   []string{currentHEAD},
		CodeState: s.CodeState(),
		Changes:   model.Changes{Add: append([]string(nil), additionsSorted...), Relations: append([]string(nil), relationsSorted...)},
		Message:   message,
		Author:    "codemem-discovery",
		CreatedAt: now,
	}
	commitID, err := s.Put(commit)
	if err != nil {
		return "", err
	}

	// Step 4: update in-memory checkpoint with PendingCommit + scopes.
	cp.Scanners[scannerName] = model.ScannerState{
		Status:         "complete",
		ScannerVersion: cp.Scanners[scannerName].ScannerVersion,
		Scopes:         scopes,
		TotalEstimate:  cp.Scanners[scannerName].TotalEstimate,
		DurationMs:     cp.Scanners[scannerName].DurationMs,
		Error:          cp.Scanners[scannerName].Error,
		Cursor:         cp.Scanners[scannerName].Cursor,
	}
	cp.PendingCommit = &model.PendingCommit{
		CommitID:     commitID,
		Additions:    append([]string(nil), additionsSorted...),
		Relations:    append([]string(nil), relationsSorted...),
		Message:      message,
		CheckpointID: oldCPID,
	}
	cp.UpdatedAt = now

	// Step 5: Put updated checkpoint → newCPID.
	newCPID, err := putCheckpoint(s, cp)
	if err != nil {
		return "", err
	}

	// Step 6: CAS discovery ref.
	if err := updateDiscoveryRef(s, oldCPID, newCPID); err != nil {
		return "", err
	}
	postPendingCPID := newCPID
	// Injected crash point (T05 / T11 tests). If CrashAfter reached zero here,
	// the checkpoint on-disk has PendingCommit set, and the discovery ref
	// points at it. Next ModeContinue run will detect and recover this.
	r.CrashPointPanic()

	// Step 7: CAS knowledge HEAD with retry-loop (8 attempts).
	const headMaxRetries = 8
	finalCommitID := commitID
	headAttempts := 0
	for {
		headAttempts++
		headExpected, err := s.Head()
		if err != nil {
			return "", err
		}
		if headExpected == finalCommitID {
			// Already at target (recovery overlap case).
			break
		}
		if headExpected != commit.Parents[0] || headAttempts > 1 {
			// HEAD moved concurrently relative to our expectation. Build a
			// wrapper commit whose parents=[current HEAD] and carry the same
			// additions/relations.
			retryCommit := model.KnowledgeCommit{
				Type:      "knowledge_commit",
				Schema:    model.SchemaVersion,
				Parents:   []string{headExpected},
				CodeState: s.CodeState(),
				Changes:   model.Changes{Add: append([]string(nil), additionsSorted...), Relations: append([]string(nil), relationsSorted...)},
				Message:   message,
				Author:    "codemem-discovery",
				CreatedAt: now,
			}
			newID, err := s.Put(retryCommit)
			if err != nil {
				return "", err
			}
			finalCommitID = newID
		}
		ok, err := s.CASHead(headExpected, finalCommitID)
		if err != nil {
			return "", err
		}
		if ok {
			break
		}
		if headAttempts >= headMaxRetries {
			return "", ErrConcurrentUpdate
		}
	}

	// Step 8: clear PendingCommit from checkpoint, set LastPublishedCommit,
	// and CAS discovery ref one more time.
	cp.PendingCommit = nil
	cp.LastPublishedCommit = finalCommitID
	cp.UpdatedAt = now
	clearCPID, err := putCheckpoint(s, cp)
	if err != nil {
		return "", err
	}
	if err := updateDiscoveryRef(s, postPendingCPID, clearCPID); err != nil {
		return "", err
	}
	return finalCommitID, nil
}

// --- PendingCommit recovery ----------------------------------------------------------

// pendingCommitInHistory returns true if commitID appears in the WalkCommits
// chain starting at HEAD.
func pendingCommitInHistory(s *store.Store, commitID string) (bool, error) {
	if commitID == "" {
		return false, nil
	}
	head, err := s.Head()
	if err != nil {
		return false, err
	}
	if head == commitID {
		return true, nil
	}
	commits, err := s.WalkCommits(head)
	if err != nil {
		return false, err
	}
	for _, c := range commits {
		if c.ID == commitID {
			return true, nil
		}
	}
	return false, nil
}

// recoverPendingCommit performs crash recovery for a checkpoint that has a
// non-nil PendingCommit. If HEAD already contains the pending commit we just
// clear PendingCommit. Otherwise steps 6/7/8 of publishScannerComplete are
// executed against the stored PendingCommit data.
func recoverPendingCommit(r *Runner, cp *model.DiscoveryCheckpoint, cpID string) error {
	if cp == nil || cp.PendingCommit == nil {
		return nil
	}
	s := r.Store
	pc := cp.PendingCommit
	alreadyPresent, err := pendingCommitInHistory(s, pc.CommitID)
	if err != nil {
		return err
	}
	now := r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)

	if !alreadyPresent {
		// HEAD did not advance with this commit yet. Retry steps 6/7/8.
		const headMaxRetries = 8
		finalCommitID := pc.CommitID
		for attempt := 0; attempt < headMaxRetries; attempt++ {
			headExpected, err := s.Head()
			if err != nil {
				return err
			}
			// If HEAD now points at our target (just-now-concurrent), done.
			if headExpected == finalCommitID {
				break
			}
			// If a different commit sits at HEAD we need to wrap into a new
			// commit carrying the same additions/relations.
			var useID string
			if attempt > 0 || headExpected != "" {
				// Check whether original commit's parents matched headExpected.
				// If not, rebuild wrapper.
				var origCommit model.KnowledgeCommit
				getErr := s.Get(pc.CommitID, &origCommit)
				if getErr == nil &&
					len(origCommit.Parents) == 1 &&
					origCommit.Parents[0] == headExpected {
					useID = pc.CommitID
				} else {
					wrapper := model.KnowledgeCommit{
						Type:      "knowledge_commit",
						Schema:    model.SchemaVersion,
						Parents:   []string{headExpected},
						CodeState: s.CodeState(),
						Changes:   model.Changes{Add: append([]string(nil), pc.Additions...), Relations: append([]string(nil), pc.Relations...)},
						Message:   pc.Message,
						Author:    "codemem-discovery",
						CreatedAt: now,
					}
					newID, err := s.Put(wrapper)
					if err != nil {
						return err
					}
					useID = newID
				}
			} else {
				useID = pc.CommitID
			}
			finalCommitID = useID
			ok, err := s.CASHead(headExpected, finalCommitID)
			if err != nil {
				return err
			}
			if ok {
				break
			}
			if attempt == headMaxRetries-1 {
				return ErrConcurrentUpdate
			}
		}
		cp.LastPublishedCommit = finalCommitID
	}

	// In every case: clear PendingCommit, Put checkpoint, CAS discovery ref.
	cp.PendingCommit = nil
	cp.UpdatedAt = now
	newCPID, err := putCheckpoint(s, cp)
	if err != nil {
		return err
	}
	return updateDiscoveryRef(s, cpID, newCPID)
}

// --- Status (read-only) --------------------------------------------------------------

// statusLocked builds a StatusReport without writing anything. If checkpoint
// has PendingCommit != nil, status is "recovery_required" with the canonical
// recommended command.
func (r *Runner) statusLocked() (*StatusReport, error) {
	cp, _, err := readCheckpoint(r.Store)
	if err != nil {
		return nil, err
	}
	report := &StatusReport{
		Status:         "not_started",
		CodeStateMatch: true,
		Scanners:       []ScannerReport{},
	}
	if cp == nil {
		return report, nil
	}
	report.StartedAt = cp.StartedAt
	report.UpdatedAt = cp.UpdatedAt
	report.LastPublishedCommit = cp.LastPublishedCommit

	live := r.Store.CodeState()
	report.CodeStateMatch = (cp.CodeState.BaseCommit == live.BaseCommit &&
		cp.CodeState.Branch == live.Branch &&
		cp.CodeState.DirtyPatch == live.DirtyPatch)

	if cp.PendingCommit != nil {
		report.Status = "recovery_required"
		report.RecommendedCommand = "codemem discover continue"
		report.PendingCommit = &PendingCommitReport{
			CommitID:       cp.PendingCommit.CommitID,
			Message:        cp.PendingCommit.Message,
			AdditionsCount: len(cp.PendingCommit.Additions),
			RelationsCount: len(cp.PendingCommit.Relations),
		}
		return report, nil
	}

	// Compute aggregate status.
	anyPartial := false
	allComplete := len(cp.Scanners) > 0
	scannerNames := make([]string, 0, len(cp.Scanners))
	for n := range cp.Scanners {
		scannerNames = append(scannerNames, n)
	}
	sort.Strings(scannerNames)
	for _, name := range scannerNames {
		st := cp.Scanners[name]
		sb := cp.Staged[name]
		publishedCount := 0
		for _, sc := range st.Scopes {
			publishedCount += len(sc.Objects)
		}
		srep := ScannerReport{
			Name:                  name,
			Status:                st.Status,
			ScannerVersion:        st.ScannerVersion,
			TotalEstimate:         st.TotalEstimate,
			DurationMs:            st.DurationMs,
			Error:                 st.Error,
			ScopesProcessed:       len(st.Scopes),
			ObjectsWritten:        publishedCount,
			StagedObjects:         len(sb.Objects),
			SelectedQuestionsSize: len(sb.SelectedQuestions),
		}
		report.Scanners = append(report.Scanners, srep)
		switch st.Status {
		case "complete":
			// ok
		default:
			allComplete = false
			anyPartial = true
		}
	}
	switch {
	case allComplete && len(cp.Scanners) > 0:
		report.Status = "complete"
	case anyPartial:
		report.Status = "partial"
	default:
		report.Status = "not_started"
	}
	return report, nil
}

// --- runLocked (main pipeline) -------------------------------------------------------

// codeStateEqual reports whether two CodeStates are identical for the
// purpose of invalidating a checkpoint.
func codeStateEqual(a, b model.CodeState) bool {
	return a.BaseCommit == b.BaseCommit &&
		a.Branch == b.Branch &&
		a.DirtyPatch == b.DirtyPatch
}

// refreshScopeFingerprints recomputes the current fingerprint for every
// scope present in st.Scopes. For file-scope keys that correspond to
// existing files under root, use tracked/git-blob or sha256 as
// appropriate. Synthetic scopes (keys that don't match any real file and
// whose stored Hash is the all-zero placeholder) are copied forward as-is.
func refreshScopeFingerprints(root string, st model.ScannerState) (map[string]model.ScopeFingerprint, bool) {
	changed := false
	out := map[string]model.ScopeFingerprint{}
	const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"
	for sk, ss := range st.Scopes {
		oldFP := ss.Fingerprint
		// Try interpreting sk as a relative path under root; only if it
		// points to an existing file or directory do we recompute a real
		// fingerprint. Otherwise keep old fingerprint as-is.
		candidate := filepath.Join(root, filepath.FromSlash(sk))
		info, statErr := os.Stat(candidate)
		if statErr == nil && !info.IsDir() {
			fp, err := scopeFingerprint(root, candidate, true)
			if err == nil {
				if fp.Hash != oldFP.Hash || fp.Algo != oldFP.Algo {
					changed = true
				}
				out[sk] = fp
				continue
			}
		}
		// Couldn't stat (deleted scope) → treat as fingerprint change
		// iff old hash was non-zero. Synthetic zero-hash scopes copy
		// forward unchanged.
		if statErr != nil && oldFP.Hash != zeroHash && oldFP.Hash != "" {
			changed = true
			out[sk] = model.ScopeFingerprint{Scope: sk, Algo: "sha256", Hash: ""}
			continue
		}
		out[sk] = oldFP
	}
	return out, changed
}

// invalidateStaleCompleteScanners inspects cp.Scanners and re-evaluates
// whether "complete" scanners actually match current CodeState / version /
// scope fingerprints. Returns true if any scanner was invalidated back to
// "pending" (keeps published Scopes intact so 1:1 supersedes / invalidates
// can be emitted on re-publish).
//
// CodeState mismatch or version mismatch invalidates ALL complete
// scanners wholesale; per-scope staleness only invalidates that one
// scanner's status.
func invalidateStaleCompleteScanners(
	root string,
	cp *model.DiscoveryCheckpoint,
	codeState model.CodeState,
	scanners []Scanner,
) bool {
	anyInvalidated := false
	stateDirty := !codeStateEqual(cp.CodeState, codeState)
	// (1) If CodeState changed, mark every "complete" scanner dirty.
	if stateDirty {
		for _, sc := range scanners {
			sname := sc.Name()
			st, ok := cp.Scanners[sname]
			if !ok {
				continue
			}
			if st.Status == "complete" {
				st.Status = "pending"
				st.Cursor = nil
				st.Error = ""
				cp.Scanners[sname] = st
				anyInvalidated = true
			}
		}
	}
	// (2) Version mismatch → also invalidate that scanner.
	for _, sc := range scanners {
		sname := sc.Name()
		st, ok := cp.Scanners[sname]
		if !ok {
			continue
		}
		if st.ScannerVersion != "" && st.ScannerVersion != sc.Version() && st.Status == "complete" {
			st.Status = "pending"
			st.Cursor = nil
			st.Error = ""
			cp.Scanners[sname] = st
			anyInvalidated = true
		}
	}
	// (3) Recompute fingerprints; any delta invalidates that scanner.
	for _, sc := range scanners {
		sname := sc.Name()
		st, ok := cp.Scanners[sname]
		if !ok || st.Status != "complete" {
			continue
		}
		_, changed := refreshScopeFingerprints(root, st)
		if changed {
			st.Status = "pending"
			st.Cursor = nil
			st.Error = ""
			cp.Scanners[sname] = st
			anyInvalidated = true
		}
	}
	// Any invalidated scanner → wipe its StagedBundle so re-scan produces a
	// fresh staged view without stale content-addressed IDs from the prior
	// published run leaking into mergeStaged.
	if anyInvalidated && cp.Staged != nil {
		for sname := range cp.Scanners {
			st := cp.Scanners[sname]
			if st.Status != "complete" {
				delete(cp.Staged, sname)
			}
		}
	}
	return anyInvalidated
}

// ensureStaged initialises a scanner's StagedBundle if missing.
func ensureStaged(cp *model.DiscoveryCheckpoint, name string, now string) {
	if cp.Staged == nil {
		cp.Staged = map[string]model.StagedBundle{}
	}
	if _, ok := cp.Staged[name]; !ok {
		cp.Staged[name] = model.StagedBundle{
			Objects:           map[string]string{},
			SelectedQuestions: map[string]struct{}{},
			Relations:         map[string]string{},
			CreatedAt:         now,
		}
	}
	sb := cp.Staged[name]
	if sb.Objects == nil {
		sb.Objects = map[string]string{}
	}
	if sb.SelectedQuestions == nil {
		sb.SelectedQuestions = map[string]struct{}{}
	}
	if sb.Relations == nil {
		sb.Relations = map[string]string{}
	}
	cp.Staged[name] = sb
}

// completedScopesForScanner collects ScopeFingerprints for every scope that
// already has a ScopeState in the published checkpoint for a given scanner.
// Used to hand ScanRequest.CompletedScopes so scanners can skip unchanged
// scopes.
func completedScopesForScanner(cp *model.DiscoveryCheckpoint, name string) []model.ScopeFingerprint {
	st, ok := cp.Scanners[name]
	if !ok || st.Scopes == nil {
		return nil
	}
	out := make([]model.ScopeFingerprint, 0, len(st.Scopes))
	for _, sst := range st.Scopes {
		out = append(out, sst.Fingerprint)
	}
	// Sort for determinism (scope path ASC).
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	return out
}

// publishedObjectsUnion builds the third leg of the 3-source evidence lookup:
// all LK→id entries across every published scanner's every ScopeState.
func publishedObjectsUnion(cp *model.DiscoveryCheckpoint) map[string]string {
	out := map[string]string{}
	for _, st := range cp.Scanners {
		if st.Scopes == nil {
			continue
		}
		for _, sst := range st.Scopes {
			for lk, id := range sst.Objects {
				out[lk] = id
			}
		}
	}
	return out
}

// buildScopeStatesAfterPublish constructs the published ScopeState map for a
// completed scanner, applying scope-diff 1:1 rules. For scopes present in
// the previous published map but absent from the newly staged set, behavior
// depends on inventoryComplete.
func buildScopeStatesAfterPublish(
	s *store.Store,
	name string,
	oldScopes map[string]model.ScopeState,
	newScopeObjects map[string]map[string]string, // scope key → LK→ID from staged after completion
	newScopeFPs map[string]model.ScopeFingerprint, // scope key → its FP (newly computed)
	seenScopes []string,
	inventoryComplete bool,
	now string,
) (finalScopes map[string]model.ScopeState, relationIDs []string, err error) {
	finalScopes = map[string]model.ScopeState{}
	seenSet := map[string]struct{}{}
	for _, sk := range seenScopes {
		seenSet[sk] = struct{}{}
	}
	// Determine scope universe.
	oldScopeKeys := make([]string, 0, len(oldScopes))
	for k := range oldScopes {
		oldScopeKeys = append(oldScopeKeys, k)
	}
	sort.Strings(oldScopeKeys)
	newScopeKeys := make([]string, 0, len(newScopeObjects))
	for k := range newScopeObjects {
		newScopeKeys = append(newScopeKeys, k)
	}
	sort.Strings(newScopeKeys)

	// (a) Process every scope in (old ∪ new ∩ seen) respecting inventory gate.
	handled := map[string]struct{}{}
	consider := func(sk string) {
		if _, ok := handled[sk]; ok {
			return
		}
		handled[sk] = struct{}{}
		old := map[string]string{}
		if ost, ok := oldScopes[sk]; ok {
			old = ost.Objects
		}
		newm := newScopeObjects[sk]
		// inventory gate: scope present old, not seen, !complete → copy forward.
		_, wasSeen := seenSet[sk]
		if !inventoryComplete && old != nil && len(newm) == 0 && !wasSeen {
			// Copy forward old state verbatim.
			ost := oldScopes[sk]
			finalScopes[sk] = ost
			return
		}
		supersedes, invalidates, _ := diffScopeState(old, newm)
		if len(supersedes)+len(invalidates) == 0 {
			fmt.Fprintf(os.Stderr, "[DEBUG buildScopeStatesAfterPublish] sk=%q old=%d entries new=%d entries invC=%d invGate=(complete=%v, seen=%v, hasOld=%v)\n",
				sk, len(old), len(newm), len(invalidates), inventoryComplete, wasSeen, len(old) > 0)
			for lk, oid := range old {
				nid, ok := newm[lk]
				fmt.Fprintf(os.Stderr, "  old LK=%s oldID=%s newHas=%v newID=%s same=%v\n", lk, oid[:16], ok, func() string {
					if ok {
						return nid[:16]
					}
					return "-"
				}(), ok && oid == nid)
			}
			for lk, nid := range newm {
				if _, exists := old[lk]; !exists {
					fmt.Fprintf(os.Stderr, "  only_new LK=%s newID=%s\n", lk, nid[:16])
				}
			}
		}
		ss := model.ScopeState{
			Fingerprint: newScopeFPs[sk],
			Objects:     map[string]string{},
		}
		// New and shared LKs → in new Objects map.
		for lk, id := range newm {
			ss.Objects[lk] = id
		}
		// Shared unchanged → already in newm as same id. Drop old-only
		// unless inventory gate kept them (handled above).
		// Emit supersedes relation objects.
		for _, kvPair := range supersedes {
			rel := model.Relation{
				Type:      "relation",
				Schema:    model.SchemaVersion,
				Relation:  "supersedes",
				From:      ss.Objects[kvPair.LogicalKey],
				To:        kvPair.ObjectID,
				Reason:    fmt.Sprintf("scanner %s scope %s re-scanned LK %s", name, sk, kvPair.LogicalKey),
				CreatedAt: now,
			}
			id, e := s.Put(rel)
			if e != nil {
				err = e
				return
			}
			relationIDs = append(relationIDs, id)
		}
		// Emit invalidates via tombstone.
		for _, kvPair := range invalidates {
			ts := model.DiscoveryTombstone{
				Type:      "discovery_tombstone",
				Schema:    model.SchemaVersion,
				Reason:    "scope_deleted",
				Scanner:   name,
				CodeState: s.CodeState(),
				CreatedAt: now,
			}
			tsID, e := s.Put(ts)
			if e != nil {
				err = e
				return
			}
			rel := model.Relation{
				Type:      "relation",
				Schema:    model.SchemaVersion,
				Relation:  "invalidates",
				From:      tsID,
				To:        kvPair.ObjectID,
				Reason:    fmt.Sprintf("scanner %s scope %s LK %s no longer present", name, sk, kvPair.LogicalKey),
				CreatedAt: now,
			}
			rid, e := s.Put(rel)
			if e != nil {
				err = e
				return
			}
			relationIDs = append(relationIDs, rid)
		}
		finalScopes[sk] = ss
	}
	// Iterate ordered.
	for _, k := range newScopeKeys {
		consider(k)
	}
	for _, k := range oldScopeKeys {
		consider(k)
	}
	sort.Strings(relationIDs)
	return finalScopes, relationIDs, err
}

// runLocked is the main entry. It acquires the advisory lock, loads or
// creates the initial checkpoint, runs every scanner with checkpoint/CAS
// bookkeeping between each Scan return, then publishes each complete
// scanner's staged bundle via 2-phase 8-step publish.
func (r *Runner) runLocked(ctx context.Context) (*RunReport, error) {
	s := r.Store
	now := r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)

	// Build report scaffold.
	report := &RunReport{
		Status:    "partial",
		StartedAt: now,
		UpdatedAt: now,
		Scanners:  []ScannerReport{},
	}

	// (i) Acquire advisory lock.
	lock, err := NewLock(s.Root)
	if err != nil {
		report.RecommendedNext = "resolve file permission error then retry"
		return report, err
	}
	if err := lock.Lock(); err != nil {
		if errors.Is(err, ErrLocked) {
			report.Status = "locked"
			report.RecommendedNext = "wait for the other discovery process or remove .codemem/locks/discovery.lock manually"
			return report, ErrLocked
		}
		report.RecommendedNext = "lock acquisition failed"
		return report, err
	}
	defer lock.Unlock()

	// (ii) Load or create initial checkpoint.
	cp, cpID, err := readCheckpoint(s)
	if err != nil {
		return report, err
	}
	codeState := s.CodeState()
	if cp == nil {
		cp = newInitialCheckpoint(codeState, now)
		cpID = "" // empty ref is the "expected old value" for the first CAS
	}
	report.StartedAt = cp.StartedAt

	// (iii) If ModeContinue and PendingCommit exists → recover BEFORE scanning.
	if r.options.Mode == ModeContinue && cp.PendingCommit != nil {
		if err := recoverPendingCommit(r, cp, cpID); err != nil {
			report.RecommendedNext = "recovery failed; retry codemem discover continue"
			return report, err
		}
		// Re-read updated checkpoint id.
		cp, cpID, err = readCheckpoint(s)
		if err != nil {
			return report, err
		}
		if cp == nil {
			return report, fmt.Errorf("discovery: checkpoint vanished after recovery")
		}
	}

	// Build published-objects union for EvidenceKeys 3-source resolve (leg c).
	publishedObjects := publishedObjectsUnion(cp)

	// Before taking the "all complete" shortcut, invalidate any scanner
	// whose CodeState / version / scope fingerprints drifted since last
	// published checkpoint. Invalidated scanners keep published Scopes so
	// re-publish produces 1:1 supersedes/invalidates.
	if cpID != "" {
		_ = invalidateStaleCompleteScanners(s.Root, cp, codeState, r.scanners)
	}

	// All scanners complete already? → fast path.
	if r.options.Mode != ModeInit || cpID != "" {
		allDone := len(cp.Scanners) > 0
		for _, sc := range r.scanners {
			st, ok := cp.Scanners[sc.Name()]
			if !ok || st.Status != "complete" {
				allDone = false
				break
			}
		}
		if allDone {
			report.Status = "already_complete"
			report.PublishedCommit = cp.LastPublishedCommit
			for _, sc := range r.scanners {
				st := cp.Scanners[sc.Name()]
				report.Scanners = append(report.Scanners, ScannerReport{
					Name:            sc.Name(),
					Status:          st.Status,
					ScannerVersion:  st.ScannerVersion,
					ScopesProcessed: len(st.Scopes),
					TotalEstimate:   st.TotalEstimate,
					DurationMs:      st.DurationMs,
					Error:           st.Error,
				})
			}
			return report, nil
		}
	}

	// Per-scanner reports map (name → report) for incremental updates.
	perScannerReport := map[string]*ScannerReport{}
	for _, sc := range r.scanners {
		perScannerReport[sc.Name()] = &ScannerReport{
			Name:           sc.Name(),
			ScannerVersion: sc.Version(),
		}
	}

	// (iv) For each scanner: loop Scan → resolve → merge → checkpoint CAS.
	var lastPublishErr error
	for _, sc := range r.scanners {
		sname := sc.Name()
		ensureStaged(cp, sname, now)
		scannerStart := r.timeNow()
		if _, ok := cp.Scanners[sname]; !ok {
			cp.Scanners[sname] = model.ScannerState{
				Status:         "pending",
				ScannerVersion: sc.Version(),
				Scopes:         map[string]model.ScopeState{},
			}
		}

		rep := perScannerReport[sname]

		// Scope bookkeeping for post-publish diff: per scope key, collect
		// latest LK→ID map & fingerprint.
		perScopeObjects := map[string]map[string]string{}
		perScopeFPs := map[string]model.ScopeFingerprint{}
		var lastSeenScopes []string
		lastInventoryComplete := false

		for {
			// Build ScanRequest.
			st := cp.Scanners[sname]
			req := ScanRequest{
				Root:            s.Root,
				CodeState:       codeState,
				Cursor:          st.Cursor,
				CompletedScopes: completedScopesForScanner(cp, sname),
			}
			result, scanErr := sc.Scan(ctx, req)
			r.Tick()
			if scanErr != nil {
				rep.Error = scanErr.Error()
				st.Error = scanErr.Error()
				st.Status = "error"
				cp.Scanners[sname] = st
				break
			}
			// Check context.
			if ctx.Err() != nil && ctx.Err() != context.Canceled {
				rep.Error = ctx.Err().Error()
				st.Error = ctx.Err().Error()
				st.Status = "error"
				cp.Scanners[sname] = st
				break
			}

			nowIter := r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)
			rep.TotalEstimate = result.TotalEstimate
			st.TotalEstimate = result.TotalEstimate
			rep.EvidenceDeltaSize += len(result.EvidenceDelta)
			rep.SelectedQuestionsSize = len(result.SelectedQuestions)

			// --- Write all candidates this batch (EvidenceDelta + SelectedQuestions).
			batchLKToID := map[string]string{}
			combined := make([]*CandidateObject, 0, len(result.EvidenceDelta)+len(result.SelectedQuestions))
			for i := range result.EvidenceDelta {
				combined = append(combined, &result.EvidenceDelta[i])
			}
			for i := range result.SelectedQuestions {
				combined = append(combined, &result.SelectedQuestions[i])
			}
			// Deterministic Put order: evidence first so Claim/Question can
			// resolve EvidenceKeys within the same batch; then relations,
			// claims, questions. Within each tier, sort by LogicalKey.
			typeOrder := func(c *CandidateObject) int {
				switch {
				case c.Evidence != nil:
					return 0
				case c.Relation != nil:
					return 1
				case c.Claim != nil:
					return 2
				case c.Question != nil:
					return 3
				}
				return 9
			}
			sort.Slice(combined, func(i, j int) bool {
				ti, tj := typeOrder(combined[i]), typeOrder(combined[j])
				if ti != tj {
					return ti < tj
				}
				return combined[i].LogicalKey < combined[j].LogicalKey
			})
			for _, cptr := range combined {
				// Resolve EvidenceKeys BEFORE put for Claim/Question bodies:
				// we need batch LK→id so far + staged + published. Build a
				// temporary union.
				if len(cptr.EvidenceKeys) > 0 {
					union := map[string]string{}
					for k, v := range publishedObjects {
						union[k] = v
					}
					sb := cp.Staged[sname]
					for k, v := range sb.Objects {
						union[k] = v
					}
					for k, v := range batchLKToID {
						union[k] = v
					}
					if _, err := resolveEvidenceKeys(cptr, union); err != nil {
						rep.Error = err.Error()
						st.Error = err.Error()
						st.Status = "error"
						cp.Scanners[sname] = st
						lastPublishErr = err
						goto scannerDone
					}
				}
				id, err := putCandidate(s, cptr, nowIter)
				if err != nil {
					rep.Error = err.Error()
					st.Error = err.Error()
					st.Status = "error"
					cp.Scanners[sname] = st
					lastPublishErr = err
					goto scannerDone
				}
				batchLKToID[cptr.LogicalKey] = id
			}

			// --- Merge into staged bundle.
			sb := cp.Staged[sname]
			mergeStaged(&sb, result, batchLKToID)
			cp.Staged[sname] = sb
			rep.StagedObjects = len(sb.Objects)

			// --- Update scope bookkeeping (SeenScopes sorted) & fingerprints.
			lastSeenScopes = append([]string(nil), result.SeenScopes...)
			sort.Strings(lastSeenScopes)
			lastInventoryComplete = result.InventoryComplete

			// For each SeenScope that is a single file, compute or refresh FP.
			for _, sk := range lastSeenScopes {
				// LK→ID map for this scope is approximated by collecting the
				// keys whose LK starts with scanner+version+scope. For
				// simplicity & to match spec's per-scope state, we rebuild
				// from staged.Objects at publish time.
				_ = sk
			}

			// --- Update ScannerState (status staged + cursor).
			st.Cursor = result.NextCursor
			if result.Complete {
				st.Status = "staged"
			} else if ctx.Err() != nil {
				st.Status = "timeout"
			} else {
				st.Status = "running"
			}
			cp.Scanners[sname] = st

			// --- Write checkpoint & CAS discovery ref.
			cp.UpdatedAt = nowIter
			newCPID, err := putCheckpoint(s, cp)
			if err != nil {
				lastPublishErr = err
				goto scannerDone
			}
			if err := updateDiscoveryRef(s, cpID, newCPID); err != nil {
				lastPublishErr = err
				goto scannerDone
			}
			cpID = newCPID

			// If complete → publishScannerComplete now; if cancel → break.
			if result.Complete {
				lastInventoryComplete = result.InventoryComplete
				break
			}
			if ctx.Err() != nil {
				break
			}
		}

	scannerDone:
		// Finalize duration.
		rep.DurationMs = int(r.timeNow().Sub(scannerStart).Milliseconds())

		// If scanner reached staged=complete state → run 8-step publish.
		st := cp.Scanners[sname]
		if st.Status == "staged" && lastPublishErr == nil {
			// Assemble per-scope LK→ID maps from staged.Objects using scope
			// prefix convention: LK = "scanner:version:scope:...".
			scopePrefix := sname + ":" + sc.Version() + ":"
			sb := cp.Staged[sname]
			for lk, id := range sb.Objects {
				remain := strings.TrimPrefix(lk, scopePrefix)
				if remain == lk {
					// Cross-scanner reference; include under a sentinel.
					continue
				}
				// Third colon ends scope key (scope can itself contain colons
				// for non-file module scopes; use the last segment before
				// the fixed ":kind:suffix"). To stay safe for this MVP, we
				// approximate by taking the segment between version-prefix
				// and the two final :kind:suffix pieces.
				parts := strings.Split(remain, ":")
				if len(parts) < 3 {
					continue
				}
				scopeKey := strings.Join(parts[:len(parts)-2], ":")
				if perScopeObjects[scopeKey] == nil {
					perScopeObjects[scopeKey] = map[string]string{}
				}
				perScopeObjects[scopeKey][lk] = id
				// If SeenScope matches a real file, compute its real fingerprint
				// so subsequent runs can detect changes without relying on the
				// zero-hash placeholder.
				if _, ok := perScopeFPs[scopeKey]; !ok {
					candidate := filepath.Join(s.Root, filepath.FromSlash(scopeKey))
					info, statErr := os.Stat(candidate)
					if statErr == nil && !info.IsDir() {
						if fp, ferr := scopeFingerprint(s.Root, candidate, true); ferr == nil {
							perScopeFPs[scopeKey] = fp
							continue
						}
					}
					perScopeFPs[scopeKey] = model.ScopeFingerprint{
						Scope: scopeKey,
						Algo:  "sha256",
						Hash:  "0000000000000000000000000000000000000000000000000000000000000000",
					}
				}
			}
			// If lastSeenScopes is empty, fall back to all perScopeObjects keys.
			if len(lastSeenScopes) == 0 {
				for sk := range perScopeObjects {
					lastSeenScopes = append(lastSeenScopes, sk)
				}
				sort.Strings(lastSeenScopes)
			}
			// Build final scope states + relation objects (supersedes/invalidates).
			oldScopes := st.Scopes
			if oldScopes == nil {
				oldScopes = map[string]model.ScopeState{}
			}
			nowPub := r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)
			finalScopes, relIDs, err := buildScopeStatesAfterPublish(
				s, sname, oldScopes, perScopeObjects, perScopeFPs,
				lastSeenScopes, lastInventoryComplete, nowPub)
			if err != nil {
				rep.Error = err.Error()
				st.Error = err.Error()
				st.Status = "error"
				cp.Scanners[sname] = st
			} else {
				// Assemble final Changes.Add: union of staged.Objects ids +
				// SelectedQuestions ids (already in Objects), plus any
				// tombstones/relations already put for scope diff.
				stagedObjIDs := make([]string, 0, len(sb.Objects))
				// Deduplicate by id because two different LKs can share one
				// object body (impossible here but defensive).
				idSet := map[string]struct{}{}
				for _, id := range sb.Objects {
					if _, ok := idSet[id]; !ok {
						idSet[id] = struct{}{}
						stagedObjIDs = append(stagedObjIDs, id)
					}
				}
				// Append any previously published relations (from
				// buildScopeStatesAfterPublish these are already in relIDs).
				additionsSet := map[string]struct{}{}
				for _, id := range stagedObjIDs {
					additionsSet[id] = struct{}{}
				}
				// Sort additions by id to keep SHA-stable commit ordering.
				additions := make([]string, 0, len(additionsSet))
				for id := range additionsSet {
					additions = append(additions, id)
				}
				sort.Strings(additions)
				relationsFinal := relIDs
				// Also include staged.Relations entries (supersedes/invalidates
				// pre-loaded there; currently mergeStaged never writes them
				// but defensively include).
				sbRels := make([]string, 0, len(sb.Relations))
				for _, rid := range sb.Relations {
					sbRels = append(sbRels, rid)
				}
				sort.Strings(sbRels)
				if len(sbRels) > 0 {
					merged := make([]string, 0, len(relationsFinal)+len(sbRels))
					seenR := map[string]struct{}{}
					for _, id := range relationsFinal {
						if _, exists := seenR[id]; !exists {
							merged = append(merged, id)
							seenR[id] = struct{}{}
						}
					}
					for _, id := range sbRels {
						if _, exists := seenR[id]; !exists {
							merged = append(merged, id)
							seenR[id] = struct{}{}
						}
					}
					sort.Strings(merged)
					relationsFinal = merged
				}
				message := fmt.Sprintf("discovery: scanner %s complete", sname)
				newHead, err := publishScannerComplete(r, sname, finalScopes,
					additions, relationsFinal, cpID, message, cp)
				if err != nil {
					rep.Error = err.Error()
					st.Error = err.Error()
					st.Status = "error"
					cp.Scanners[sname] = st
					lastPublishErr = err
				} else {
					report.PublishedCommit = newHead
					rep.Status = "complete"
					rep.ObjectsWritten = len(additions)
					rep.ScopesProcessed = len(finalScopes)
					// Refresh cp/cpID from disk (publishScannerComplete changed it).
					cp, cpID, err = readCheckpoint(s)
					if err != nil {
						return report, err
					}
					if cp == nil {
						return report, fmt.Errorf("discovery: checkpoint vanished after publish")
					}
					// Clear the staged bundle: its contents are published to
					// HEAD now. Leaving it stale would cause mergeStaged on a
					// subsequent re-run to silently skip new Put IDs when LKs
					// collide (same logical key re-scanned with new body).
					if cp.Staged != nil {
						if _, exists := cp.Staged[sname]; exists {
							delete(cp.Staged, sname)
							updatedID, cerr := putCheckpoint(s, cp)
							if cerr == nil {
								if uerr := updateDiscoveryRef(s, cpID, updatedID); uerr == nil {
									cpID = updatedID
									cp, _, _ = readCheckpoint(s)
								}
							}
						}
					}
					publishedObjects = publishedObjectsUnion(cp)
				}
			}
		}
		// Fill status in report entry for non-complete paths.
		if rep.Status == "" {
			rep.Status = st.Status
		}
		if rep.ObjectsWritten == 0 {
			rep.ObjectsWritten = 0
		}
	}

	// (v) Rebuild index — stubbed as no-op for now (index.Rebuild wired in
	// final command layer). We keep the explicit structural hook.
	_ = rebuildIndexStub

	// (vi) Aggregate overall status & canonical report.
	report.UpdatedAt = r.timeNow().UTC().Truncate(time.Second).Format(time.RFC3339)
	scannerNamesOrdered := make([]string, 0, len(perScannerReport))
	for n := range perScannerReport {
		scannerNamesOrdered = append(scannerNamesOrdered, n)
	}
	sort.Strings(scannerNamesOrdered)
	anyError := false
	anyPartial := false
	allComplete := true
	if len(r.scanners) == 0 {
		allComplete = false
	}
	for _, n := range scannerNamesOrdered {
		sr := *perScannerReport[n]
		report.Scanners = append(report.Scanners, sr)
		switch sr.Status {
		case "complete":
		case "error":
			allComplete = false
			anyError = true
		default:
			allComplete = false
			anyPartial = true
		}
	}
	switch {
	case ctx.Err() != nil && !allComplete:
		report.Status = "timeout"
		report.RecommendedNext = "codemem discover continue"
	case anyError && errors.Is(lastPublishErr, ErrConcurrentUpdate):
		report.Status = "concurrent_update"
		report.RecommendedNext = "retry codemem discover continue"
	case anyError:
		report.Status = "error"
		report.RecommendedNext = "check errors above and retry codemem discover continue"
	case anyPartial:
		report.Status = "partial"
		report.RecommendedNext = "codemem discover continue"
	case allComplete:
		report.Status = "complete"
	}
	if cp != nil {
		report.PublishedCommit = cp.LastPublishedCommit
	}
	return report, nil
}

// rebuildIndexStub is a placeholder. The index.Rebuild hook will be wired in
// the command layer by Task 6/7.
var rebuildIndexStub = func() {}
