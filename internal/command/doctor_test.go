package command

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestDoctorVerifiesObjectsAndRebuildsIndex(t *testing.T) {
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
	out.Reset()
	if err := app.Run([]string{"doctor", "--json"}); err != nil {
		t.Fatal(err)
	}
	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Schema != 1 {
		t.Fatalf("unexpected doctor schema: %d", report.Schema)
	}
	if !report.OK || !report.Checks["objects"].OK || !report.Checks["index_rebuild"].OK {
		t.Fatalf("unexpected doctor report: %s", out.String())
	}
	for _, name := range []string{"binary", "hooks", "receipt", "permissions"} {
		if !report.Checks[name].OK {
			t.Fatalf("doctor check %s failed: %#v", name, report.Checks[name])
		}
	}
	if !strings.Contains(report.Checks["index_rebuild"].Detail, "rebuilt") {
		t.Fatalf("missing rebuild detail: %#v", report.Checks["index_rebuild"])
	}
}
