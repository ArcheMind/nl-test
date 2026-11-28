---
name: nl-test
description: Use nl-test to write or run natural-language tests in nl-tests/**/*.nltest.yaml.
---

Run `nl-test` in the repo root (default dir: `nl-tests/`):

- `nl-test list` — list tests
- `nl-test status` — check RUN vs SKIP (cache hit) and matched `watch` count
- `nl-test run` — run changed/uncached tests in parallel (`--only <id>`, `--dry-run`, `--no-cache`)

Adding tests:

- Path: `nl-tests/<根利益>/<子目标>/<测试名>.nltest.yaml` with `version: "1"`, `defaults`, and `tests` (`id`, `title`, `box` [`blackbox` | `whitebox`, required], `origin`, `watch`, `spec`).
- Test coarse-grained root interests and observable contracts, not internal implementation details; keep `watch` globs narrow so caching stays effective (omitted `watch` defaults to `**`).
- Use `preflight` for deterministic checks: `if_exit_0: pass` (default `if_nonzero: fail`) needs no `spec` and costs zero AI agent calls; pair with `if_nonzero: continue` to escalate to an agent only on failure.
- After editing, run `nl-test status` to verify syntax and non-zero `watch` matches. Run `nl-test --help` for full flags.
