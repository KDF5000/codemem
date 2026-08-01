<!-- codemem-agent:start -->
## Code memory workflow

This repository uses codemem. Treat it as the source of truth for recorded implementation intent.

If you are running pi, the project-local `.pi/extensions/codemem.ts` automatically injects read-only bootstrap context before each agent run. Other agents can register `.codemem/hooks/session-start.sh` with their SessionStart hook. The Git pre-commit hook remains the final enforcement boundary.

Before changing code:
1. Run `codemem change status`. If there is no active change, run `codemem change start --title ... --intent ... --file ...` using the user's stated intent.
2. Run `codemem preflight <relevant-files> --json`. This creates a short-lived receipt; do not broaden the file scope afterward.
3. Run `codemem receipt status --json` if the task spans multiple steps or the branch changes.
4. Read relevant decisions, constraints, and open questions with `codemem context <file-or-symbol> --json`.
5. If the verdict is `ask_human`, inspect code, tests, and Git history first. If ambiguity remains, ask the user. Do not guess.
6. Treat inferred claims as hypotheses. Only human_confirmed claims represent confirmed intent.

While investigating:
- Record concrete code, test, and Git facts with `codemem evidence add`.
- Record unresolved ambiguity with `codemem question`, including evidence and candidate explanations.
- After the user responds, persist the answer with `codemem answer`.

Before finishing:
1. Run `codemem review-diff`.
2. Run `codemem check-commit --json`; a blocked result must be fixed, not bypassed.
3. Resolve or report relevant open questions.
4. Run `codemem change finish --summary ...`.
5. Never edit files under `.codemem/objects` manually.
<!-- codemem-agent:end -->

## Project planning

Read [`docs/ROADMAP.md`](docs/ROADMAP.md) before proposing or implementing project changes. It defines the product goal, non-negotiable architecture principles, current phase, acceptance criteria, and next priorities.
