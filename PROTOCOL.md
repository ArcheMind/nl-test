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
Unknown fields anywhere in a suite are load errors.

`context` lists workspace-relative glob patterns for files the agent should
read first. Beyond that, the agent decides what to inspect; a preflight can
focus it through free-form stdout (see below).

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
  context: []

tests:
  - id: no-opencode
    title: "No OpenCode support or references"
    origin:
      date: "2026-11-27"
      ref: "https://github.com/ArcheMind/sessionman/issues/..."
      quote: "直接从代码库里全部删掉吧"
    context: []
    box: blackbox        # required (or via defaults.box): blackbox | whitebox
    isolation: readonly
    parallel_group: ""
    depends_on: []
    preflight:
      run: |
        if [ -n "$NLTEST_DIFF_FILE" ]; then grep '^+++ b/' "$NLTEST_DIFF_FILE"; fi
      if_exit_0: continue   # continue | pass | fail | skip
      if_nonzero: fail      # continue | pass | fail | skip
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

**Preflight contract**: `run` executes via `sh -c` with the workspace as cwd
(the repository root, or the isolated worktree/tempdir). Its exit code selects
an action through `if_exit_0` / `if_nonzero` (defaults `continue` / `fail`):

| Action | Result |
| --- | --- |
| `continue` | Run the agent. stdout is forwarded verbatim into the agent prompt under "Preflight Output"; any format is allowed. |
| `pass` | Test status `PASS`; no agent. |
| `fail` | Test status `FAIL`; no agent. The last 20 lines of stdout+stderr become evidence. |
| `skip` | Test status `SKIP`; no agent. |

stderr is kept as `preflight_diagnostics` in results and never enters the prompt.
If the preflight cannot be started, or the test's timeout or the run is
cancelled while it runs, the test is `ERROR`.

The preflight receives three environment variables:

| Variable | Meaning |
| --- | --- |
| `NLTEST_DIFF_FILE` | Path to a file holding `git diff` of the working tree (staged, unstaged, and untracked files, excluding `.nl-test/`) against the `--diff-base` revision. Empty on a full run (no `--diff-base`). The file is deleted when the run ends. |
| `NLTEST_STATE_IN` | Path to this test's previous state, `.nl-test/state/<sha256-hex of the test id>` under the repository root. It may not exist. |
| `NLTEST_STATE_OUT` | Path in a fresh private directory where the preflight may write new state; nl-test renames it atomically into place and never parses it. |

State persistence: after the test finishes, if its status is `PASS` or `SKIP`
and `NLTEST_STATE_OUT` exists, nl-test moves it to `NLTEST_STATE_IN`. On `FAIL`
or `ERROR` the new state is discarded and the previous state is kept, because
the input it describes was not verified and the next run must see it again. If
the preflight writes no new state, the previous state is kept. `.nl-test/`
should be git-ignored; `nl-test clean` deletes it.

`--diff-base` only supplies the diff; it never selects or skips tests. A
preflight that wants incremental runs implements that policy itself, for
example by recording the last verified revision in its state and choosing
`skip` when nothing relevant changed.

**Pure-preflight tests**: When neither action is `continue`, `spec`/`spec_file`
is optional, no AI agent is invoked, and results report `agent: "preflight"`.

## 3. Scheduling

- **One agent per test**: every test that reaches the agent runs in its own
  agent session. `judgment.runs > 1` runs that many sequential sessions.
- **`--concurrency` (default `3`)**: maximum agent sessions running at once
  across all tests. Preflights are not counted.
- **`--context-window` (default `25000`)**: a *suggested* context length. Each
  time a session's provider-measured live context usage rises from at or below
  this value to above it, nl-test sends the session one live steer suggesting it
  run `/compact`. It fires again only after usage has dropped back to or below
  the value and crosses it again. nl-test never enforces it, never retires a
  session, and never checks whether the agent complied.

## 4. Dependencies & Isolation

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
and reporting. `list` includes contracts without executing them.

Each contract runs in one agent session. Its prompt lists the governed ordinary
test definition paths as the review scope (other meta suites are excluded); the
agent decides what to read. `context` remains available for project
requirements. Contracts review definitions without running the governed
tests' preflights or business specifications; they do not recursively invoke
`nl-test`. Existing suite fields, including a contract's own preflight, retain
their normal meaning. IDs remain unique across all suites.

Copy `templates/meta.nltest.yaml` into a project's `nl-tests/meta.nltest.yaml`
and edit its criteria to express the project's rules. The starter suite has
exactly two tests: directory structure and causal chain, and the stakeholder
subject check (with positive and negative examples). It adds
no separate origin or other generic authoring requirement beyond the protocol's
existing field semantics. No meta suite means no contract gate. Keep meta suites
inside the discovery directory passed by `--dir`.

## 7. Authoring and CLI Workflow

Run commands in the project repository root; the default discovery directory
is `nl-tests/`.

- `nl-test list` lists discovered tests and validates suite loading.
- `nl-test run` executes the selected tests. `--concurrency 3` caps concurrent
  agent sessions and `--context-window 25000` sets the suggested context length.
  `--diff-base <rev>` passes the working-tree diff to preflights.
  `--only <id>` selects tests while retaining applicable meta contracts;
  `--dry-run` simulates execution without preflights or agents.
- `nl-test clean` deletes `.nl-test/` (preflight state).
- `nl-test --help` shows the available commands and flags.

Example:

```sh
nl-test list
nl-test run --concurrency 3 --context-window 25000 --diff-base origin/main
```
