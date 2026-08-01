package index

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

func TestSearchWorksWithReadOnlyIndex(t *testing.T) {
	root := t.TempDir()
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	claim := model.Claim{
		Type: "claim", Schema: model.SchemaVersion, ClaimKind: "constraint",
		Statement: "SQLite is a rebuildable index", CreatedAt: model.Now(),
		Confidence: model.Confidence{Level: "human_confirmed", Score: 1},
	}
	id, err := s.Put(claim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit([]string{id}, nil, "test", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Rebuild(s); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Dir(s.DBPath())
	if err := os.Chmod(s.DBPath(), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbDir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dbDir, 0o755)
	results, err := Search(s, "rebuildable", 10)
	if err != nil {
		t.Fatalf("read-only search failed: %v", err)
	}
	if len(results) != 1 || results[0].ID != id {
		t.Fatalf("unexpected results: %#v", results)
	}
}
