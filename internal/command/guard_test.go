package command

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreflightReceiptAndCommitHook(t *testing.T) {
	root := t.TempDir()
	gitRun(t, root, "init", "-q")
	gitRun(t, root, "config", "user.email", "test@example.com")
	gitRun(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "one.go"), []byte("package one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "one.go")
	gitRun(t, root, "commit", "-qm", "initial")

	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	app := &App{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}
	if err := app.Run([]string{"init", "--no-discover"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"change", "start", "--title", "test", "--intent", "test one.go", "--file", "one.go"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"preflight", "one.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".codemem", "runtime", "preflight-receipt.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "one.go"), []byte("package one\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "one.go")
	out := &bytes.Buffer{}
	app.Out, app.Err = out, out
	if err := app.Run([]string{"check-commit", "--json"}); err != nil {
		t.Fatal(err)
	}
	var allowed map[string]any
	if err := json.Unmarshal(out.Bytes(), &allowed); err != nil {
		t.Fatal(err)
	}
	if allowed["verdict"] != "proceed" {
		t.Fatalf("expected proceed, got %s", out.String())
	}
	if err := app.Run([]string{"hooks", "install"}); err != nil {
		t.Fatal(err)
	}
	hook, err := os.ReadFile(filepath.Join(root, ".git", "hooks", "pre-commit"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hook), hookStart) || !strings.Contains(string(hook), "codemem check-commit") {
		t.Fatalf("managed hook missing: %s", hook)
	}
	sessionScript, err := os.ReadFile(filepath.Join(root, ".codemem", "hooks", sessionHookName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sessionScript), "codemem bootstrap --json") {
		t.Fatalf("session-start script missing bootstrap: %s", sessionScript)
	}
	out.Reset()
	if err := app.Run([]string{"bootstrap", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"active_change"`) || !strings.Contains(out.String(), `"instructions"`) {
		t.Fatalf("bootstrap output missing workflow context: %s", out.String())
	}
}

func TestCheckCommitBlocksWithoutReceipt(t *testing.T) {
	root := t.TempDir()
	gitRun(t, root, "init", "-q")
	gitRun(t, root, "config", "user.email", "test@example.com")
	gitRun(t, root, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(root, "one.go"), []byte("package one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "one.go")
	gitRun(t, root, "commit", "-qm", "initial")
	if err := os.WriteFile(filepath.Join(root, "one.go"), []byte("package one\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "one.go")
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	app := &App{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}
	if err := app.Run([]string{"init", "--no-discover"}); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app.Out, app.Err = out, out
	if err := app.Run([]string{"check-commit", "--json"}); err == nil {
		t.Fatal("expected check-commit to block without a receipt")
	}
	if !strings.Contains(out.String(), `"verdict": "blocked"`) {
		t.Fatalf("expected blocked, got %s", out.String())
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}
