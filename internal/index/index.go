package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
	_ "modernc.org/sqlite"
)

const schema = `
PRAGMA journal_mode=WAL;
CREATE TABLE objects (id TEXT PRIMARY KEY, type TEXT NOT NULL, body TEXT NOT NULL);
CREATE TABLE commits (id TEXT PRIMARY KEY, created_at TEXT, message TEXT, body TEXT NOT NULL);
CREATE TABLE commit_parents (commit_id TEXT, parent_id TEXT, PRIMARY KEY(commit_id,parent_id));
CREATE TABLE commit_objects (commit_id TEXT, object_id TEXT, role TEXT, PRIMARY KEY(commit_id,object_id,role));
CREATE TABLE claims (id TEXT PRIMARY KEY, kind TEXT, statement TEXT, reason TEXT, confidence TEXT, body TEXT);
CREATE TABLE scopes (object_id TEXT, scope TEXT, PRIMARY KEY(object_id,scope));
CREATE TABLE questions (id TEXT PRIMARY KEY, question TEXT, risk TEXT, body TEXT);
CREATE TABLE relations (id TEXT PRIMARY KEY, relation TEXT, source_id TEXT, target_id TEXT, body TEXT);
CREATE VIRTUAL TABLE search USING fts5(object_id UNINDEXED, kind, text, scope);
`

type Result struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Scope      string   `json:"scope"`
	Status     string   `json:"status,omitempty"`
	Confidence string   `json:"confidence,omitempty"`
	Evidence   []string `json:"evidence,omitempty"`
	Relevance  float64  `json:"relevance,omitempty"`
	Warning    string   `json:"warning,omitempty"`
}

func Rebuild(s *store.Store) (map[string]int, error) {
	path := s.DBPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	counts := map[string]int{"objects": 0, "commits": 0, "claims": 0, "questions": 0, "relations": 0}
	commits, err := s.WalkCommits("")
	if err != nil {
		return nil, err
	}
	for _, item := range commits {
		body, _ := json.Marshal(item.Commit)
		if _, err = tx.Exec("INSERT INTO commits VALUES(?,?,?,?)", item.ID, item.Commit.CreatedAt, item.Commit.Message, string(body)); err != nil {
			return nil, err
		}
		for _, parent := range item.Commit.Parents {
			if _, err = tx.Exec("INSERT INTO commit_parents VALUES(?,?)", item.ID, parent); err != nil {
				return nil, err
			}
		}
		for _, id := range item.Commit.Changes.Add {
			if _, err = tx.Exec("INSERT INTO commit_objects VALUES(?,?,?)", item.ID, id, "add"); err != nil {
				return nil, err
			}
		}
		for _, id := range item.Commit.Changes.Relations {
			if _, err = tx.Exec("INSERT INTO commit_objects VALUES(?,?,?)", item.ID, id, "relation"); err != nil {
				return nil, err
			}
		}
		counts["commits"]++
	}
	reachable, err := s.Reachable("")
	if err != nil {
		return nil, err
	}
	for id := range reachable {
		raw, err := rawObject(s, id)
		if err != nil {
			return nil, err
		}
		kind, _ := raw["type"].(string)
		body, _ := json.Marshal(raw)
		if _, err = tx.Exec("INSERT INTO objects VALUES(?,?,?)", id, kind, string(body)); err != nil {
			return nil, err
		}
		scopes := extractScopes(raw)
		for _, scope := range scopes {
			if _, err = tx.Exec("INSERT OR IGNORE INTO scopes VALUES(?,?)", id, scope); err != nil {
				return nil, err
			}
		}
		text, searchKind := searchable(raw)
		switch kind {
		case "claim":
			confidence, _ := json.Marshal(raw["confidence"])
			_, err = tx.Exec("INSERT INTO claims VALUES(?,?,?,?,?,?)", id, stringValue(raw["claim_kind"]), stringValue(raw["statement"]), stringValue(raw["reason"]), string(confidence), string(body))
			counts["claims"]++
		case "question":
			_, err = tx.Exec("INSERT INTO questions VALUES(?,?,?,?)", id, stringValue(raw["question"]), stringValue(raw["risk"]), string(body))
			counts["questions"]++
		case "relation":
			_, err = tx.Exec("INSERT INTO relations VALUES(?,?,?,?,?)", id, stringValue(raw["relation"]), stringValue(raw["from"]), stringValue(raw["to"]), string(body))
			counts["relations"]++
		}
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT INTO search VALUES(?,?,?,?)", id, searchKind, text, strings.Join(scopes, " ")); err != nil {
			return nil, err
		}
		counts["objects"]++
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return counts, nil
}

func Ensure(s *store.Store) (*sql.DB, error) {
	if _, err := os.Stat(s.DBPath()); os.IsNotExist(err) {
		if _, err := Rebuild(s); err != nil {
			return nil, err
		}
	}
	// Queries must work in read-only agent sandboxes. Rebuild is the only
	// writable path; normal context/preflight/export queries use SQLite's
	// read-only URI and never attempt WAL/schema writes.
	db, err := sql.Open("sqlite", "file:"+s.DBPath()+"?mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type SearchOptions struct {
	Confidence string
	Kind       string
	Scope      string
}

func Search(s *store.Store, query string, limit int) ([]Result, error) {
	return SearchWithOptions(s, query, limit, SearchOptions{})
}

func SearchWithOptions(s *store.Store, query string, limit int, options SearchOptions) ([]Result, error) {
	db, err := Ensure(s)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	filtered, err := FilteredObjectIDs(db)
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	if strings.TrimSpace(query) == "" {
		sqlLimit := limit
		if options.Confidence != "" || options.Kind != "" || options.Scope != "" {
			sqlLimit = limit * 10
		}
		rows, err = db.Query("SELECT object_id,kind,text,scope,bm25(search) FROM search ORDER BY bm25(search) LIMIT ?", sqlLimit)
	} else {
		tokens := strings.Fields(strings.ReplaceAll(query, `"`, ""))
		for i := range tokens {
			tokens[i] = `"` + strings.ReplaceAll(tokens[i], `"`, "") + `"`
		}
		sqlLimit := limit
		if options.Confidence != "" || options.Kind != "" || options.Scope != "" {
			sqlLimit = limit * 10
		}
		rows, err = db.Query("SELECT object_id,kind,text,scope,bm25(search) FROM search WHERE search MATCH ? ORDER BY bm25(search) LIMIT ?", strings.Join(tokens, " OR "), sqlLimit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []Result
	for rows.Next() {
		var result Result
		var rank float64
		if err := rows.Scan(&result.ID, &result.Kind, &result.Text, &result.Scope, &rank); err != nil {
			return nil, err
		}
		result.Relevance = -rank
		if _, drop := filtered[result.ID]; drop {
			continue
		}
		if options.Kind != "" && result.Kind != options.Kind {
			continue
		}
		if options.Scope != "" && !strings.Contains(strings.ToLower(result.Scope), strings.ToLower(filepath.ToSlash(options.Scope))) {
			continue
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range results {
		var raw map[string]any
		if err := s.Get(results[i].ID, &raw); err != nil {
			return nil, err
		}
		if confidence, ok := raw["confidence"].(map[string]any); ok {
			results[i].Confidence = stringValue(confidence["level"])
			if results[i].Confidence == "inferred" {
				results[i].Warning = "inferred claim requires verification"
			}
		}
		if options.Confidence != "" && results[i].Confidence != options.Confidence {
			results[i].ID = ""
			continue
		}
		if evidence, ok := raw["evidence"].([]any); ok {
			for _, id := range evidence {
				results[i].Evidence = append(results[i].Evidence, fmt.Sprint(id))
			}
		}
	}
	filteredResults := results[:0]
	for _, result := range results {
		if result.ID != "" {
			filteredResults = append(filteredResults, result)
		}
	}
	results = filteredResults
	if len(results) > limit {
		results = results[:limit]
	}
	queryLower := strings.ToLower(query)
	for i := range results {
		for _, token := range strings.Fields(queryLower) {
			if token != "" && strings.Contains(strings.ToLower(results[i].Scope), token) {
				results[i].Relevance += 2
			}
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Relevance > results[j].Relevance
	})
	resolved, err := resolvedQuestionsDB(db)
	if err != nil {
		return nil, err
	}
	for i := range results {
		if results[i].Kind == "question" {
			if resolved[results[i].ID] {
				results[i].Status = "resolved"
			} else {
				results[i].Status = "open"
			}
		}
	}
	return results, nil
}

// FilteredObjectIDs returns the set of object IDs that should be HIDDEN from
// user-facing search / context / preflight results. Currently: any object
// that is the TARGET of a `supersedes` or `invalidates` relation.
func FilteredObjectIDs(db *sql.DB) (map[string]struct{}, error) {
	rows, err := db.Query("SELECT target_id FROM relations WHERE relation IN ('supersedes','invalidates')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// RelationTargets returns a map target_id → relation_name for targets of any
// of the given relation types. Used by export tagging.
func RelationTargets(db *sql.DB, types ...string) (map[string]string, error) {
	if len(types) == 0 {
		types = []string{"supersedes", "invalidates"}
	}
	q := "SELECT target_id, relation FROM relations WHERE relation IN (?" + strings.Repeat(",?", len(types)-1) + ")"
	args := make([]any, len(types))
	for i, t := range types {
		args[i] = t
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, rel string
		if err := rows.Scan(&id, &rel); err != nil {
			return nil, err
		}
		if existing, ok := out[id]; !ok || rel == "supersedes" || (rel == "invalidates" && existing != "supersedes") {
			out[id] = rel
		}
	}
	return out, rows.Err()
}

func ResolvedQuestions(s *store.Store) (map[string]bool, error) {
	db, err := Ensure(s)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return resolvedQuestionsDB(db)
}

func resolvedQuestionsDB(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query("SELECT target_id FROM relations WHERE relation='resolves'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}

func rawObject(s *store.Store, id string) (map[string]any, error) {
	var raw map[string]any
	if err := s.Get(id, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func extractScopes(raw map[string]any) []string {
	value := raw["scope"]
	if value == nil {
		value = raw["subject"]
	}
	if value == nil && raw["type"] == "evidence" {
		value = raw["source"]
	}
	var result []string
	if scope, ok := value.(map[string]any); ok {
		for _, child := range scope {
			switch typed := child.(type) {
			case []any:
				for _, item := range typed {
					result = appendScope(result, fmt.Sprint(item))
				}
			case string:
				if typed != "" {
					result = appendScope(result, typed)
				}
			}
		}
	}
	return result
}

func appendScope(scopes []string, value string) []string {
	value = filepath.ToSlash(strings.TrimSpace(value))
	if value == "" {
		return scopes
	}
	for _, existing := range scopes {
		if existing == value {
			return scopes
		}
	}
	return append(scopes, value)
}

func searchable(raw map[string]any) (string, string) {
	kind := stringValue(raw["type"])
	var values []string
	switch kind {
	case "claim":
		kind = stringValue(raw["claim_kind"])
		values = append(values, stringValue(raw["statement"]), stringValue(raw["reason"]))
	case "question":
		values = append(values, stringValue(raw["question"]))
		if candidates, ok := raw["candidate_explanations"].([]any); ok {
			for _, candidate := range candidates {
				values = append(values, fmt.Sprint(candidate))
			}
		}
	case "evidence":
		values = append(values, stringValue(raw["summary"]))
	case "answer":
		values = append(values, stringValue(raw["answer"]))
	case "change":
		values = append(values, stringValue(raw["title"]), stringValue(raw["intent"]), stringValue(raw["summary"]))
	case "relation":
		values = append(values, stringValue(raw["relation"]), stringValue(raw["reason"]))
	}
	return strings.Join(values, " "), kind
}

func stringValue(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

var _ = model.SchemaVersion
