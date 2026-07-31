package model

import (
	"encoding/json"
	"time"
)

const SchemaVersion = 1

type CodeState struct {
	BaseCommit string `json:"base_commit,omitempty"`
	Branch     string `json:"branch,omitempty"`
	DirtyPatch string `json:"dirty_patch,omitempty"`
}

type Scope struct {
	Modules []string `json:"modules,omitempty"`
	Symbols []string `json:"symbols,omitempty"`
	Files   []string `json:"files,omitempty"`
}

type Confidence struct {
	Level string  `json:"level"`
	Score float64 `json:"score"`
}

type Evidence struct {
	Type       string         `json:"type"`
	Schema     int            `json:"schema"`
	Kind       string         `json:"kind"`
	Source     EvidenceSource `json:"source"`
	Summary    string         `json:"summary"`
	Captured   string         `json:"captured_at"`
	CapturedBy string         `json:"captured_by,omitempty"`
}

type EvidenceSource struct {
	Commit   string `json:"commit,omitempty"`
	Path     string `json:"path,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	BlobHash string `json:"blob_hash,omitempty"`
	LineFrom int    `json:"line_from,omitempty"`
	LineTo   int    `json:"line_to,omitempty"`
}

type Claim struct {
	Type                   string     `json:"type"`
	Schema                 int        `json:"schema"`
	ClaimKind              string     `json:"claim_kind"`
	Scope                  Scope      `json:"scope"`
	Statement              string     `json:"statement"`
	Reason                 string     `json:"reason,omitempty"`
	Confidence             Confidence `json:"confidence"`
	Evidence               []string   `json:"evidence,omitempty"`
	Constraints            []string   `json:"constraints,omitempty"`
	InvalidationConditions []string   `json:"invalidation_conditions,omitempty"`
	CreatedAt              string     `json:"created_at"`
}

type Question struct {
	Type                  string   `json:"type"`
	Schema                int      `json:"schema"`
	Scope                 Scope    `json:"scope"`
	Question              string   `json:"question"`
	CandidateExplanations []string `json:"candidate_explanations,omitempty"`
	Evidence              []string `json:"evidence,omitempty"`
	Risk                  string   `json:"risk"`
	StopPolicy            string   `json:"stop_policy,omitempty"`
	CreatedAt             string   `json:"created_at"`
}

type Answer struct {
	Type       string `json:"type"`
	Schema     int    `json:"schema"`
	Question   string `json:"question_id"`
	Answer     string `json:"answer"`
	AnsweredBy string `json:"answered_by,omitempty"`
	CreatedAt  string `json:"created_at"`
}

type Change struct {
	Type      string `json:"type"`
	Schema    int    `json:"schema"`
	Phase     string `json:"phase"`
	Title     string `json:"title,omitempty"`
	Intent    string `json:"intent,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Source    string `json:"source,omitempty"`
	Scope     Scope  `json:"scope"`
	StartedBy string `json:"started_by,omitempty"`
	CreatedAt string `json:"created_at"`
}

type Relation struct {
	Type      string `json:"type"`
	Schema    int    `json:"schema"`
	Relation  string `json:"relation"`
	From      string `json:"from"`
	To        string `json:"to"`
	Reason    string `json:"reason,omitempty"`
	CreatedAt string `json:"created_at"`
}

type Changes struct {
	Add       []string `json:"add,omitempty"`
	Relations []string `json:"relations,omitempty"`
}

type KnowledgeCommit struct {
	Type      string    `json:"type"`
	Schema    int       `json:"schema"`
	Parents   []string  `json:"parents"`
	CodeState CodeState `json:"code_state"`
	Changes   Changes   `json:"changes"`
	Message   string    `json:"message"`
	Author    string    `json:"author,omitempty"`
	CreatedAt string    `json:"created_at"`
}

func Now() string {
	return time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
}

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
	Objects     map[string]string `json:"objects"`
}

type ScopeFingerprint struct {
	Scope string `json:"scope"`
	Algo  string `json:"algo"`
	Hash  string `json:"hash"`
}

type StagedBundle struct {
	Objects           map[string]string   `json:"objects"`
	SelectedQuestions map[string]struct{} `json:"selected_questions"`
	Relations         map[string]string   `json:"relations"`
	CreatedAt         string              `json:"created_at"`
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
	Reason    string    `json:"reason"`
	Scanner   string    `json:"scanner"`
	CodeState CodeState `json:"code_state"`
	CreatedAt string    `json:"created_at"`
}
