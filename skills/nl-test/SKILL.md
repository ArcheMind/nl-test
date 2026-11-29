---
name: nl-test
description: Use nl-test to write or run natural-language tests in nl-tests/**/*.nltest.yaml.
---

Run `nl-test` in the repo root (default dir: `nl-tests/`):

- `nl-test list` — list tests
- `nl-test status` — check RUN vs SKIP (cache hit) and matched `watch` count
- `nl-test run` — run changed/uncached tests with global active-agent cap (`--concurrency 3`, `--context-window 25000`, `--only <id>`, `--dry-run`, `--no-cache`)

Adding tests:

- Path: `nl-tests/<根利益>/<子目标>/<测试名>.nltest.yaml` with `version: "1"`, `defaults`, and `tests` (`id`, `title`, `box` [`blackbox` | `whitebox`, required], `origin`, `watch`, `spec`).
- Test coarse-grained root interests and observable contracts, not internal implementation details; keep `watch` globs narrow so caching stays effective (omitted `watch` defaults to `**`).
- Use `preflight` for deterministic checks: `if_exit_0: pass` (default `if_nonzero: fail`) needs no `spec` and costs zero AI agent calls; pair with `if_nonzero: continue` to escalate to an agent only on failure.
- When a preflight's final action is `continue` (including `if_nonzero: continue`), stdout must contain only a JSON array of all source-file paths to review, for example `["internal/runner.go", "internal/runner_test.go"]`. Paths are relative to the execution workspace, may include deleted files for Git inspection, and must not be empty, absolute, directories, or escape the workspace. `[]` is allowed. Emit diagnostics on stderr; they are retained separately and do not enter the initial agent prompt.
- The agent receives the complete path list without a 60-file truncation. `nl-test` schedules work in `test x file package` units (conservative byte-based packing upper bound <= `2/3` of `--context-window`, distinct from provider-measured runtime context usage), prioritizes different tests over extra packages of the same test, reuses idle same-test sessions under `--context-window`, steers other active same-test workers on every assignment, and rotates to a fresh generation with an English handoff when measured context exceeds `--context-window`. Do not emit diffs, source bodies, or a path to a review-body artifact in place of the source-file list. A deterministic `pass` or `fail` result does not require this JSON contract. Tests without preflight retain the existing `watch`/context path flow.
- The preflight producer still chooses the review scope. The path-array contract does not implement incremental scope or a first-run baseline.
- After editing, run `nl-test status` to verify syntax and non-zero `watch` matches. Run `nl-test --help` for full flags.

Project contracts:

- Copy `templates/meta.nltest.yaml` from the nl-test distribution into the project's `nl-tests/meta.nltest.yaml`, then edit its criteria to express project rules.
- Meta suites use the ordinary suite format and review ordinary NL Test definitions in their directory and descendants; all meta suites are excluded from review targets. Nested suites add local contracts.
- `run` checks applicable contracts before ordinary tests and blocks business execution on contract failure/error. `--only` retains the selected ordinary tests' contracts. `status`/`list` show contracts without executing them.
- Meta review scope and cache inputs are derived automatically from discovered ordinary suites; `watch`/`ignore` do not override that scope. Use `context` for project requirements. Do not execute governed business specifications while reviewing definitions.
