package store_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

func TestContentAddressingAndCommitHistory(t *testing.T) {
	root := t.TempDir()
	s, initial, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	claim := model.Claim{Type: "claim", Schema: 1, ClaimKind: "decision", Statement: "keep compatibility behavior", Confidence: model.Confidence{Level: "human_confirmed", Score: 1}, CreatedAt: "2026-01-01T00:00:00Z"}
	first, err := s.Put(claim)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Put(claim)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("same value produced different IDs: %s != %s", first, second)
	}
	head, err := s.Commit([]string{first}, nil, "record decision", "tester")
	if err != nil {
		t.Fatal(err)
	}
	commits, err := s.WalkCommits("")
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].ID != head || commits[1].ID != initial {
		t.Fatalf("unexpected history: %#v", commits)
	}
	if err := s.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrityReportsOrphanObjects(t *testing.T) {
	root := t.TempDir()
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := s.Put(model.Claim{Type: "claim", Schema: 1, ClaimKind: "observation", Statement: "uncommitted test object", Confidence: model.Confidence{Level: "observed"}, CreatedAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := s.Integrity()
	if err != nil {
		t.Fatal(err)
	}
	if report.Orphans != 1 || len(report.OrphanIDs) != 1 || report.OrphanIDs[0] != orphan {
		t.Fatalf("unexpected integrity report: %#v", report)
	}
}

func TestIndexStoredOutsideRepositoryWhenGitExists(t *testing.T) {
	root := t.TempDir()
	mustRun(t, root, "git", "init", "-q")
	mustRun(t, root, "git", "config", "user.email", "test@example.com")
	mustRun(t, root, "git", "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, root, "git", "add", "README.md")
	mustRun(t, root, "git", "commit", "-qm", "init")
	s, _, err := store.Init(root)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(filepath.Dir(s.DBPath())) != filepath.Join(root, ".git") {
		t.Fatalf("index should be under .git, got %s", s.DBPath())
	}
}

func mustRun(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s failed: %v: %s", name, err, output)
	}
}
