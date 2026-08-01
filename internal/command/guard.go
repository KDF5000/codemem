package command

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

const (
	receiptDirectory = "runtime"
	receiptName      = "preflight-receipt.json"
	hookStart        = "# codemem managed pre-commit: start"
	hookEnd          = "# codemem managed pre-commit: end"
	sessionHookName  = "session-start.sh"
)

type preflightReceipt struct {
	Schema       int      `json:"schema"`
	Repository   string   `json:"repository"`
	BaseCommit   string   `json:"base_commit,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	Files        []string `json:"files"`
	Verdict      string   `json:"verdict"`
	ActiveChange string   `json:"active_change,omitempty"`
	CreatedAt    string   `json:"created_at"`
	ExpiresAt    string   `json:"expires_at"`
}

func (s *preflightReceipt) path(root string) string {
	return filepath.Join(root, store.Directory, receiptDirectory, receiptName)
}

func writePreflightReceipt(root string, state model.CodeState, files []string, verdict, activeChange string) error {
	if files == nil {
		files = []string{}
	}
	sort.Strings(files)
	now := time.Now().UTC().Truncate(time.Second)
	receipt := preflightReceipt{
		Schema:       1,
		Repository:   root,
		BaseCommit:   state.BaseCommit,
		Branch:       state.Branch,
		Files:        append([]string(nil), files...),
		Verdict:      verdict,
		ActiveChange: activeChange,
		CreatedAt:    now.Format(time.RFC3339),
		ExpiresAt:    now.Add(30 * time.Minute).Format(time.RFC3339),
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(receipt.path(root))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".preflight-receipt-*")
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
	return os.Rename(name, receipt.path(root))
}

func readPreflightReceipt(root string) (preflightReceipt, error) {
	var receipt preflightReceipt
	data, err := os.ReadFile(receipt.path(root))
	if err != nil {
		return receipt, err
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return receipt, fmt.Errorf("invalid preflight receipt: %w", err)
	}
	return receipt, nil
}

func stagedFiles(root string) []string {
	output := gitOutput(root, "diff", "--cached", "--name-only", "--", ".", ":(exclude).codemem")
	var files []string
	seen := map[string]bool{}
	for _, file := range strings.Split(output, "\n") {
		file = filepath.ToSlash(strings.TrimSpace(file))
		if file == "" || strings.HasPrefix(file, ".codemem/") || seen[file] {
			continue
		}
		seen[file] = true
		files = append(files, file)
	}
	sort.Strings(files)
	return files
}

func receiptAllows(receipt preflightReceipt, root string, state model.CodeState, files []string) (string, error) {
	if receipt.Verdict != "proceed" {
		return "preflight verdict is " + receipt.Verdict, nil
	}
	if receipt.Repository == "" {
		return "receipt has no repository", nil
	}
	if receipt.Repository != root {
		return "receipt belongs to a different repository", nil
	}
	if receipt.BaseCommit != state.BaseCommit {
		return "receipt was created for a different HEAD", nil
	}
	if receipt.Branch != state.Branch {
		return "receipt was created on a different branch", nil
	}
	expires, err := time.Parse(time.RFC3339, receipt.ExpiresAt)
	if err != nil || !time.Now().UTC().Before(expires) {
		return "preflight receipt is missing or expired", nil
	}
	allowed := map[string]bool{}
	for _, file := range receipt.Files {
		allowed[filepath.ToSlash(file)] = true
	}
	for _, file := range files {
		if !allowed[filepath.ToSlash(file)] {
			return "staged file is outside the preflight scope: " + file, nil
		}
	}
	return "", nil
}

func (a *App) checkCommit(args []string) error {
	set := flags("check-commit", a.Err)
	asJSON := set.Bool("json", false, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	files := stagedFiles(s.Root)
	result := map[string]any{"verdict": "proceed", "files": files}
	if len(files) == 0 {
		result["reason"] = "no staged source changes"
		return writeGuardResult(a.Out, result, *asJSON)
	}

	// Validate the receipt created before editing. Do this before re-running
	// preflight so a newly staged file cannot silently expand its own scope.
	receipt, receiptErr := readPreflightReceipt(s.Root)
	if errors.Is(receiptErr, os.ErrNotExist) {
		result["verdict"] = "blocked"
		result["reason"] = "no preflight receipt; run codemem preflight before editing"
		if err := writeGuardResult(a.Out, result, *asJSON); err != nil {
			return err
		}
		return errors.New(result["reason"].(string))
	}
	if receiptErr != nil {
		return receiptErr
	}
	if reason, _ := receiptAllows(receipt, s.Root, s.CodeState(), files); reason != "" {
		result["verdict"] = "blocked"
		result["reason"] = reason
		if err := writeGuardResult(a.Out, result, *asJSON); err != nil {
			return err
		}
		return errors.New(reason)
	}

	// Re-run preflight against exactly the staged file set to catch questions
	// resolved or added since the receipt was created.
	var preflightOut bytes.Buffer
	probe := &App{Out: &preflightOut, Err: a.Err}
	probeArgs := append(append([]string{}, files...), "--json")
	if err := probe.preflight(probeArgs); err != nil {
		return err
	}
	var report preflightReport
	if err := json.Unmarshal(preflightOut.Bytes(), &report); err != nil {
		return fmt.Errorf("invalid preflight output: %w", err)
	}
	if report.Verdict != "proceed" {
		result["verdict"] = "blocked"
		result["reason"] = "preflight verdict is " + report.Verdict
		result["preflight"] = report
		if err := writeGuardResult(a.Out, result, *asJSON); err != nil {
			return err
		}
		return errors.New(result["reason"].(string))
	}
	result["receipt"] = receipt.path(s.Root)
	return writeGuardResult(a.Out, result, *asJSON)
}

func writeGuardResult(out ioWriter, value map[string]any, asJSON bool) error {
	if asJSON {
		return writeJSON(out, value)
	}
	fmt.Fprintf(out, "Verdict: %s\n", value["verdict"])
	if reason, ok := value["reason"].(string); ok && reason != "" {
		fmt.Fprintf(out, "Reason: %s\n", reason)
	}
	return nil
}

type ioWriter interface {
	Write([]byte) (int, error)
}

func (a *App) receiptStatus(args []string) error {
	set := flags("receipt status", a.Err)
	asJSON := set.Bool("json", false, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	receipt, err := readPreflightReceipt(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return writeGuardResult(a.Out, map[string]any{"verdict": "missing"}, *asJSON)
	}
	if err != nil {
		return err
	}
	reason, _ := receiptAllows(receipt, s.Root, s.CodeState(), receipt.Files)
	result := map[string]any{"verdict": "valid", "receipt": receipt}
	if reason != "" {
		result["verdict"] = "invalid"
		result["reason"] = reason
	}
	return writeGuardResult(a.Out, result, *asJSON)
}

func (a *App) bootstrap(args []string) error {
	set := flags("bootstrap", a.Err)
	asJSON := set.Bool("json", false, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	changeID, err := s.CurrentChange()
	if err != nil {
		return err
	}
	receipt, receiptErr := readPreflightReceipt(s.Root)
	receiptState := "missing"
	if receiptErr == nil {
		receiptState = "invalid"
		if reason, _ := receiptAllows(receipt, s.Root, s.CodeState(), receipt.Files); reason == "" {
			receiptState = "valid"
		}
	} else if !errors.Is(receiptErr, os.ErrNotExist) {
		return receiptErr
	}
	result := map[string]any{
		"codemem": map[string]any{
			"repository":    s.Root,
			"active_change": changeID,
			"receipt":       receiptState,
			"instructions": []string{
				"Before modifying code, run codemem preflight <files> --json.",
				"Read related knowledge with codemem context <file-or-symbol> --json.",
				"If preflight says ask_human, inspect evidence and ask instead of guessing.",
				"Before commit, run codemem review-diff and codemem check-commit --json.",
			},
		},
	}
	if *asJSON {
		return writeJSON(a.Out, result)
	}
	fmt.Fprintf(a.Out, "codemem: repository %s\n", s.Root)
	fmt.Fprintf(a.Out, "codemem: active change %s\n", valueOrNone(changeID))
	fmt.Fprintf(a.Out, "codemem: preflight receipt %s\n", receiptState)
	fmt.Fprintln(a.Out, "codemem: before code changes run preflight; before commit run check-commit")
	return nil
}

func valueOrNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func (a *App) hooksInstall(args []string) error {
	set := flags("hooks install", a.Err)
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	gitDir := gitOutput(s.Root, "rev-parse", "--git-dir")
	if gitDir == "" {
		return errors.New("not a Git repository")
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(s.Root, gitDir)
	}
	hookPath := filepath.Join(gitDir, "hooks", "pre-commit")
	old, err := os.ReadFile(hookPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(old)
	block := hookStart + "\n" + "codemem check-commit\n" + hookEnd
	start, end := strings.Index(content, hookStart), strings.Index(content, hookEnd)
	if start >= 0 && end >= start {
		end += len(hookEnd)
		content = content[:start] + block + content[end:]
	} else {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content == "" {
			content = "#!/bin/sh\n\n"
		}
		content += block + "\n"
	}
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(hookPath, []byte(content), 0o755); err != nil {
		return err
	}
	sessionPath := filepath.Join(s.Dir(), "hooks", sessionHookName)
	sessionScript := "#!/bin/sh\n# Generated by codemem hooks install. Register this script with your agent's SessionStart hook.\nexec codemem bootstrap --json\n"
	if err := os.MkdirAll(filepath.Dir(sessionPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(sessionPath, []byte(sessionScript), 0o755); err != nil {
		return err
	}
	agents, err := installDetectedAgentHooks(s.Root)
	if err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"status": "installed", "hook": hookPath, "session_start_script": sessionPath, "detected_agents": agents})
}
