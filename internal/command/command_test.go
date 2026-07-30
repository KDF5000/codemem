package command_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KDF5000/codemem/internal/command"
)

func TestQuestionAnswerContextFlow(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"question", "--text", "Why preserve legacy result?", "--file", "order.go", "--candidate", "old clients retry"}); err != nil {
		t.Fatal(err)
	}
	questionID := jsonField(t, out.String(), "question")
	out.Reset()
	if err := app.Run([]string{"answer", questionID[:12], "--text", "v3 clients retry forever on NOT_FOUND", "--by", "alice"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"questions"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("resolved question remains open: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"context", "legacy"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "v3 clients retry forever") {
		t.Fatalf("context did not find answer: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"verify"}); err != nil {
		t.Fatal(err)
	}
}

func TestExploreFindsSpecialCaseMarkers(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(root)
	if err := os.WriteFile(filepath.Join(root, "service.go"), []byte("package x\n// HACK: legacy compatibility\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"explore", "--limit", "5"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "service.go") {
		t.Fatalf("expected finding: %s", out.String())
	}
}

func TestAgentIntegrationFlow(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("order.go", []byte("package order\nfunc Query() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"agent", "install"}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"agent", "install"}); err != nil {
		t.Fatal(err)
	}
	agents, err := os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(agents), "<!-- codemem-agent:start -->") != 1 {
		t.Fatalf("agent install is not idempotent: %s", agents)
	}
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "ask_human"`) {
		t.Fatalf("preflight without intent should stop: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"change", "start", "--title", "Fix query", "--intent", "Prevent retries", "--file", "order.go"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"evidence", "add", "--kind", "code", "--summary", "Query currently returns no error", "--file", "order.go", "--line", "2"}); err != nil {
		t.Fatal(err)
	}
	evidenceID := jsonField(t, out.String(), "evidence")
	out.Reset()
	if err := app.Run([]string{"question", "--text", "Must Query preserve the empty response?", "--risk", "high", "--file", "order.go", "--evidence", evidenceID}); err != nil {
		t.Fatal(err)
	}
	questionID := jsonField(t, out.String(), "question")
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "ask_human"`) || !strings.Contains(out.String(), "Must Query preserve") {
		t.Fatalf("preflight did not stop for open question: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"answer", questionID, "--text", "Preserve it for v3 clients", "--by", "alice"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"preflight", "order.go", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"verdict": "proceed"`) || !strings.Contains(out.String(), "Query currently returns no error") {
		t.Fatalf("preflight did not recall resolved knowledge: %s", out.String())
	}
	out.Reset()
	if err := app.Run([]string{"change", "finish", "--summary", "Preserved old response and added retry test"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := app.Run([]string{"change", "status"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"active": false`) {
		t.Fatalf("change remains active: %s", out.String())
	}
}

func TestEvidenceRejectsInvalidLineRange(t *testing.T) {
	root := t.TempDir()
	old, _ := os.Getwd()
	defer os.Chdir(old)
	_ = os.Chdir(root)
	out := &bytes.Buffer{}
	app := &command.App{Out: out, Err: out}
	if err := app.Run([]string{"init", "."}); err != nil {
		t.Fatal(err)
	}
	if err := app.Run([]string{"evidence", "add", "--summary", "fact", "--line", "20:10"}); err == nil {
		t.Fatal("expected invalid line range error")
	}
}

func jsonField(t *testing.T, input, field string) string {
	t.Helper()
	marker := `"` + field + `": "`
	start := strings.Index(input, marker)
	if start < 0 {
		t.Fatalf("field %s missing in %s", field, input)
	}
	start += len(marker)
	end := strings.Index(input[start:], `"`)
	if end < 0 {
		t.Fatal("unterminated json field")
	}
	return input[start : start+end]
}
