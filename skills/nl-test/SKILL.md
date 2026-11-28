---
name: nl-test
description: Use nl-test to write or run natural-language tests in nl-tests/**/*.nltest.yaml.
---

Run `nl-test` in the repo root (default dir: `nl-tests/`):

- `nl-test list` — list tests
- `nl-test status` — check RUN vs SKIP (cache hit)
- `nl-test run` — run changed/uncached tests in parallel (`--only <id>`, `--dry-run`, `--no-cache`)

To add a test, create `nl-tests/<domain>/<goal>/<name>.nltest.yaml` with `version: "1"`, `defaults`, and `tests` (`id`, `title`, `box` [`blackbox` | `whitebox`, required], `origin`, `watch`, `spec`). Deterministic shell/`go test` checks can use `preflight` with `if_exit_0: pass` (default `if_nonzero: fail`) with no `spec` required and zero AI agent cost. Run `nl-test --help` for full flags.
