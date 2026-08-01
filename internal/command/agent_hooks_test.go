package command

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallJSONSessionHookPreservesExistingConfigAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"env":{"KEEP":"1"},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo existing"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installJSONSessionHook(path); err != nil {
		t.Fatal(err)
	}
	if err := installJSONSessionHook(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	if root["env"].(map[string]any)["KEEP"] != "1" {
		t.Fatal("existing config was not preserved")
	}
	hooks := root["hooks"].(map[string]any)
	groups := hooks["SessionStart"].([]any)
	count := 0
	for _, raw := range groups {
		group := raw.(map[string]any)
		for _, handler := range group["hooks"].([]any) {
			if handler.(map[string]any)["command"] == managedSessionCommand {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one codemem handler, got %d", count)
	}
}
