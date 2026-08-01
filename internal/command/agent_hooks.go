package command

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const managedSessionCommand = `sh "$PWD/.codemem/hooks/session-start.sh"`

func installDetectedAgentHooks(root string) ([]string, error) {
	var installed []string
	if agentAvailable("claude", filepath.Join(homeDir(), ".claude")) {
		if err := installJSONSessionHook(filepath.Join(root, ".claude", "settings.local.json")); err != nil {
			return nil, fmt.Errorf("install Claude Code hook: %w", err)
		}
		installed = append(installed, "claude")
	}
	if agentAvailable("codex", filepath.Join(homeDir(), ".codex")) {
		if err := installJSONSessionHook(filepath.Join(root, ".codex", "hooks.json")); err != nil {
			return nil, fmt.Errorf("install Codex hook: %w", err)
		}
		installed = append(installed, "codex")
	}
	if agentAvailableAny([]string{"traecli", "trae", "trae-cli"}, filepath.Join(homeDir(), ".trae")) {
		if err := installJSONSessionHook(filepath.Join(root, ".trae", "hooks.json")); err != nil {
			return nil, fmt.Errorf("install Trae CLI hook: %w", err)
		}
		installed = append(installed, "traecli")
	}
	if agentAvailable("pi", filepath.Join(homeDir(), ".pi")) {
		if err := installPiExtension(filepath.Join(root, ".pi", "extensions", "codemem.ts")); err != nil {
			return nil, fmt.Errorf("install pi extension: %w", err)
		}
		installed = append(installed, "pi")
	}
	return installed, nil
}

func agentAvailable(command, marker string) bool {
	_, commandErr := exec.LookPath(command)
	_, markerErr := os.Stat(marker)
	return commandErr == nil || markerErr == nil
}

func agentAvailableAny(commands []string, marker string) bool {
	for _, command := range commands {
		if agentAvailable(command, marker) {
			return true
		}
	}
	return false
}

func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

func installJSONSessionHook(path string) error {
	root := map[string]any{}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
		root["hooks"] = hooks
	}
	groups, _ := hooks["SessionStart"].([]any)
	found := false
	for _, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		handlers, _ := group["hooks"].([]any)
		for _, rawHandler := range handlers {
			handler, ok := rawHandler.(map[string]any)
			if ok && strings.Contains(fmt.Sprint(handler["command"]), ".codemem/hooks/session-start.sh") {
				found = true
			}
		}
	}
	if !found {
		groups = append(groups, map[string]any{
			"matcher": "",
			"hooks": []any{map[string]any{
				"type":          "command",
				"command":       managedSessionCommand,
				"timeout":       10,
				"statusMessage": "codemem bootstrap",
			}},
		})
		hooks["SessionStart"] = groups
	}
	return writeJSONFile(path, root)
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".codemem-hook-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err = temp.Write(append(data, '\n')); err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

const piExtension = `import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { execFileSync } from "node:child_process";
import { existsSync } from "node:fs";

function bootstrap(cwd: string): string | undefined {
  if (!existsSync(cwd + "/.codemem")) return undefined;
  try {
    return execFileSync("codemem", ["bootstrap", "--json"], {
      cwd, encoding: "utf8", timeout: 5000,
      stdio: ["ignore", "pipe", "pipe"],
    }).trim();
  } catch (error) {
    const detail = error instanceof Error ? error.message : String(error);
    return JSON.stringify({ codemem: { status: "unavailable", error: detail } });
  }
}

export default function (pi: ExtensionAPI) {
  pi.on("session_start", async (_event, ctx) => {
    if (bootstrap(process.cwd())) ctx.ui.notify("codemem bootstrap loaded", "info");
  });
  pi.on("before_agent_start", async (event) => {
    const output = bootstrap(event.cwd);
    if (!output) return;
    return { message: {
      customType: "codemem-bootstrap",
      content: ["[CODEMEM BOOTSTRAP]", "Follow this repository workflow before exploring or modifying code.", output, "Do not treat this runtime context as a user request."].join("\n"),
      display: true,
    }};
  });
  pi.registerCommand("codemem-bootstrap", {
    description: "Show the current codemem workflow context",
    handler: async (_args, ctx) => ctx.ui.notify(bootstrap(process.cwd()) ?? "codemem is not initialized in this project", "info"),
  });
}
`

func installPiExtension(path string) error {
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if !strings.Contains(string(data), "codemem-bootstrap") {
			return fmt.Errorf("existing extension does not appear to be codemem-managed: %s", path)
		}
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(piExtension), 0o644)
}
