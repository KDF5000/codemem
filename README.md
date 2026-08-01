# codemem

`codemem` is a local-first, versioned memory layer for codebases and coding agents. It records evidence, unresolved questions, human-confirmed decisions, and relationships without turning AI inference into project fact.

## MVP architecture

- `.codemem/objects/`: immutable canonical JSON objects addressed by SHA-256
- `.codemem/refs/heads/main`: current knowledge commit
- knowledge commits: a DAG tied to the current Git code state
- `.git/codemem/index.sqlite`: disposable SQLite search index, rebuilt from objects
- `.codemem/exports/memory.md`: generated human-readable view

SQLite is never the source of truth. Deleting it and running `codemem rebuild-index` preserves all knowledge.

See [`docs/ROADMAP.md`](docs/ROADMAP.md) for the product plan, implementation phases, and non-goals.

## Install

```bash
go install github.com/KDF5000/codemem/cmd/codemem@latest
```

From a local checkout:

```bash
go build -o ./bin/codemem ./cmd/codemem
```

## Quick start

```bash
cd your-repository
codemem init
codemem agent install

# Start from the intent supplied to the coding agent
codemem change start \
  --title "Fix legacy order retries" \
  --intent "Prevent v3 clients from retrying NOT_FOUND forever" \
  --file src/order/query.go

# Load applicable decisions and stop signals before editing
codemem preflight src/order/query.go --json

# Find suspicious compatibility markers without recording anything
codemem explore

# Record the top findings as evidence-backed open questions
codemem explore --limit 10 --record
codemem questions

# A human resolves one question; this creates an answer, a confirmed claim,
# and a resolves relationship. The old question remains immutable.
codemem answer <question-id> \
  --text "v3 clients retry forever when they receive NOT_FOUND" \
  --by alice

codemem context "OrderQueryService legacy"
codemem review-diff
codemem change finish --summary "Preserved v3 response semantics and added a retry regression test"
codemem export
codemem verify
```

## Commands

### Install the coding-agent protocol

```bash
codemem agent install
```

This idempotently adds a managed workflow block to `AGENTS.md` and writes `.codemem/AGENT_PROTOCOL.md`. It tells agents when to query memory, when to stop and ask a person, and how to persist the answer.

### Record direct evidence

```bash
codemem evidence add \
  --kind code \
  --summary "version <= 3 returns an empty result instead of NOT_FOUND" \
  --file src/order/query.go \
  --symbol OrderQueryService.Query \
  --line 121:143
```

Evidence records observed facts. It does not claim to know why the code behaves that way.

### Record known information

```bash
codemem add \
  --kind decision \
  --statement "Legacy clients receive an empty result instead of NOT_FOUND" \
  --reason "v3 retries NOT_FOUND forever" \
  --file src/order/query.go \
  --symbol OrderQueryService.Query \
  --constraint "Confirm v3 traffic is zero before removal" \
  --invalid-when "v3 clients are retired"
```

Confidence levels:

- `observed`: directly supported by code or tests
- `inferred`: AI interpretation, never treated as confirmed intent
- `human_confirmed`: explicitly confirmed by a person

### Ask rather than guess

```bash
codemem question \
  --text "Why does quota failure return success?" \
  --candidate "availability is preferred" \
  --candidate "an asynchronous repair job compensates" \
  --risk high \
  --file src/quota/manager.go
```

### Agent integration

`codemem preflight` returns a machine-readable verdict:

```json
{
  "verdict": "ask_human",
  "files": ["src/order/query.go"],
  "active_change": "...",
  "open_questions": [],
  "required_actions": [
    "record task intent with codemem change start"
  ]
}
```

Verdicts are currently `proceed` or `ask_human`. An agent must inspect code, tests, and Git history before asking, but must not guess when ambiguity remains.

All query commands support stable text output; `context`, `questions`, `log`, and `diff` also support `--json` for agents.

## Enforcement: receipts and Git hooks

`AGENTS.md` is guidance, not a security boundary. For local enforcement, install the managed pre-commit hook:

```bash
codemem hooks install
# Registers the pre-commit guard and generates:
# .codemem/hooks/session-start.sh
```

`codemem hooks install` detects installed Claude Code, Codex, Trae CLI, and pi commands/config directories, then writes only project-local integration files:

```text
.claude/settings.local.json   # Claude Code SessionStart
.codex/hooks.json              # Codex SessionStart
.trae/hooks.json              # Trae CLI SessionStart
.pi/extensions/codemem.ts      # pi session_start/before_agent_start
```

Existing JSON configuration is preserved and repeated installation is idempotent. It does not modify `~/.claude`, `~/.codex`, or `~/.trae`.

For pi, the project-local `.pi/extensions/codemem.ts` automatically runs the read-only bootstrap and injects its result before each agent run. For other agents with a SessionStart hook, register `.codemem/hooks/session-start.sh`; it runs:

```bash
codemem bootstrap --json
```

This injects the repository, active change, receipt state, and required codemem workflow before the agent acts. It does not modify code or knowledge.

Before editing, run preflight for the intended files:

```bash
codemem preflight internal/store/store.go --json
codemem receipt status --json
```

`preflight` writes a short-lived receipt bound to the current Git HEAD, branch, and file scope. The hook runs `codemem check-commit` and blocks a commit when the receipt is missing, expired, created for another HEAD/branch, or does not cover a staged file. It also rechecks the current preflight verdict. The receipt is runtime state and is ignored by Git.

Use the same check in CI:

```bash
codemem check-commit --json
codemem verify
```

This does not prevent an agent from reading files before loading `AGENTS.md`; it makes the pre-commit boundary enforceable. Agent hooks or skills can be added later for earlier automatic bootstrap.

## Current MVP limits

- one mutable knowledge ref (`main`); commit objects already support multiple parents, but merge commands are not implemented
- one active change per worktree
- deterministic source scanning only; reasoning is supplied by the calling coding agent, not an embedded model provider
- no AST-level symbol tracking yet
- no S3 remote backend or object packing
- `review-diff` correlates changed file paths with indexed knowledge; semantic diff analysis comes later

These limits are intentional. The MVP tests whether questions are useful and whether confirmed knowledge is recalled during later changes before investing in remote storage or deeper indexing.
