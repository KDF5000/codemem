package bundle

import (
	"path/filepath"
	"testing"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

func TestExportAuditAndImportBundle(t *testing.T) {
	source, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, err := source.Put(model.Claim{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "decision", Statement: "portable knowledge", Confidence: model.Confidence{Level: "human_confirmed", Score: 1}, CreatedAt: model.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Commit([]string{id}, nil, "portable", "test"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "memory.zip")
	manifest, err := Export(source, path, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Digest == "" || len(manifest.Objects) < 2 {
		t.Fatalf("unexpected manifest: %#v", manifest)
	}
	if _, err := Audit(path); err != nil {
		t.Fatal(err)
	}
	target, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Import(target, path, false); err != nil {
		t.Fatal(err)
	}
	if err := target.SetHead(manifest.Head); err != nil {
		t.Fatal(err)
	}
	if err := target.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestExportRejectsSensitiveContent(t *testing.T) {
	s, _, err := store.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Put(model.Claim{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "observation", Statement: "api_key: secret-value", Confidence: model.Confidence{Level: "observed"}, CreatedAt: model.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit([]string{id}, nil, "sensitive", "test"); err != nil {
		t.Fatal(err)
	}
	_, err = Export(s, filepath.Join(t.TempDir(), "blocked.zip"), "", false)
	if err == nil {
		t.Fatal("expected sensitive export to be rejected")
	}
}
