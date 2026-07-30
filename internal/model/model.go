package model

import "time"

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
