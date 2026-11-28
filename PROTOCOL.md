# NL Test Protocol v1

`nl-test` is a declarative, YAML-first protocol for natural-language tests and high-level project rules executed by coding agents.

## 1. Directory Hierarchy & File Discovery

`nl-test` scans a directory (default `nl-tests/`) recursively for `*.yaml` and `*.yml` files (ignoring hidden directories).

**Directory hierarchy encodes the causal chain from root interest to concrete test**:
```text
nl-tests/
  <root-interest>/
    <intermediate-goal>/
      <test>.nltest.yaml
```
`nl-test` automatically extracts the relative directory segments as `goal_chain` (e.g. `agent-focus -> avoid-half-baked-surface -> no-opencode`) and passes it to the agent.

## 2. Schema (`version: "1"`)

A file defines a **Suite** with optional `defaults` and a list of `tests`:

```yaml
version: "1"

defaults:
  agent: pi            # pi | agy | claude | codex
  model: ""            # optional native model ID
  mode: normal         # normal | yolo
  box: blackbox        # blackbox | whitebox (required on test or defaults)
  isolation: readonly  # readonly | worktree | tempdir
  timeout: 3m
  watch: []
  ignore: []
  context: []

tests:
  - id: no-opencode
    title: "No OpenCode support or references"
    origin:
      date: "2026-11-27"
      ref: "https://github.com/ArcheMind/sessionman/issues/..."
      quote: "直接从代码库里全部删掉吧"
    watch: ["cmd/**", "internal/**", "Makefile", "README.md", "docs/**"]
    ignore: ["CHANGELOG.md"]
    context: []
    box: blackbox        # required (or via defaults.box): blackbox | whitebox
    isolation: readonly
    parallel_group: ""
    depends_on: []
    preflight:
      run: 'rg -n -i "opencode|open code|open_code" cmd internal Makefile README.md docs'
      if_exit_0: continue   # continue | pass | fail
      if_nonzero: pass      # continue | pass | fail
    judgment:
      mode: boolean         # boolean | rubric
      min_score: 80         # rubric pass threshold (0-100)
      runs: 1               # repeat count for stability
      aggregation: median   # median | majority | all
      criteria:
        - name: clarity
          weight: 50
          desc: "Explanation is clear and actionable"
    spec: |
      Natural-language specification...
    # Or reference an external document instead of inline spec:
    # spec_file: docs/architecture.md
```

**Pure-preflight tests**: When `preflight` resolves both exit-0 and non-zero without `continue` (for example `if_exit_0: pass` with default `if_nonzero: fail`), `spec`/`spec_file` is optional, no AI agent is invoked (results report `agent: "preflight"`), and `--agent`/`--model` overrides do not affect the cache fingerprint.

## 3. Change Detection & Skipping

Before running `preflight` or invoking an agent, `nl-test` computes a deterministic SHA-256 fingerprint for each test:
1. Test definition (`id`, `spec` or `spec_file` content, `box`, `judgment`, `isolation`, `preflight`, plus `agent` and `model` for agent-evaluated tests).
2. All `context` files (relative path + SHA-256 content hash).
3. All `watch`ed files excluding `ignore` (relative path + SHA-256 content hash).

If `.nl-test/cache.json` records a `PASS` for the exact same fingerprint (and `--diff-base` does not indicate otherwise), the test is **SKIPPED** with zero agent cost.

## 4. Parallelism, Dependencies & Isolation

- **Parallelism**: Independent tests execute concurrently up to `--concurrency` workers.
- **`parallel_group`**: Tests sharing the same non-empty `parallel_group` are serialized with a group mutex.
- **`depends_on`**: A test waits for its dependencies; if any dependency `FAIL`s or `ERROR`s, the dependent test is skipped.
- **Isolation**:
  - `readonly` (default): runs directly in the repository root.
  - `worktree`: runs in a temporary detached `git worktree` (cleaned up on exit).
  - `tempdir`: runs in an empty temporary directory (cleaned up on exit).

## 5. Judgment & Evidence Contract

- **`boolean` mode**: Agent must return `PASS` or `FAIL` with verifiable `evidence` (`file:line` or command output).
- **`rubric` mode**: Agent scores each criterion (`0-100`), computes the weighted score, and passes iff `score >= min_score`.
- When `runs > 1`, `nl-test` executes `runs` independent attempts and aggregates via `median` (rubric), `majority` (boolean), or `all`.
