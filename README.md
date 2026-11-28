# NL Test (`nl-test`)

Natural-language test & rule verifier powered by coding agents, with automatic parallel scheduling, change-aware skipping, and CI-native reporting.

## Features

- **Markdown + YAML frontmatter** -> **YAML**: Write high-level architectural, behavioral, or acceptance tests in plain language (`nl-tests/**/*.nltest.yaml`).
- **Automatic skip when unchanged**: Computes deterministic SHA-256 fingerprints over the test specification and all `watch`ed files (plus optional `--diff-base` git diff filtering). Passing tests are cached in `.nl-test/cache.json` and skipped with zero agent cost until relevant files change.
- **Parallel execution & worktree isolation**: Executes changed/uncached tests concurrently with a bounded worker pool, with optional per-test `isolated: true` temporary `git worktree` isolation.
- **CI integration**: Supports `text`, `json`, `junit` (JUnit XML), and `github` (`::error` annotations + `GITHUB_STEP_SUMMARY`) output formats.
- **SessionMan (`sm`) native**: Built-in `SMExecutor` dispatches tests through `sm agent exec` or `sm --json session continue` across `pi`, `agy`, `claude`, and `codex`.

## Quick Start

```bash
go install github.com/ArcheMind/nl-test/cmd/nl-test@latest

nl-test status --dir nl-tests
nl-test run --dir nl-tests --concurrency 4
nl-test run --dir nl-tests --format junit > nl-test-junit.xml
```

## Agent Skill

Install the [`nl-test` skill](skills/nl-test/SKILL.md) so coding agents know how to write and run `nl-tests/**/*.nltest.yaml`:

```bash
npx skills add ArcheMind/nl-test
```

Or copy `skills/nl-test` manually into your agent's skills directory (for example `~/.agents/skills/nl-test` or `~/.claude/skills/nl-test`).

## Test / Rule Format

```markdown
---
id: no-cross-layer-leak
watch:
  - "internal/sessions/**"
ignore:
  - "**/*.md"
agent: pi
isolated: false
---

# No cross-layer dependency

Verify that `internal/sessions/` never imports `internal/drivers/`.
```
