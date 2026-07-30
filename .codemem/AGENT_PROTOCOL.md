<!-- codemem-agent:start -->
## Code memory workflow

This repository uses codemem. Treat it as the source of truth for recorded implementation intent.

Before changing code:
1. Run `codemem change status`. If there is no active change, run `codemem change start --title ... --intent ... --file ...` using the user's stated intent.
2. Run `codemem preflight <relevant-files> --json`.
3. Read relevant decisions, constraints, and open questions with `codemem context <file-or-symbol> --json`.
4. If the verdict is `ask_human`, inspect code, tests, and Git history first. If ambiguity remains, ask the user. Do not guess.
5. Treat inferred claims as hypotheses. Only human_confirmed claims represent confirmed intent.

While investigating:
- Record concrete code, test, and Git facts with `codemem evidence add`.
- Record unresolved ambiguity with `codemem question`, including evidence and candidate explanations.
- After the user responds, persist the answer with `codemem answer`.

Before finishing:
1. Run `codemem review-diff`.
2. Resolve or report relevant open questions.
3. Run `codemem change finish --summary ...`.
4. Never edit files under `.codemem/objects` manually.
<!-- codemem-agent:end -->
