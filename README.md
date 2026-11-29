# NL Test (`nl-test`)

Natural-language test & rule verifier powered by coding agents, with automatic parallel scheduling, change-aware skipping, and CI-native reporting.

## Features

- **Markdown + YAML frontmatter** -> **YAML**: Write high-level architectural, behavioral, or acceptance tests in plain language (`nl-tests/**/*.nltest.yaml`).
- **Automatic skip when unchanged**: Computes deterministic SHA-256 fingerprints over the test specification and all `watch`ed files (plus optional `--diff-base` git diff filtering). Passing tests are cached in `.nl-test/cache.json` and skipped with zero agent cost until relevant files change.
- **Parallel execution & worktree isolation**: Executes changed/uncached tests concurrently with a bounded worker pool, with optional per-test `isolated: true` temporary `git worktree` isolation.
- **CI integration**: Supports `text`, `json`, `junit` (JUnit XML), and `github` (`::error` annotations + `GITHUB_STEP_SUMMARY`) output formats.
- **SessionMan (`sm`) native**: Built-in `SDKExecutor` dispatches tests through `github.com/ArcheMind/sessionman/sdk` and `sdk/session` across `pi`, `agy`, `claude`, and `codex`, with live mid-turn steering and context-window rotation.

## Quick Start

```bash
go install github.com/ArcheMind/nl-test/cmd/nl-test@latest

nl-test status --dir nl-tests
nl-test run --dir nl-tests --concurrency 3 --context-window 25000
nl-test run --dir nl-tests --format junit > nl-test-junit.xml
```

## Agent Skill

Install the [`nl-test` skill](skills/nl-test/SKILL.md) so coding agents know how to write and run `nl-tests/**/*.nltest.yaml`:

```bash
npx skills add ArcheMind/nl-test
```

Or copy `skills/nl-test` manually into your agent's skills directory (for example `~/.agents/skills/nl-test` or `~/.claude/skills/nl-test`).

## Preflight review files

When a preflight's final action is `continue` (including `if_nonzero: continue`),
its stdout must be a JSON array of the complete source-file paths to review:

```json
["internal/runner.go", "internal/runner_test.go"]
```

Paths are relative to the execution workspace. Empty strings, absolute paths,
directories, and paths escaping the workspace are rejected. Deleted source files
may be listed so the agent can inspect their Git changes; an empty array is valid.
Do not put logs, diffs, source bodies, or a path to a review-body artifact on
stdout. Send diagnostics to stderr; they are retained separately and excluded
from the initial agent prompt.

The agent receives every listed path, without the ordinary 60-file truncation,
and is scheduled in `test x file package` units bounded by `--context-window`
(default `25000`; package content upper bound <= 2/3 of window, distinct from
provider-measured runtime context usage) and `--concurrency` (default `3`
active agents globally). A deterministic `pass` or `fail` preflight result does
not require the path-array contract. Without preflight, tests retain the existing
`watch`/context path flow. The producer remains responsible for choosing the
review scope; path input does not create incremental scope or a first-run
baseline.

## Project NL Test Contracts

Place a standard suite at `nl-tests/meta.nltest.yaml` to define rules for the
project's NL Test definitions. Applicable contracts run before ordinary tests;
failure blocks execution, including when selecting ordinary tests with `--only`.
Nested meta suites apply to their directory and descendants. Contract results
use the existing change-aware cache.

Start by copying [`templates/meta.nltest.yaml`](templates/meta.nltest.yaml) to
`nl-tests/meta.nltest.yaml` and edit the criteria for your project. Contracts
review definitions rather than execute the tests they govern.
See [the protocol](PROTOCOL.md#6-project-nl-test-contracts) for scope and caching.

## Test / Rule Format

Use YAML suites with `version: "1"`, optional `defaults`, and `tests` containing
an `id`, `box`, and `spec` (or a deterministic preflight). See the complete
[protocol and example](PROTOCOL.md#2-schema-version-1).

## Local Development

Run `make test` for the Go test suite. Run `make install` to install this checkout
into `~/.local/bin`; override `GOBIN` when using a different executable directory.
