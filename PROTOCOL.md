# NL Test Protocol v1

`nl-test` is a declarative, YAML-first protocol for natural-language tests and high-level project rules executed by coding agents.

## 1. Directory Hierarchy & File Discovery

`nl-test` scans a directory (default `nl-tests/`) recursively for `*.yaml` and `*.yml` files (ignoring hidden directories).

**Ordinary test hierarchy expresses a stakeholder's causal chain**:
```text
nl-tests/
  <Stakeholder>/
    <Interest>/
      <Expectation>/
        <test>.nltest.yaml
```
The first level identifies whose interests are protected, the second the
Interest, the third the Expectation serving that Interest, and the fourth the
test file that checks the Expectation. These causal links must hold.
`meta.nltest.yaml` suites are exempt from this ordinary-test layout.

The loader extracts directory segments as `goal_chain` and passes them to the
agent. Structure, causal links, and the stakeholder subject check are reviewed
by the project's meta tests; the loader does not impose a fixed directory depth.
The subject check asks whether the corresponding Stakeholder can perceive and
judge the result expressed by each ordinary test. The starter meta template
contains the full positive and negative examples, including the user's original
statement: “界面上的东西，可见概念不应大于需要知道的概念”.

## 2. Schema (`version: "1"`)

A file defines a **Suite** with optional `defaults` and a list of `tests`.
Each test has an `id`, a required `box` (directly or through `defaults`), and a
`spec` or `spec_file`, except for pure-preflight tests as described below.
`origin` can record the requirement's date, reference, and quote.

`watch`, `ignore`, and `context` are workspace-relative glob patterns.
Omitting `watch` (without suite defaults) watches `**`. Choose a scope covering
necessary judgment evidence without unrelated files that increase Agent scanning
cost; the starter contract imposes no fixed file-count, size, or token threshold.

Example:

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
      run: |
        python3 -c 'import json, pathlib; print(json.dumps([str(p) for p in pathlib.Path("internal").rglob("*.go")]))'
      if_exit_0: continue   # continue | pass | fail
      if_nonzero: fail      # continue | pass | fail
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

**Agent handoff**: When the selected action is `continue` (for either exit code), stdout must be one JSON array of workspace-relative file paths, e.g. `["internal/example.go", "source file.go"]`. The list is complete, not a watched-file sample. Use `[]` for no files; do not print logs, diffs, or source contents to stdout. Paths cannot be empty strings, absolute paths, directories, or escape the workspace; deleted file paths are allowed for git inspection. stderr is retained separately as diagnostics and is not inserted into the agent prompt. Invalid path output is an execution error. `pass` and `fail` keep their existing exit-code behavior and accept ordinary command output.

A preflight with `if_exit_0: pass` and `if_nonzero: continue` can escalate to
an agent only when the deterministic check fails. Any `continue` action still
requires the source-file path-array output above, not a diff, source body, or
path to a review-body artifact. The producer chooses the review scope; this
contract does not implement incremental scope selection or a first-run baseline.
The complete path list is passed without the watched-file sample's truncation.
Tests without preflight retain the `watch`/`context` path flow.

**Pure-preflight tests**: When `preflight` resolves both exit-0 and non-zero without `continue` (for example `if_exit_0: pass` with default `if_nonzero: fail`), `spec`/`spec_file` is optional, no AI agent is invoked (results report `agent: "preflight"`), and `--agent`/`--model` overrides do not affect the cache fingerprint.

## 3. Change Detection & Skipping

Before running `preflight` or invoking an agent, `nl-test` computes a deterministic SHA-256 fingerprint for each test:
1. Test definition (`id`, `spec` or `spec_file` content, `box`, `judgment`, `isolation`, `preflight`, plus `agent` and `model` for agent-evaluated tests).
2. All `context` files (relative path + SHA-256 content hash).
3. All `watch`ed files excluding `ignore` (relative path + SHA-256 content hash).

If `.nl-test/cache.json` records a `PASS` for the exact same fingerprint (and `--diff-base` does not indicate otherwise), the test is **SKIPPED** with zero agent cost.

## 4. Parallelism, Packaging, Dependencies & Isolation

- **Global active-agent cap (`--concurrency`, default `3`)**: Limits total active agent turns across all tests and file packages.
- **File packaging & context window (`--context-window`, default `25000`)**:
  - Minimum schedulable unit is `test x file package`, with a conservative content-token upper bound (CJK/fullwidth character = 1 token, ASCII = `ceil(bytes/4)`, other non-ASCII = UTF-8 byte length) <= `2/3` of `--context-window` (distinct from provider-measured runtime context usage). Oversize files are split into bounded line segments, and a file is marked completed only after all its segments finish.
  - Different tests are prioritized over extra packages of the same test; idle same-test sessions are reused when provider-measured context usage is within `--context-window`; spare slots run parallel packages of a large test.
  - Every same-test package assignment sends an English live steer to other active workers on that test naming the newly claimed files/segments.
  - When provider-measured context usage exceeds `--context-window` (or is unavailable), the session rotates to a fresh agent generation with an English handoff of completed/scanned files.
- **`parallel_group`**: Tests sharing the same non-empty `parallel_group` are serialized across rules.
- **`depends_on`**: A test waits for its dependencies; if any dependency `FAIL`s or `ERROR`s, the dependent test is skipped.
- **Isolation**:
  - `readonly` (default): runs directly in the repository root.
  - `worktree`: runs in a temporary detached `git worktree` (cleaned up on exit).
  - `tempdir`: runs in an empty temporary directory (cleaned up on exit).

## 5. Judgment & Evidence Contract

- **`boolean` mode**: Agent must return `PASS` or `FAIL` with verifiable `evidence` (`file:line` or command output).
- **`rubric` mode**: Agent scores each criterion (`0-100`), computes the weighted score, and passes iff `score >= min_score`.
- When `runs > 1`, `nl-test` executes `runs` independent attempts and aggregates via `median` (rubric), `majority` (boolean), or `all`.

## 6. Project NL Test Contracts

A project can place a normal v1 suite at `nl-tests/meta.nltest.yaml`.
Its tests are contracts reviewing ordinary NL Test **definitions** in that
file's directory and all descendants. All `meta.nltest.yaml` suites are excluded
from review targets. Nested meta suites govern their own subtrees, so ordinary
tests in those subtrees are subject to both ancestor and local contracts.

`nl-test run` finishes all applicable contracts before starting ordinary tests.
Any contract failure or error blocks the selected ordinary tests and makes the
run unsuccessful. `--only` retains contracts applying to the selected ordinary
tests; it cannot bypass them. Contracts use the normal executor, evidence,
reporting, and passing-result cache. `status` and `list` include contracts without
executing them. An unchanged cached contract pass satisfies the gate.

Contract review targets are automatically derived from discovered ordinary suite
files, replacing the contract's `watch`/`ignore`; `context` remains available for
project requirements. Definition edits, additions, deletions, and referenced
`spec_file` changes invalidate cached contract passes. `--diff-base` cannot skip
an uncached contract. Contracts review definitions without running the governed
tests' preflights or business specifications; they do not recursively invoke
`nl-test`. Existing suite fields, including a contract's own preflight, retain
their normal meaning. IDs remain unique across all suites.

Copy `templates/meta.nltest.yaml` into a project's `nl-tests/meta.nltest.yaml`
and edit its criteria to express the project's rules. The starter suite has
exactly three tests: directory structure and causal chain, stakeholder subject
check (with positive and negative examples), and watch scanning cost. It adds
no separate origin or other generic authoring requirement beyond the protocol's
existing field semantics. No meta suite means no contract gate. Keep meta suites
inside the discovery directory passed by `--dir`.

## 7. Authoring and CLI Workflow

Run commands in the project repository root; the default discovery directory
is `nl-tests/`.

- `nl-test list` lists discovered tests.
- `nl-test status` validates suite loading and shows `RUN` versus cached `SKIP`,
  with matched `watch` counts. After editing, use it to check syntax and verify
  that intended watch patterns match files.
- `nl-test run` executes changed or uncached tests. `--concurrency 3` sets the
  global active-agent cap and `--context-window 25000` sets the per-agent window.
  `--only <id>` selects tests while retaining applicable meta contracts;
  `--dry-run` simulates execution, and `--no-cache` bypasses cached passes.
- `nl-test --help` shows the available commands and flags.

Example:

```sh
nl-test status
nl-test run --concurrency 3 --context-window 25000
```
