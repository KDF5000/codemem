package command

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestPreflightBlocksOnConfirmedConstraint(t *testing.T) {
	root := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app := &App{Out: out, Err: out}
	if err := app.Run([]string{"init", "--no-discover"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"add", "--kind", "constraint", "--confidence", "human_confirmed", "--statement", "SQLite is not the source of truth", "--file", "internal/store/store.go"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"change", "start", "--title", "evaluate storage", "--intent", "consider SQLite as the only store", "--file", "internal/store/store.go"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"preflight", "internal/store/store.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "ask_human"`) || !strings.Contains(out.String(), `"confirmed_constraints"`) {
		t.Fatalf("confirmed constraint did not block preflight: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"change", "status"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"preflight"`) || !strings.Contains(out.String(), `"verdict": "ask_human"`) {
		t.Fatalf("change status did not surface preflight verdict: %s", out.String())
	}
}
