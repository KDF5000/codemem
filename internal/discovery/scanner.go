package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

// --- Scanner interface ---------------------------------------------------------------

// ScanRequest carries the immutable inputs for a single Scanner.Scan call.
type ScanRequest struct {
	Root            string
	CodeState       model.CodeState
	Cursor          json.RawMessage
	CompletedScopes []model.ScopeFingerprint
}

// ScanResult is the output of a single Scanner.Scan call. It splits into
// EvidenceDelta (merge-increment, never dropped) and SelectedQuestions
// (full-snapshot replace).
type ScanResult struct {
	EvidenceDelta     []CandidateObject
	SelectedQuestions []CandidateObject
	SeenScopes        []string
	InventoryComplete bool
	NextCursor        json.RawMessage
	Complete          bool
	TotalEstimate     int
}

// CandidateObject is a scanner output. It must NOT contain CreatedAt or
// CapturedAt timestamps — those are filled only at publish time.
type CandidateObject struct {
	Claim        *model.Claim
	Evidence     *model.Evidence
	Question     *model.Question
	Relation     *model.Relation
	LogicalKey   string
	EvidenceKeys []string

	// Test-injected overrides for Better() sorting when Question.Scope is
	// unavailable. Used exclusively by T19/T20 fixture helpers.
	_testPath     string
	_testLine     int
	_testPriority int
}

// Scanner is the pure, read-only interface implemented by every knowledge
// discovery module. Scanners never produce side effects.
type Scanner interface {
	Name() string
	Version() string
	Scan(ctx context.Context, req ScanRequest) (ScanResult, error)
}

// --- Runner -------------------------------------------------------------------------

// ErrConcurrentUpdate is returned when CAS on either ref fails because
// another process advanced it in between. Caller should retry from the top.
var ErrConcurrentUpdate = errors.New("discovery: concurrent update detected on refs")

// ErrRecoveryRequired is returned by Status-mode callers that would need to
// write recovery steps but are read-only.
var ErrRecoveryRequired = errors.New("discovery: pending commit detected; run codemem discover continue")

// RunnerMode describes how Run() interprets an existing checkpoint.
type RunnerMode string

const (
	ModeInit     RunnerMode = "init"
	ModeContinue RunnerMode = "continue"
	ModeStatus   RunnerMode = "status"
)

// RunnerOptions carries production config plus deterministic injection hooks
// for tests.
type RunnerOptions struct {
	Mode        RunnerMode
	NowFn       func() time.Time
	Timeout     time.Duration // 0 = no timeout
	CancelAfter int           // cancel after N scanner ticks (deterministic); -1 = never
	CrashAfter  int           // panic after N object Puts inside a publish tx; -1 = never
	// FakeScanners override the default 3-scanner set in tests.
	FakeScanners []Scanner
	// CancelCallback, if set, is invoked after the CancelAfter-th tick.
	// Tests inject the ctx-cancel function here.
	CancelCallback func()
}

// Runner drives scanners and the checkpoint/HEAD transaction. It is the
// ONLY owner of a *store.Store write handle.
type Runner struct {
	Store *store.Store

	mu       sync.Mutex
	scanners []Scanner
	options  RunnerOptions
	timeNow  func() time.Time

	// tickCount tracks ticks seen so far. Used by CancelAfter.
	tickCount int
}

// NewRunner constructs a Runner. If options.FakeScanners is non-empty it is
// used verbatim; otherwise the default three scanners are instantiated.
func NewRunner(s *store.Store, opts RunnerOptions) *Runner {
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	r := &Runner{
		Store:    s,
		scanners: opts.FakeScanners,
		options:  opts,
		timeNow:  nowFn,
	}
	if r.options.CancelAfter <= 0 {
		r.options.CancelAfter = -1
	}
	if r.options.CrashAfter <= 0 {
		r.options.CrashAfter = -1
	}
	if len(r.scanners) == 0 {
		r.scanners = defaultScanners()
	}
	return r
}

// defaultScanners returns the three production scanners. Called on-demand by
// NewRunner so tests can fully bypass.
func defaultScanners() []Scanner {
	return []Scanner{
		&ModuleStructureScanner{},
		&EntryPointScanner{},
		&SpecialCaseScanner{},
	}
}

// Tick increments tick count and triggers deterministic CancelAfter. Called
// by scanners at each yield point; tests control CancelAfter via RunnerOptions.
func (r *Runner) Tick() {
	r.mu.Lock()
	r.tickCount++
	cancel := r.options.CancelAfter > 0 && r.tickCount >= r.options.CancelAfter && r.options.CancelCallback != nil
	cb := r.options.CancelCallback
	r.mu.Unlock()
	if cancel {
		cb()
	}
}

// ScannerReport mirrors the JSON output per-scanner fields (§6)
type ScannerReport struct {
	Name                  string `json:"name"`
	Status                string `json:"status"`
	ScannerVersion        string `json:"scanner_version"`
	ScopesProcessed       int    `json:"scopes_processed"`
	ObjectsWritten        int    `json:"objects_written"`
	StagedObjects         int    `json:"staged_objects"`
	EvidenceDeltaSize     int    `json:"evidence_delta_size"`
	SelectedQuestionsSize int    `json:"selected_questions_size"`
	TotalEstimate         int    `json:"total_estimate"`
	DurationMs            int    `json:"duration_ms,omitempty"`
	Error                 string `json:"error,omitempty"`
	EligibleQuestionsSeen *int   `json:"eligible_questions_seen,omitempty"`
	Truncated             *bool  `json:"truncated,omitempty"`
	TruncatedRemaining    *int   `json:"truncated_remaining_questions,omitempty"`
	InventoryComplete     *bool  `json:"inventory_complete,omitempty"`
}

// RunReport is the JSON object written to stdout by init/discover-continue.
type RunReport struct {
	Status          string          `json:"status"`
	Scanners        []ScannerReport `json:"scanners"`
	StartedAt       string          `json:"started_at"`
	UpdatedAt       string          `json:"updated_at"`
	PublishedCommit string          `json:"published_commit,omitempty"`
	RecommendedNext string          `json:"recommended_next,omitempty"`
}

// StatusReport is the read-only status JSON (discover status --json).
type StatusReport struct {
	Status              string               `json:"status"`
	CodeStateMatch      bool                 `json:"code_state_match"`
	StartedAt           string               `json:"started_at,omitempty"`
	UpdatedAt           string               `json:"updated_at,omitempty"`
	LastPublishedCommit string               `json:"last_published_commit,omitempty"`
	PendingCommit       *PendingCommitReport `json:"pending_commit,omitempty"`
	RecommendedCommand  string               `json:"recommended_command,omitempty"`
	Scanners            []ScannerReport      `json:"scanners"`
}

// PendingCommitReport exposes non-sensitive fields of PendingCommit.
type PendingCommitReport struct {
	CommitID       string `json:"commit_id"`
	Message        string `json:"message"`
	AdditionsCount int    `json:"additions_count"`
	RelationsCount int    `json:"relations_count"`
}

// Run runs the discovery pipeline (see checkpoint.go).
// Stubs here; the real implementation lives in checkpoint.go to keep files
// focused. We forward to runLocked to keep tests compiling.
func (r *Runner) Run(ctx context.Context) (rep *RunReport, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			if rep == nil {
				rep = &RunReport{Status: "crashed"}
			}
			rep.RecommendedNext = "codemem discover continue"
			err = fmt.Errorf("discovery runner panic: %v", rec)
		}
	}()
	return r.runLocked(ctx)
}

// Status performs a read-only status query. NEVER writes.
func (r *Runner) Status() (*StatusReport, error) {
	return r.statusLocked()
}
