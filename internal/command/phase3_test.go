package command

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestKnowledgeBranchAndMerge(t *testing.T) {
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
	if err := app.Run([]string{"knowledge", "branch", "create", "review"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"add", "--kind", "decision", "--statement", "main branch decision"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"knowledge", "merge", "review"}); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["merged"] != true {
		t.Fatalf("unexpected merge result: %s", out.String())
	}
}
