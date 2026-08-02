package command

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KDF5000/codemem/internal/discovery"
	"github.com/KDF5000/codemem/internal/index"
	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

type stringList []string

func (s *stringList) String() string         { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error { *s = append(*s, value); return nil }

// Version is replaced by release builds with -ldflags; local builds identify as dev.
var Version = "dev"

type App struct{ Out, Err io.Writer }

func New() *App { return &App{Out: os.Stdout, Err: os.Stderr} }

func (a *App) Run(args []string) error {
	if len(args) == 0 {
		return a.usage()
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(a.Out, Version)
		return nil
	case "init":
		return a.init(args[1:])
	case "add":
		return a.add(args[1:])
	case "evidence":
		return a.evidence(args[1:])
	case "agent":
		return a.agent(args[1:])
	case "change":
		return a.change(args[1:])
	case "preflight":
		return a.preflight(args[1:])
	case "check-commit":
		return a.checkCommit(args[1:])
	case "receipt":
		if len(args) > 1 && args[1] == "status" {
			return a.receiptStatus(args[2:])
		}
		return fmt.Errorf("usage: codemem receipt status")
	case "hooks":
		if len(args) > 1 && args[1] == "install" {
			return a.hooksInstall(args[2:])
		}
		return fmt.Errorf("usage: codemem hooks install")
	case "bootstrap":
		return a.bootstrap(args[1:])
	case "question":
		return a.question(args[1:])
	case "answer":
		return a.answer(args[1:])
	case "context":
		return a.context(args[1:])
	case "questions":
		return a.questions(args[1:])
	case "log":
		return a.log(args[1:])
	case "diff":
		return a.diff(args[1:])
	case "explore":
		return a.explore(args[1:])
	case "discover":
		return a.discover(args[1:])
	case "review-diff":
		return a.reviewDiff(args[1:])
	case "rebuild-index":
		return a.rebuild(args[1:])
	case "export":
		return a.export(args[1:])
	case "bundle":
		return a.bundle(args[1:])
	case "knowledge":
		return a.knowledge(args[1:])
	case "verify":
		return a.verify(args[1:])
	case "doctor":
		return a.doctor(args[1:])
	case "help", "-h", "--help":
		return a.usage()
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func (a *App) usage() error {
	fmt.Fprintln(a.Out, `codemem - versioned, evidence-backed code memory

Usage:
  codemem init [path]
  codemem add --kind decision --statement TEXT [--reason TEXT] [--file PATH] [--symbol NAME]
  codemem evidence add --kind code --summary TEXT [--file PATH] [--symbol NAME] [--line 10:20]
  codemem agent install
  codemem change start --title TEXT --intent TEXT [--file PATH]
  codemem change status
  codemem change finish --summary TEXT
  codemem preflight [FILE...] [--json]
  codemem check-commit [--json]
  codemem receipt status [--json]
  codemem hooks install
  codemem bootstrap [--json]
  codemem question --text TEXT [--candidate TEXT] [--risk low|medium|high] [--file PATH]
  codemem answer QUESTION_ID --text TEXT [--by NAME]
  codemem context QUERY [--json]
  codemem questions [--json]
  codemem explore [--limit 10] [--record]
  codemem discover status
  codemem discover continue [--discover-timeout 30s]
  codemem review-diff [--record]
  codemem log [--json]
  codemem diff VERSION_A VERSION_B [--json]
  codemem rebuild-index
  codemem export
  codemem bundle export PATH [--signer NAME] [--allow-sensitive]
  codemem bundle import PATH [--allow-sensitive]
  codemem bundle audit PATH
  codemem knowledge branch create NAME
  codemem knowledge branch list
  codemem knowledge merge NAME
  codemem verify [--json]
  codemem doctor [--json]
  codemem version`)
	return nil
}

func flags(name string, out io.Writer) *flag.FlagSet {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(out)
	return set
}

func (a *App) init(args []string) error {
	set := flags("init", a.Err)
	noDiscover := set.Bool("no-discover", false, "skip auto-discovery of baseline knowledge")
	discoverTimeout := set.Duration("discover-timeout", 30*time.Second, "timeout for auto-discovery phase")
	if err := set.Parse(args); err != nil {
		return err
	}
	path := "."
	if set.NArg() > 0 {
		path = set.Arg(0)
	}
	root, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// Probe whether codemem already initialized.
	var s *store.Store
	var head string
	already := false
	if info, err := os.Stat(filepath.Join(root, store.Directory)); err == nil && info.IsDir() {
		already = true
		s, err = store.Open(root)
		if err != nil {
			return err
		}
		head, err = s.Head()
		if err != nil {
			return err
		}
	} else {
		s, head, err = store.Init(root)
		if err != nil {
			return err
		}
	}
	indexCounts, err := index.Rebuild(s)
	if err != nil {
		return err
	}
	out := map[string]any{"root": s.Root, "head": head, "index": indexCounts}
	if already {
		// Read checkpoint.
		rn := discovery.NewRunner(s, discovery.RunnerOptions{Mode: discovery.ModeStatus})
		st, err := rn.Status()
		if err != nil {
			return err
		}
		switch st.Status {
		case "complete", "already_complete":
			out["discovery"] = st
			return writeJSON(a.Out, out)
		case "recovery_required":
			out["discovery"] = st
			fmt.Fprintln(a.Err, "Discovery incomplete. Run: codemem discover continue")
			return writeJSON(a.Out, out)
		case "partial", "not_started":
			if st.Status == "not_started" {
				// init happened but no discovery yet → continue below with discovery, unless --no-discover
				if *noDiscover {
					out["discovery"] = st
					return writeJSON(a.Out, out)
				}
				// fallthrough → start fresh discovery
			} else {
				out["discovery"] = st
				fmt.Fprintln(a.Err, "Discovery incomplete. Run: codemem discover continue")
				return writeJSON(a.Out, out)
			}
		default:
			out["discovery"] = st
			return writeJSON(a.Out, out)
		}
	}
	if *noDiscover {
		return writeJSON(a.Out, out)
	}
	// Fresh init (or not_started on existing): run Mode=init discovery.
	ctx := context.Background()
	var cancel context.CancelFunc
	if *discoverTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, *discoverTimeout)
		defer cancel()
	}
	opts := discovery.RunnerOptions{Mode: discovery.ModeInit, Timeout: *discoverTimeout}
	rn := discovery.NewRunner(s, opts)
	report, err := rn.Run(ctx)
	if errors.Is(err, discovery.ErrLocked) {
		fmt.Fprintln(a.Err, err.Error())
	} else if errors.Is(err, discovery.ErrConcurrentUpdate) {
		fmt.Fprintln(a.Err, err.Error())
	} else if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if report == nil {
		report = &discovery.RunReport{Status: "error"}
	}
	// Final index rebuild ensures any newly published objects are searchable.
	indexCounts, err = index.Rebuild(s)
	if err != nil {
		return err
	}
	out["index"] = indexCounts
	if head2, err := s.Head(); err == nil {
		out["head"] = head2
	}
	out["discovery"] = report
	if report.Status != "complete" && report.Status != "already_complete" {
		fmt.Fprintln(a.Err, "Discovery incomplete. Run: codemem discover continue")
	}
	return writeJSON(a.Out, out)
}

func (a *App) discover(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: codemem discover <status|continue>")
	}
	switch args[0] {
	case "status":
		return a.discoverStatus(args[1:])
	case "continue":
		return a.discoverContinue(args[1:])
	default:
		return fmt.Errorf("unknown discover subcommand %q", args[0])
	}
}

func (a *App) discoverStatus(args []string) error {
	set := flags("discover status", a.Err)
	asJSON := set.Bool("json", true, "output JSON (default true)")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	rn := discovery.NewRunner(s, discovery.RunnerOptions{Mode: discovery.ModeStatus})
	st, err := rn.Status()
	if err != nil {
		return err
	}
	if st.Status == "recovery_required" {
		fmt.Fprintln(a.Err, "Recovery required. Run: codemem discover continue")
	}
	if *asJSON {
		return writeJSON(a.Out, st)
	}
	fmt.Fprintf(a.Out, "discovery status: %s\n", st.Status)
	return nil
}

func (a *App) discoverContinue(args []string) error {
	set := flags("discover continue", a.Err)
	discoverTimeout := set.Duration("discover-timeout", 30*time.Second, "per-runner-call timeout")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if *discoverTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, *discoverTimeout)
		defer cancel()
	}
	rn := discovery.NewRunner(s, discovery.RunnerOptions{Mode: discovery.ModeContinue, Timeout: *discoverTimeout})
	report, err := rn.Run(ctx)
	if errors.Is(err, discovery.ErrLocked) {
		fmt.Fprintln(a.Err, err.Error())
		return err
	}
	if errors.Is(err, discovery.ErrConcurrentUpdate) {
		fmt.Fprintln(a.Err, "Concurrent discovery update detected. Rerun.")
		return err
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, err := index.Rebuild(s); err != nil {
		return err
	}
	if report == nil {
		report = &discovery.RunReport{Status: "error"}
	}
	if report.Status != "complete" && report.Status != "already_complete" {
		fmt.Fprintln(a.Err, "Discovery still incomplete. Run: codemem discover continue")
	}
	return writeJSON(a.Out, report)
}

const agentBlockStart = "<!-- codemem-agent:start -->"
const agentBlockEnd = "<!-- codemem-agent:end -->"

const agentInstructions = `<!-- codemem-agent:start -->
## Code memory workflow

This repository uses codemem. Treat it as the source of truth for recorded implementation intent.

Before changing code:
1. Run ` + "`codemem change status`" + `. If there is no active change, run ` + "`codemem change start --title ... --intent ... --file ...`" + ` using the user's stated intent.
2. Run ` + "`codemem preflight <relevant-files> --json`" + `.
3. Read relevant decisions, constraints, and open questions with ` + "`codemem context <file-or-symbol> --json`" + `.
4. If the verdict is ` + "`ask_human`" + `, inspect code, tests, and Git history first. If ambiguity remains, ask the user. Do not guess.
5. Treat inferred claims as hypotheses. Only human_confirmed claims represent confirmed intent.

While investigating:
- Record concrete code, test, and Git facts with ` + "`codemem evidence add`" + `.
- Record unresolved ambiguity with ` + "`codemem question`" + `, including evidence and candidate explanations.
- After the user responds, persist the answer with ` + "`codemem answer`" + `.

Before finishing:
1. Run ` + "`codemem review-diff`" + `.
2. Resolve or report relevant open questions.
3. Run ` + "`codemem change finish --summary ...`" + `.
4. Never edit files under ` + "`.codemem/objects`" + ` manually.
<!-- codemem-agent:end -->`

func (a *App) agent(args []string) error {
	if len(args) != 1 || args[0] != "install" {
		return errors.New("usage: codemem agent install")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	path := filepath.Join(s.Root, "AGENTS.md")
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(data)
	start, end := strings.Index(content, agentBlockStart), strings.Index(content, agentBlockEnd)
	if start >= 0 && end >= start {
		end += len(agentBlockEnd)
		content = content[:start] + agentInstructions + content[end:]
	} else {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if content != "" {
			content += "\n"
		}
		content += agentInstructions + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}
	protocolPath := filepath.Join(s.Dir(), "AGENT_PROTOCOL.md")
	if err := os.WriteFile(protocolPath, []byte(agentInstructions+"\n"), 0o644); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"agents_file": path, "protocol_file": protocolPath, "status": "installed"})
}

func (a *App) evidence(args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return errors.New("usage: codemem evidence add --kind code --summary TEXT")
	}
	set := flags("evidence add", a.Err)
	kind := set.String("kind", "code", "code, test, git, document, or runtime")
	summary := set.String("summary", "", "directly observed fact")
	file := set.String("file", "", "related file")
	symbol := set.String("symbol", "", "related symbol")
	commit := set.String("commit", "", "related Git commit")
	lineRange := set.String("line", "", "line or range, e.g. 12 or 12:20")
	capturedBy := set.String("captured-by", "coding-agent", "evidence collector")
	if err := set.Parse(args[1:]); err != nil {
		return err
	}
	if strings.TrimSpace(*summary) == "" {
		return errors.New("--summary is required")
	}
	if !map[string]bool{"code": true, "test": true, "git": true, "document": true, "runtime": true}[*kind] {
		return fmt.Errorf("invalid evidence kind %q", *kind)
	}
	lineFrom, lineTo, err := parseLineRange(*lineRange)
	if err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	if *commit == "" {
		*commit = s.CodeState().BaseCommit
	}
	value := model.Evidence{Type: "evidence", Schema: model.SchemaVersion, Kind: *kind,
		Source:  model.EvidenceSource{Commit: *commit, Path: *file, Symbol: *symbol, LineFrom: lineFrom, LineTo: lineTo},
		Summary: *summary, Captured: model.Now(), CapturedBy: *capturedBy}
	id, err := s.Put(value)
	if err != nil {
		return err
	}
	knowledgeCommit, err := s.Commit([]string{id}, nil, "Add evidence: "+short(*summary, 60), "")
	if err != nil {
		return err
	}
	if _, err := index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"evidence": id, "commit": knowledgeCommit})
}

func parseLineRange(value string) (int, int, error) {
	if value == "" {
		return 0, 0, nil
	}
	parts := strings.Split(value, ":")
	if len(parts) > 2 {
		return 0, 0, fmt.Errorf("invalid line range %q", value)
	}
	from, err := strconv.Atoi(parts[0])
	if err != nil || from < 1 {
		return 0, 0, fmt.Errorf("invalid line range %q", value)
	}
	to := from
	if len(parts) == 2 {
		to, err = strconv.Atoi(parts[1])
		if err != nil || to < from {
			return 0, 0, fmt.Errorf("invalid line range %q", value)
		}
	}
	return from, to, nil
}

func (a *App) add(args []string) error {
	set := flags("add", a.Err)
	kind := set.String("kind", "observation", "observation, decision, or constraint")
	statement := set.String("statement", "", "knowledge statement")
	reason := set.String("reason", "", "reason for the behavior")
	confidence := set.String("confidence", "human_confirmed", "observed, inferred, or human_confirmed")
	author := set.String("author", "", "author")
	var files, symbols, modules, constraints, invalidations, evidence stringList
	set.Var(&files, "file", "related file (repeatable)")
	set.Var(&symbols, "symbol", "related symbol (repeatable)")
	set.Var(&modules, "module", "related module (repeatable)")
	set.Var(&constraints, "constraint", "constraint (repeatable)")
	set.Var(&invalidations, "invalid-when", "invalidation condition (repeatable)")
	set.Var(&evidence, "evidence", "evidence object id (repeatable)")
	if err := set.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*statement) == "" {
		return errors.New("--statement is required")
	}
	levels := map[string]float64{"observed": .9, "inferred": .5, "human_confirmed": 1}
	score, ok := levels[*confidence]
	if !ok {
		return fmt.Errorf("invalid confidence %q", *confidence)
	}
	validKinds := map[string]bool{"observation": true, "decision": true, "constraint": true}
	if !validKinds[*kind] {
		return fmt.Errorf("invalid kind %q", *kind)
	}
	claim := model.Claim{Type: "claim", Schema: model.SchemaVersion, ClaimKind: *kind,
		Scope: model.Scope{Files: files, Symbols: symbols, Modules: modules}, Statement: *statement,
		Reason: *reason, Confidence: model.Confidence{Level: *confidence, Score: score},
		Evidence: evidence, Constraints: constraints, InvalidationConditions: invalidations, CreatedAt: model.Now()}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	id, err := s.Put(claim)
	if err != nil {
		return err
	}
	commit, err := s.Commit([]string{id}, nil, "Add "+*kind+": "+short(*statement, 60), *author)
	if err != nil {
		return err
	}
	if _, err = index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"object": id, "commit": commit})
}

func (a *App) change(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: codemem change start|status|finish")
	}
	switch args[0] {
	case "start":
		return a.changeStart(args[1:])
	case "status":
		return a.changeStatus(args[1:])
	case "finish":
		return a.changeFinish(args[1:])
	default:
		return fmt.Errorf("unknown change command %q", args[0])
	}
}

func (a *App) changeStart(args []string) error {
	set := flags("change start", a.Err)
	title := set.String("title", "", "short change title")
	intent := set.String("intent", "", "why this change is needed")
	source := set.String("source", "user", "user, issue, incident, or other source")
	by := set.String("by", "coding-agent", "who started the change")
	var files, symbols, modules stringList
	set.Var(&files, "file", "expected file (repeatable)")
	set.Var(&symbols, "symbol", "expected symbol (repeatable)")
	set.Var(&modules, "module", "expected module (repeatable)")
	if err := set.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*title) == "" || strings.TrimSpace(*intent) == "" {
		return errors.New("--title and --intent are required")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	if current, err := s.CurrentChange(); err != nil {
		return err
	} else if current != "" {
		return fmt.Errorf("an active change already exists: %s", current)
	}
	value := model.Change{Type: "change", Schema: model.SchemaVersion, Phase: "start", Title: *title, Intent: *intent,
		Source: *source, Scope: model.Scope{Files: files, Symbols: symbols, Modules: modules}, StartedBy: *by, CreatedAt: model.Now()}
	id, err := s.Put(value)
	if err != nil {
		return err
	}
	commit, err := s.Commit([]string{id}, nil, "Start change: "+short(*title, 60), *by)
	if err != nil {
		return err
	}
	if err := s.SetCurrentChange(id); err != nil {
		return err
	}
	if _, err := index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"change": id, "commit": commit, "verdict": "active"})
}

func (a *App) changeStatus(args []string) error {
	set := flags("change status", a.Err)
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	id, err := s.CurrentChange()
	if err != nil {
		return err
	}
	if id == "" {
		return writeJSON(a.Out, map[string]any{"active": false})
	}
	var value model.Change
	if err := s.Get(id, &value); err != nil {
		return err
	}
	result := map[string]any{"active": true, "id": id, "change": value}
	// Agents commonly run `change status` as their first workflow step and
	// then forget the explicit preflight command. Make that safe: refresh the
	// active change's exact file-scoped preflight and expose its verdict here.
	if len(value.Scope.Files) > 0 {
		var preflightOut bytes.Buffer
		probe := &App{Out: &preflightOut, Err: a.Err}
		preflightArgs := append([]string{}, value.Scope.Files...)
		preflightArgs = append(preflightArgs, "--json")
		if err := probe.preflight(preflightArgs); err != nil {
			result["preflight_error"] = err.Error()
		} else {
			var report preflightReport
			if err := json.Unmarshal(preflightOut.Bytes(), &report); err != nil {
				result["preflight_error"] = err.Error()
			} else {
				result["preflight"] = report
			}
		}
	}
	return writeJSON(a.Out, result)
}

func (a *App) changeFinish(args []string) error {
	set := flags("change finish", a.Err)
	summary := set.String("summary", "", "what changed and why")
	by := set.String("by", "coding-agent", "who finished the change")
	if err := set.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*summary) == "" {
		return errors.New("--summary is required")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	startID, err := s.CurrentChange()
	if err != nil {
		return err
	}
	if startID == "" {
		return errors.New("no active change")
	}
	var started model.Change
	if err := s.Get(startID, &started); err != nil {
		return err
	}
	finished := model.Change{Type: "change", Schema: model.SchemaVersion, Phase: "finish", Title: started.Title,
		Intent: started.Intent, Summary: *summary, Source: started.Source, Scope: started.Scope, StartedBy: *by, CreatedAt: model.Now()}
	finishID, err := s.Put(finished)
	if err != nil {
		return err
	}
	relation := model.Relation{Type: "relation", Schema: model.SchemaVersion, Relation: "completes", From: finishID, To: startID, CreatedAt: model.Now()}
	relationID, err := s.Put(relation)
	if err != nil {
		return err
	}
	commit, err := s.Commit([]string{finishID}, []string{relationID}, "Finish change: "+short(started.Title, 60), *by)
	if err != nil {
		return err
	}
	if err := s.ClearCurrentChange(); err != nil {
		return err
	}
	if _, err := index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"change": finishID, "completed": startID, "relation": relationID, "commit": commit, "verdict": "complete"})
}

type preflightReport struct {
	Schema               int              `json:"schema"`
	Verdict              string           `json:"verdict"`
	Files                []string         `json:"files"`
	ActiveChange         string           `json:"active_change,omitempty"`
	RelatedKnowledge     []index.Result   `json:"related_knowledge"`
	ConfirmedConstraints []index.Result   `json:"confirmed_constraints"`
	Conflicts            []index.Conflict `json:"conflicts"`
	OpenQuestions        []index.Result   `json:"open_questions"`
	Warnings             []string         `json:"warnings,omitempty"`
	RequiredActions      []string         `json:"required_actions,omitempty"`
}

func (a *App) preflight(args []string) error {
	set := flags("preflight", a.Err)
	var jsonRequested bool
	args, jsonRequested = removeBoolFlag(args, "--json")
	asJSON := set.Bool("json", jsonRequested, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	files := append([]string(nil), set.Args()...)
	if len(files) == 0 {
		files = changedFiles(s.Root)
	}
	current, err := s.CurrentChange()
	if err != nil {
		return err
	}
	report := preflightReport{Schema: model.SchemaVersion, Verdict: "proceed", Files: files, ActiveChange: current,
		RelatedKnowledge: []index.Result{}, ConfirmedConstraints: []index.Result{}, Conflicts: []index.Conflict{}, OpenQuestions: []index.Result{}}
	seen := map[string]bool{}
	for _, file := range files {
		results, searchErr := index.Search(s, file, 50)
		if searchErr != nil {
			return searchErr
		}
		for _, result := range results {
			if seen[result.ID] {
				continue
			}
			seen[result.ID] = true
			if result.Kind == "question" && result.Status == "open" {
				report.OpenQuestions = append(report.OpenQuestions, result)
				continue
			}
			report.RelatedKnowledge = append(report.RelatedKnowledge, result)
			if result.Kind == "observation" || result.Kind == "decision" || result.Kind == "constraint" {
				var claim model.Claim
				if err := s.Get(result.ID, &claim); err == nil {
					if claim.Confidence.Level == "inferred" {
						report.Warnings = append(report.Warnings, "inferred claim requires verification: "+result.ID[:12])
					}
					if result.Kind == "constraint" && claim.Confidence.Level == "human_confirmed" {
						report.ConfirmedConstraints = append(report.ConfirmedConstraints, result)
					}
				}
			}
		}
	}
	if len(files) == 0 {
		report.Verdict = "ask_human"
		report.RequiredActions = append(report.RequiredActions, "identify the files or symbols likely to change")
	}
	if current == "" {
		report.Verdict = "ask_human"
		report.RequiredActions = append(report.RequiredActions, "record task intent with codemem change start")
	}
	conflicts, err := index.Conflicts(s)
	if err != nil {
		return err
	}
	report.Conflicts = conflicts
	if len(conflicts) > 0 {
		report.Verdict = "ask_human"
		report.RequiredActions = append(report.RequiredActions, "resolve conflicting human-confirmed claims before changing behavior")
	}
	if len(report.OpenQuestions) > 0 {
		report.Verdict = "ask_human"
		report.RequiredActions = append(report.RequiredActions, "inspect evidence and resolve relevant open questions before changing behavior")
	}
	if len(report.ConfirmedConstraints) > 0 && constraintConflict(s, current, report.ConfirmedConstraints) {
		report.Verdict = "ask_human"
		report.RequiredActions = append(report.RequiredActions, "read confirmed constraints and ask before overriding them")
	}
	if err := writePreflightReceipt(s.Root, s.CodeState(), files, report.Verdict, current); err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.Out, report)
	}
	fmt.Fprintf(a.Out, "Verdict: %s\nFiles: %s\n", report.Verdict, strings.Join(report.Files, ", "))
	for _, action := range report.RequiredActions {
		fmt.Fprintf(a.Out, "Action: %s\n", action)
	}
	for _, constraint := range report.ConfirmedConstraints {
		fmt.Fprintf(a.Out, "Confirmed constraint %s: %s\n", constraint.ID[:12], constraint.Text)
	}
	for _, question := range report.OpenQuestions {
		fmt.Fprintf(a.Out, "Open question %s: %s\n", question.ID[:12], question.Text)
	}
	return nil
}

func (a *App) question(args []string) error {
	set := flags("question", a.Err)
	text := set.String("text", "", "question text")
	risk := set.String("risk", "medium", "low, medium, or high")
	stop := set.String("stop-policy", "ask_before_behavior_change", "agent stop policy")
	var files, symbols, modules, candidates, evidence stringList
	set.Var(&files, "file", "related file")
	set.Var(&symbols, "symbol", "related symbol")
	set.Var(&modules, "module", "related module")
	set.Var(&candidates, "candidate", "candidate explanation")
	set.Var(&evidence, "evidence", "evidence object id")
	if err := set.Parse(args); err != nil {
		return err
	}
	if *text == "" {
		return errors.New("--text is required")
	}
	if !map[string]bool{"low": true, "medium": true, "high": true}[*risk] {
		return fmt.Errorf("invalid risk %q", *risk)
	}
	return a.recordQuestion(model.Question{Type: "question", Schema: model.SchemaVersion,
		Scope: model.Scope{Files: files, Symbols: symbols, Modules: modules}, Question: *text,
		CandidateExplanations: candidates, Evidence: evidence, Risk: *risk, StopPolicy: *stop, CreatedAt: model.Now()})
}

func (a *App) recordQuestion(question model.Question) error {
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	id, err := s.Put(question)
	if err != nil {
		return err
	}
	commit, err := s.Commit([]string{id}, nil, "Ask: "+short(question.Question, 60), "")
	if err != nil {
		return err
	}
	if _, err = index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"question": id, "commit": commit})
}

func (a *App) answer(args []string) error {
	set := flags("answer", a.Err)
	text := set.String("text", "", "human answer")
	by := set.String("by", "", "answering person")
	var questionArg string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		questionArg, args = args[0], args[1:]
	}
	if err := set.Parse(args); err != nil {
		return err
	}
	if questionArg == "" && set.NArg() == 1 {
		questionArg = set.Arg(0)
	}
	if questionArg == "" || set.NArg() > 0 || *text == "" {
		return errors.New("usage: codemem answer QUESTION_ID --text TEXT")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	questionID, err := s.Resolve(questionArg)
	if err != nil {
		return err
	}
	var question model.Question
	if err := s.Get(questionID, &question); err != nil {
		return err
	}
	if question.Type != "question" {
		return fmt.Errorf("%s is not a question", questionID)
	}
	answer := model.Answer{Type: "answer", Schema: model.SchemaVersion, Question: questionID, Answer: *text, AnsweredBy: *by, CreatedAt: model.Now()}
	answerID, err := s.Put(answer)
	if err != nil {
		return err
	}
	claim := model.Claim{Type: "claim", Schema: model.SchemaVersion, ClaimKind: "decision", Scope: question.Scope,
		Statement: *text, Reason: "Confirmed in response to: " + question.Question,
		Confidence: model.Confidence{Level: "human_confirmed", Score: 1}, Evidence: append(question.Evidence, answerID), CreatedAt: model.Now()}
	claimID, err := s.Put(claim)
	if err != nil {
		return err
	}
	relation := model.Relation{Type: "relation", Schema: model.SchemaVersion, Relation: "resolves", From: claimID, To: questionID, Reason: "Human answer recorded", CreatedAt: model.Now()}
	relationID, err := s.Put(relation)
	if err != nil {
		return err
	}
	commit, err := s.Commit([]string{answerID, claimID}, []string{relationID}, "Resolve question: "+short(question.Question, 50), *by)
	if err != nil {
		return err
	}
	if _, err = index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"answer": answerID, "claim": claimID, "relation": relationID, "commit": commit})
}

func (a *App) context(args []string) error {
	set := flags("context", a.Err)
	var jsonRequested bool
	args, jsonRequested = removeBoolFlag(args, "--json")
	asJSON := set.Bool("json", jsonRequested, "JSON output")
	confidence := set.String("confidence", "", "filter by observed, inferred, or human_confirmed")
	kind := set.String("kind", "", "filter by indexed kind")
	scope := set.String("scope", "", "filter by file, module, or symbol scope")
	if err := set.Parse(args); err != nil {
		return err
	}
	if set.NArg() == 0 {
		return errors.New("context query is required")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	results, err := index.SearchWithOptions(s, strings.Join(set.Args(), " "), 30, index.SearchOptions{Confidence: *confidence, Kind: *kind, Scope: *scope})
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.Out, results)
	}
	for _, result := range results {
		fmt.Fprintf(a.Out, "%s  %-12s %s\n    scope: %s\n", result.ID[:12], result.Kind, result.Text, result.Scope)
		if result.Confidence != "" {
			fmt.Fprintf(a.Out, "    confidence: %s\n", result.Confidence)
		}
		if len(result.Evidence) > 0 {
			fmt.Fprintf(a.Out, "    evidence: %s\n", strings.Join(result.Evidence, ", "))
		}
		if result.Warning != "" {
			fmt.Fprintf(a.Out, "    warning: %s\n", result.Warning)
		}
	}
	return nil
}

func (a *App) questions(args []string) error {
	set := flags("questions", a.Err)
	asJSON := set.Bool("json", false, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	resolved, err := index.ResolvedQuestions(s)
	if err != nil {
		return err
	}
	reachable, err := s.Reachable("")
	if err != nil {
		return err
	}
	type item struct {
		ID       string      `json:"id"`
		Question string      `json:"question"`
		Risk     string      `json:"risk"`
		Scope    model.Scope `json:"scope"`
	}
	var result []item
	for id := range reachable {
		if resolved[id] {
			continue
		}
		var raw map[string]any
		if err := s.Get(id, &raw); err != nil || raw["type"] != "question" {
			continue
		}
		var q model.Question
		if err := s.Get(id, &q); err != nil {
			return err
		}
		result = append(result, item{ID: id, Question: q.Question, Risk: q.Risk, Scope: q.Scope})
	}
	riskRank := map[string]int{"high": 3, "medium": 2, "low": 1}
	sort.Slice(result, func(i, j int) bool {
		if riskRank[result[i].Risk] == riskRank[result[j].Risk] {
			return result[i].ID < result[j].ID
		}
		return riskRank[result[i].Risk] > riskRank[result[j].Risk]
	})
	if *asJSON {
		return writeJSON(a.Out, result)
	}
	for _, q := range result {
		fmt.Fprintf(a.Out, "%s [%s] %s\n", q.ID[:12], q.Risk, q.Question)
	}
	return nil
}

func (a *App) log(args []string) error {
	set := flags("log", a.Err)
	asJSON := set.Bool("json", false, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	commits, err := s.WalkCommits("")
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.Out, commits)
	}
	for _, item := range commits {
		fmt.Fprintf(a.Out, "%s %s %s\n", item.ID[:12], item.Commit.CreatedAt, item.Commit.Message)
	}
	return nil
}

func (a *App) diff(args []string) error {
	set := flags("diff", a.Err)
	var jsonRequested bool
	args, jsonRequested = removeBoolFlag(args, "--json")
	asJSON := set.Bool("json", jsonRequested, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	if set.NArg() != 2 {
		return errors.New("usage: codemem diff VERSION_A VERSION_B")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	aObjects, err := s.Reachable(set.Arg(0))
	if err != nil {
		return err
	}
	bObjects, err := s.Reachable(set.Arg(1))
	if err != nil {
		return err
	}
	var added, removed []string
	for id := range bObjects {
		if !aObjects[id] {
			added = append(added, id)
		}
	}
	for id := range aObjects {
		if !bObjects[id] {
			removed = append(removed, id)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	result := map[string]any{"added": added, "removed": removed}
	if *asJSON {
		return writeJSON(a.Out, result)
	}
	fmt.Fprintf(a.Out, "Added (%d):\n", len(added))
	for _, id := range added {
		fmt.Fprintf(a.Out, "  %s\n", id)
	}
	fmt.Fprintf(a.Out, "Removed (%d):\n", len(removed))
	for _, id := range removed {
		fmt.Fprintf(a.Out, "  %s\n", id)
	}
	return nil
}

func (a *App) rebuild(args []string) error {
	set := flags("rebuild-index", a.Err)
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	counts, err := index.Rebuild(s)
	if err != nil {
		return err
	}
	return writeJSON(a.Out, counts)
}

func (a *App) verify(args []string) error {
	set := flags("verify", a.Err)
	var jsonRequested bool
	args, jsonRequested = removeBoolFlag(args, "--json")
	asJSON := set.Bool("json", jsonRequested, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	report, err := s.Integrity()
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(a.Out, report)
	}
	fmt.Fprintf(a.Out, "ok: objects=%d commits=%d reachable=%d orphans=%d\n", report.Objects, report.Commits, report.Reachable, report.Orphans)
	return nil
}

type doctorCheck struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type doctorReport struct {
	Schema int                    `json:"schema"`
	OK     bool                   `json:"ok"`
	Checks map[string]doctorCheck `json:"checks"`
	Counts map[string]int         `json:"index_counts,omitempty"`
}

func (a *App) doctor(args []string) error {
	set := flags("doctor", a.Err)
	var jsonRequested bool
	args, jsonRequested = removeBoolFlag(args, "--json")
	asJSON := set.Bool("json", jsonRequested, "JSON output")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	report := doctorReport{Schema: model.SchemaVersion, OK: true, Checks: map[string]doctorCheck{}}
	integrity, err := s.Integrity()
	if err != nil {
		report.OK = false
		report.Checks["objects"] = doctorCheck{Detail: err.Error()}
	} else {
		report.Counts = map[string]int{"objects": integrity.Objects, "commits": integrity.Commits, "reachable": integrity.Reachable, "orphans": integrity.Orphans}
		detail := fmt.Sprintf("content-addressed objects and commit DAG verified (%d orphan objects)", integrity.Orphans)
		report.Checks["objects"] = doctorCheck{OK: true, Detail: detail}
	}
	for _, refName := range []string{"heads/main", "changes/current", "discovery/current"} {
		value, err := s.ReadRef(refName)
		key := "ref_" + strings.ReplaceAll(refName, "/", "_")
		if err != nil {
			report.OK = false
			report.Checks[key] = doctorCheck{Detail: err.Error()}
			continue
		}
		if value == "" {
			report.Checks[key] = doctorCheck{OK: true, Detail: "absent"}
			continue
		}
		var raw json.RawMessage
		if err := s.Get(value, &raw); err != nil {
			report.OK = false
			report.Checks[key] = doctorCheck{Detail: fmt.Sprintf("%s -> %v", value[:min(len(value), 12)], err)}
		} else {
			report.Checks[key] = doctorCheck{OK: true, Detail: value[:min(len(value), 12)]}
		}
	}
	counts, err := index.Rebuild(s)
	if err != nil {
		report.OK = false
		report.Checks["index_rebuild"] = doctorCheck{Detail: err.Error()}
	} else {
		report.Counts = counts
		report.Checks["index_rebuild"] = doctorCheck{OK: true, Detail: "SQLite index rebuilt from immutable objects"}
	}

	if executable, err := os.Executable(); err != nil {
		report.OK = false
		report.Checks["binary"] = doctorCheck{Detail: err.Error()}
	} else if info, err := os.Stat(executable); err != nil || info.Size() == 0 || info.Mode().Perm()&0o111 == 0 {
		report.OK = false
		detail := executable
		if err != nil {
			detail += ": " + err.Error()
		} else {
			detail += ": missing executable bit or empty file"
		}
		report.Checks["binary"] = doctorCheck{Detail: detail}
	} else {
		report.Checks["binary"] = doctorCheck{OK: true, Detail: fmt.Sprintf("%s (version %s)", executable, Version)}
	}

	gitDir := gitOutput(s.Root, "rev-parse", "--git-dir")
	if gitDir == "" {
		report.Checks["hooks"] = doctorCheck{OK: true, Detail: "not a Git repository"}
	} else {
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(s.Root, gitDir)
		}
		preCommit := filepath.Join(gitDir, "hooks", "pre-commit")
		sessionHook := filepath.Join(s.Dir(), "hooks", sessionHookName)
		preOK, preDetail := fileContains(preCommit, "codemem check-commit")
		sessionOK, sessionDetail := fileContains(sessionHook, "codemem bootstrap --json")
		if !preOK || !sessionOK {
			report.OK = false
			report.Checks["hooks"] = doctorCheck{Detail: "pre-commit=" + preDetail + ", session-start=" + sessionDetail}
		} else {
			report.Checks["hooks"] = doctorCheck{OK: true, Detail: "pre-commit and session-start installed"}
		}
	}

	activeChange, _ := s.CurrentChange()
	receipt, receiptErr := readPreflightReceipt(s.Root)
	if errors.Is(receiptErr, os.ErrNotExist) {
		report.Checks["receipt"] = doctorCheck{OK: true, Detail: "missing (run preflight before editing)"}
	} else if receiptErr != nil {
		report.OK = false
		report.Checks["receipt"] = doctorCheck{Detail: receiptErr.Error()}
	} else if reason, _ := receiptAllows(receipt, s.Root, s.CodeState(), receipt.Files); reason != "" {
		if activeChange == "" {
			report.Checks["receipt"] = doctorCheck{OK: true, Detail: reason + " (no active change)"}
		} else {
			report.OK = false
			report.Checks["receipt"] = doctorCheck{Detail: reason}
		}
	} else {
		report.Checks["receipt"] = doctorCheck{OK: true, Detail: "valid"}
	}

	permissionPaths := []string{s.Dir(), s.ObjectsDir(), filepath.Dir(s.RefPath("heads/main"))}
	permissionOK := true
	for _, path := range permissionPaths {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0o200 == 0 {
			permissionOK = false
			break
		}
	}
	if !permissionOK {
		report.OK = false
		report.Checks["permissions"] = doctorCheck{Detail: "codemem directories are not writable"}
	} else {
		report.Checks["permissions"] = doctorCheck{OK: true, Detail: "codemem directories writable"}
	}
	if *asJSON {
		return writeJSON(a.Out, report)
	}
	if report.OK {
		fmt.Fprintln(a.Out, "ok")
	} else {
		fmt.Fprintln(a.Out, "failed")
	}
	for _, name := range sortedKeys(report.Checks) {
		check := report.Checks[name]
		status := "ok"
		if !check.OK {
			status = "FAILED"
		}
		fmt.Fprintf(a.Out, "%s: %s", name, status)
		if check.Detail != "" {
			fmt.Fprintf(a.Out, " (%s)", check.Detail)
		}
		fmt.Fprintln(a.Out)
	}
	if !report.OK {
		return errors.New("doctor checks failed")
	}
	return nil
}

func constraintConflict(s *store.Store, changeID string, constraints []index.Result) bool {
	if changeID == "" {
		return false
	}
	var change model.Change
	if err := s.Get(changeID, &change); err != nil {
		return false
	}
	intent := strings.ToLower(change.Title + " " + change.Intent)
	if !strings.Contains(intent, "sqlite") {
		return false
	}
	for _, constraint := range constraints {
		text := strings.ToLower(constraint.Text)
		if !strings.Contains(text, "sqlite") {
			continue
		}
		for _, marker := range []string{"唯一", "only", "sole", "source of truth", "事实来源"} {
			if strings.Contains(intent, marker) {
				return true
			}
		}
	}
	return false
}

func fileContains(path, needle string) (bool, string) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, "missing"
	}
	if err != nil {
		return false, err.Error()
	}
	if !strings.Contains(string(data), needle) {
		return false, "missing managed command"
	}
	return true, "installed"
}

func sortedKeys(values map[string]doctorCheck) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func writeJSON(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}
func short(value string, limit int) string {
	if len([]rune(value)) <= limit {
		return value
	}
	return string([]rune(value)[:limit]) + "…"
}

func removeBoolFlag(args []string, name string) ([]string, bool) {
	filtered := make([]string, 0, len(args))
	found := false
	for _, arg := range args {
		if arg == name {
			found = true
			continue
		}
		filtered = append(filtered, arg)
	}
	return filtered, found
}

func gitOutput(root string, args ...string) string {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func (a *App) explore(args []string) error {
	set := flags("explore", a.Err)
	limit := set.Int("limit", 10, "maximum findings")
	record := set.Bool("record", false, "record findings as questions")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	type finding struct {
		Path   string `json:"path"`
		Line   int    `json:"line"`
		Text   string `json:"text"`
		Reason string `json:"reason"`
	}
	var findings []finding
	skip := map[string]bool{".git": true, ".codemem": true, "vendor": true, "node_modules": true, "dist": true, "build": true}
	err = filepath.WalkDir(s.Root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if path != s.Root && skip[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if len(findings) >= *limit {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.Size() > 1<<20 {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		allowed := map[string]bool{".go": true, ".rs": true, ".c": true, ".cc": true, ".cpp": true, ".h": true, ".hpp": true, ".py": true, ".java": true, ".kt": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".rb": true, ".php": true, ".swift": true}
		if !allowed[ext] {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer file.Close()
		scanner, line := bufio.NewScanner(file), 0
		for scanner.Scan() && len(findings) < *limit {
			line++
			text := strings.TrimSpace(scanner.Text())
			lower := strings.ToLower(text)
			if strings.Contains(lower, "hack") || strings.Contains(lower, "fixme") || strings.Contains(lower, "todo") || strings.Contains(lower, "legacy") || strings.Contains(lower, "compat") {
				rel, _ := filepath.Rel(s.Root, path)
				findings = append(findings, finding{rel, line, short(text, 180), "special-case marker needs intent verification"})
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !*record {
		return writeJSON(a.Out, findings)
	}
	var questionIDs, evidenceIDs []string
	for _, finding := range findings {
		evidence := model.Evidence{Type: "evidence", Schema: model.SchemaVersion, Kind: "code", Source: model.EvidenceSource{Commit: s.CodeState().BaseCommit, Path: finding.Path, LineFrom: finding.Line, LineTo: finding.Line}, Summary: finding.Text, Captured: model.Now(), CapturedBy: "codemem explore"}
		eid, err := s.Put(evidence)
		if err != nil {
			return err
		}
		evidenceIDs = append(evidenceIDs, eid)
		q := model.Question{Type: "question", Schema: model.SchemaVersion, Scope: model.Scope{Files: []string{finding.Path}}, Question: fmt.Sprintf("Why does %s:%d contain this special-case marker, and what must future changes preserve?", finding.Path, finding.Line), Evidence: []string{eid}, Risk: "medium", StopPolicy: "ask_before_behavior_change", CreatedAt: model.Now()}
		qid, err := s.Put(q)
		if err != nil {
			return err
		}
		questionIDs = append(questionIDs, qid)
	}
	objects := append(evidenceIDs, questionIDs...)
	commit, err := s.Commit(objects, nil, fmt.Sprintf("Record %d exploration questions", len(questionIDs)), "")
	if err != nil {
		return err
	}
	if _, err = index.Rebuild(s); err != nil {
		return err
	}
	return writeJSON(a.Out, map[string]any{"findings": findings, "questions": questionIDs, "commit": commit})
}

func (a *App) reviewDiff(args []string) error {
	set := flags("review-diff", a.Err)
	record := set.Bool("record", false, "record unexplained changes as a question")
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	files := changedFiles(s.Root)
	var related []index.Result
	seen := map[string]bool{}
	for _, file := range files {
		results, _ := index.Search(s, file, 20)
		for _, result := range results {
			if !seen[result.ID] {
				seen[result.ID] = true
				related = append(related, result)
			}
		}
	}
	result := map[string]any{"files": files, "related_knowledge": related, "needs_human_context": len(files) > 0 && len(related) == 0}
	if *record && len(files) > 0 && len(related) == 0 {
		q := model.Question{Type: "question", Schema: model.SchemaVersion, Scope: model.Scope{Files: files}, Question: "What is the intent of the current code change, and which behavior or tradeoff must future changes preserve?", Risk: "medium", StopPolicy: "ask_before_commit", CreatedAt: model.Now()}
		qid, e := s.Put(q)
		if e != nil {
			return e
		}
		commit, e := s.Commit([]string{qid}, nil, "Ask for intent of unexplained code change", "")
		if e != nil {
			return e
		}
		if _, e = index.Rebuild(s); e != nil {
			return e
		}
		result["question"] = qid
		result["commit"] = commit
	}
	return writeJSON(a.Out, result)
}

func changedFiles(root string) []string {
	seen := map[string]bool{}
	var files []string
	outputs := []string{
		gitOutput(root, "diff", "--name-only", "HEAD", "--", ".", ":(exclude).codemem"),
		gitOutput(root, "ls-files", "--others", "--exclude-standard"),
	}
	for _, output := range outputs {
		for _, file := range strings.Split(output, "\n") {
			file = strings.TrimSpace(file)
			if file == "" || file == ".codemem" || strings.HasPrefix(file, ".codemem/") || seen[file] {
				continue
			}
			seen[file] = true
			files = append(files, file)
		}
	}
	sort.Strings(files)
	return files
}

func (a *App) export(args []string) error {
	set := flags("export", a.Err)
	if err := set.Parse(args); err != nil {
		return err
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	reachable, err := s.Reachable("")
	if err != nil {
		return err
	}
	resolved, err := index.ResolvedQuestions(s)
	if err != nil {
		return err
	}
	db, err := index.Ensure(s)
	if err != nil {
		return err
	}
	defer db.Close()
	tagged, err := index.RelationTargets(db, "supersedes", "invalidates")
	if err != nil {
		return err
	}
	tagFor := func(id string) string {
		if rel, ok := tagged[id]; ok {
			if rel == "supersedes" {
				return "**[superseded]** "
			}
			return "**[invalidated]** "
		}
		return ""
	}
	var claims []struct {
		ID    string
		Value model.Claim
	}
	var questions []struct {
		ID    string
		Value model.Question
	}
	for id := range reachable {
		var raw map[string]any
		if err := s.Get(id, &raw); err != nil {
			return err
		}
		switch raw["type"] {
		case "claim":
			var value model.Claim
			if err := s.Get(id, &value); err != nil {
				return err
			}
			claims = append(claims, struct {
				ID    string
				Value model.Claim
			}{id, value})
		case "question":
			if resolved[id] {
				continue
			}
			var value model.Question
			if err := s.Get(id, &value); err != nil {
				return err
			}
			questions = append(questions, struct {
				ID    string
				Value model.Question
			}{id, value})
		}
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].ID < claims[j].ID })
	sort.Slice(questions, func(i, j int) bool { return questions[i].ID < questions[j].ID })
	var out strings.Builder
	out.WriteString("# Code Memory\n\nGenerated from immutable codemem objects.\n\n## Claims\n\n")
	for _, item := range claims {
		tag := tagFor(item.ID)
		fmt.Fprintf(&out, "### %s%s `%s`\n\n%s\n\n", tag, item.Value.ClaimKind, item.ID[:12], item.Value.Statement)
		if item.Value.Reason != "" {
			fmt.Fprintf(&out, "**Reason:** %s\n\n", item.Value.Reason)
		}
		fmt.Fprintf(&out, "**Confidence:** %s (%.2f)\n\n", item.Value.Confidence.Level, item.Value.Confidence.Score)
	}
	out.WriteString("## Open questions\n\n")
	for _, item := range questions {
		tag := tagFor(item.ID)
		fmt.Fprintf(&out, "- %s`%s` **[%s]** %s\n", tag, item.ID[:12], item.Value.Risk, item.Value.Question)
	}
	path := filepath.Join(s.Dir(), "exports", "memory.md")
	if err := os.WriteFile(path, []byte(out.String()), 0o644); err != nil {
		return err
	}
	fmt.Fprintln(a.Out, path)
	return nil
}
