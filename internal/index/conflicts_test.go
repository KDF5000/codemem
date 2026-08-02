package index

import (
	"testing"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

func TestConflictsDetectOpposingConfirmedClaims(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	claims := []model.Claim{
		{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "constraint", Scope: model.Scope{Files: []string{"internal/store/store.go"}}, Statement: "SQLite is only a rebuildable index", Confidence: model.Confidence{Level: "human_confirmed", Score: 1}, CreatedAt: model.Now()},
		{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "constraint", Scope: model.Scope{Files: []string{"internal/store/store.go"}}, Statement: "SQLite must not be the only knowledge source", Confidence: model.Confidence{Level: "human_confirmed", Score: 1}, CreatedAt: model.Now()},
	}
	for _, claim := range claims {
		id, err := s.Put(claim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Commit([]string{id}, nil, "test claim", "test"); err != nil {
			t.Fatal(err)
		}
	}
	conflicts, err := Conflicts(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 || conflicts[0].Scope != "internal/store/store.go" {
		t.Fatalf("unexpected conflicts: %#v", conflicts)
	}
}

func TestSearchIncludesEvidenceAndInferenceWarning(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	evidenceID, err := s.Put(model.Evidence{Type: "evidence", Schema: model.SchemaVersion, Kind: "code", Summary: "content addressing evidence", Source: model.EvidenceSource{Path: "internal/store/store.go"}, Captured: model.Now()})
	if err != nil {
		t.Fatal(err)
	}
	claimID, err := s.Put(model.Claim{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "decision", Scope: model.Scope{Files: []string{"internal/store/store.go"}}, Statement: "content addressing is inferred", Confidence: model.Confidence{Level: "inferred", Score: 0.5}, Evidence: []string{evidenceID}, CreatedAt: model.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit([]string{evidenceID, claimID}, nil, "test search", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := Rebuild(s); err != nil {
		t.Fatal(err)
	}
	results, err := SearchWithOptions(s, "content addressing", 10, SearchOptions{Confidence: "inferred", Scope: "internal/store/store.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.ID == claimID {
			if result.Confidence != "inferred" || result.Warning == "" || len(result.Evidence) != 1 || result.Evidence[0] != evidenceID {
				t.Fatalf("missing provenance metadata: %#v", result)
			}
			return
		}
	}
	t.Fatalf("claim not found: %#v", results)
}
