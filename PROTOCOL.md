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
focus it by writing to the test's board (see below).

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
        if [ -n "$NLTEST_DIFF_FILE" ]; then
          { echo '## 待核查'; grep '^+++ b/' "$NLTEST_DIFF_FILE" | sed 's|^+++ b/|- [ ] |'; } >> "$NLTEST_BOARD_FILE"
        fi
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

**Board**: every test has one board file,
`.nl-test/board/<sha256-hex of the test id>.md` under the repository root,
persisted across runs. It is the test's result, the preflight's state, and the
channel from the preflight to the agent. It is Markdown with YAML front matter:

```markdown
---
verdict: TODO        # nl-test sets TODO before each run; the agent sets PASS | FAIL
summary: ""          # one line, set by the agent
last_verdict: PASS   # the previous run's verdict, moved here by nl-test
preflight: {}        # free map owned by the preflight
---
<!-- nl-test:begin (program-owned, rewritten every run) -->
# <title>

- Test: `<id>`
- Goal chain: <Stakeholder> → <Interest> → <Expectation> → <id>
<!-- nl-test:end -->
```

nl-test owns only `verdict`, `summary`, `last_verdict` and the delimited
section; other front matter keys and every other byte of the body are
preserved. Each run:

1. nl-test creates the skeleton, or refreshes its section, moves `verdict` to
   `last_verdict` (unless it is `TODO`), and sets `verdict: TODO`,
   `summary: ""`. Writes are atomic.
2. The preflight runs and may edit the board in place, for example a
   `## 待核查` checklist in the body or its state under `preflight`.
3. On `continue`, the agent gets the board's absolute path, uses it as its
   working record (re-reading it after a context compaction), and sets
   `verdict` and `summary` before finishing. In `worktree`/`tempdir` isolation
   the path still points at the repository root's board.
4. The verdict is read only from the board. A missing board, invalid front
   matter, a `TODO` verdict, or any value other than `PASS`/`FAIL` is `ERROR`.
   The agent's final message is never parsed.
5. When the preflight decides the outcome, nl-test records it as
   `verdict: PASS | FAIL | SKIP`.
6. The board is kept on every outcome except `ERROR`, which restores the
   pre-run board (or removes a board the run created).

With `judgment.runs > 1`, each run works on its own copy of the board after the
preflight; the first copy is persisted with the merged verdict. A board whose
front matter is invalid or unclosed before the run is recovered: its entire old
content becomes body text under a fresh front matter, and the run continues.
Invalid front matter after the agent's run is still `ERROR`. `.nl-test/` should be git-ignored;
`nl-test clean` deletes it.

**Preflight contract**: `run` executes via `sh -c` with the workspace as cwd
(the repository root, or the isolated worktree/tempdir). Its exit code selects
an action through `if_exit_0` / `if_nonzero` (defaults `continue` / `fail`):

| Action | Result |
| --- | --- |
| `continue` | Run the agent. |
| `pass` | Test status `PASS`; no agent. |
| `fail` | Test status `FAIL`; no agent. The last 20 lines of stdout+stderr become evidence. |
| `skip` | Test status `SKIP`; no agent. |

stdout and stderr are diagnostics only and never enter the prompt; stderr is
kept as `preflight_diagnostics` in results. If the preflight cannot be started,
or the test's timeout or the run is cancelled while it runs, the test is
`ERROR`.

The preflight receives two environment variables:

| Variable | Meaning |
| --- | --- |
| `NLTEST_DIFF_FILE` | Path to a file holding `git diff` of the working tree (staged, unstaged, and untracked files, excluding `.nl-test/`) against the `--diff-base` revision. Empty on a full run (no `--diff-base`). The file is deleted when the run ends. |
| `NLTEST_BOARD_FILE` | Absolute path to this test's board, already refreshed for this run. |

`--diff-base` only supplies the diff; it never selects or skips tests. A
preflight that wants incremental runs implements that policy itself, for
example by recording the last verified revision under `preflight` in the board
and choosing `skip` when nothing relevant changed and `last_verdict` is `PASS`.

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
  run `/compact` and pointing at its board, where its progress is kept. It fires again only after usage has dropped back to or below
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

- **`boolean` mode**: Agent sets the board's `verdict` to `PASS` or `FAIL`, keeping verifiable evidence (`file:line` or command output) in the board body.
- **`rubric` mode**: Agent records each criterion's score (`0-100`) and the weighted score in the board body, and sets `verdict: PASS` iff the weighted score `>= min_score`. nl-test reads only the verdict; scores are not reported.
- When `runs > 1`, `nl-test` executes `runs` independent attempts and aggregates their verdicts: `median` and `majority` take the majority verdict; `all` requires every attempt to pass.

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
- `nl-test clean` deletes `.nl-test/` (all boards).
- `nl-test --help` shows the available commands and flags.

Example:

```sh
nl-test list
nl-test run --concurrency 3 --context-window 25000 --diff-base origin/main
```
