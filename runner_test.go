package nltest

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type spyExecutor struct {
	calls   atomic.Int32
	verdict Status
	summary string
}

func (s *spyExecutor) Execute(_ context.Context, _ ExecRequest) (ExecResponse, error) {
	s.calls.Add(1)
	v := s.verdict
	if v == "" {
		v = StatusPass
	}
	return ExecResponse{
		Verdict: v,
		Summary: s.summary,
	}, nil
}

func writeSuiteFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write suite %s: %v", path, err)
	}
	return path
}

func TestIsPreflightOnlyAndParseSuiteFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("pure preflight allows empty spec", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "pure.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: pure-default-fail
    preflight:
      run: "true"
      if_exit_0: pass
  - id: pure-inverted
    preflight:
      run: "false"
      if_exit_0: fail
      if_nonzero: pass
`)
		rules, err := ParseSuiteFile(p)
		if err != nil {
			t.Fatalf("ParseSuiteFile failed: %v", err)
		}
		if len(rules) != 2 {
			t.Fatalf("got %d rules, want 2", len(rules))
		}
		for _, r := range rules {
			if !r.IsPreflightOnly() {
				t.Errorf("rule %q: IsPreflightOnly() = false, want true", r.ID)
			}
			if r.Body != "" {
				t.Errorf("rule %q: Body = %q, want empty", r.ID, r.Body)
			}
		}
	})

	t.Run("hybrid if_exit_0 continue requires spec", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "hybrid-exit0.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: hybrid-exit0
    preflight:
      run: "true"
      if_exit_0: continue
      if_nonzero: pass
`)
		if _, err := ParseSuiteFile(p); err == nil {
			t.Fatal("expected error for hybrid if_exit_0=continue rule without spec")
		}
	})

	t.Run("hybrid if_nonzero continue requires spec", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "hybrid-nonzero.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: hybrid-nonzero
    preflight:
      run: "true"
      if_exit_0: pass
      if_nonzero: continue
`)
		if _, err := ParseSuiteFile(p); err == nil {
			t.Fatal("expected error for hybrid if_nonzero=continue rule without spec")
		}
	})

	t.Run("scalar preflight requires spec", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "scalar.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: scalar-preflight
    preflight: "true"
`)
		if _, err := ParseSuiteFile(p); err == nil {
			t.Fatal("expected error for scalar preflight rule without spec")
		}
	})

	t.Run("hybrid with spec parses and is not preflight-only", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "hybrid-valid.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: hybrid-valid
    preflight:
      run: "true"
      if_exit_0: continue
      if_nonzero: fail
    spec: "Verify behavior."
`)
		rules, err := ParseSuiteFile(p)
		if err != nil {
			t.Fatalf("ParseSuiteFile failed: %v", err)
		}
		if rules[0].IsPreflightOnly() {
			t.Fatal("hybrid rule reported IsPreflightOnly() = true, want false")
		}
	})

	t.Run("rule without preflight requires spec", func(t *testing.T) {
		p := writeSuiteFile(t, dir, "no-preflight.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: missing-spec
`)
		if _, err := ParseSuiteFile(p); err == nil {
			t.Fatal("expected error for rule without preflight or spec")
		}
	})
}

func TestPreflightAgentReporting(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	suitePath := writeSuiteFile(t, repo, "suite.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: 01-pure-pass
    preflight:
      run: "true"
      if_exit_0: pass
  - id: 02-pure-fail
    preflight:
      run: "exit 1"
      if_exit_0: pass
  - id: 03-pure-dep-skip
    depends_on: ["02-pure-fail"]
    preflight:
      run: "true"
      if_exit_0: pass
  - id: 04-hybrid-short-pass
    preflight:
      run: "exit 1"
      if_exit_0: continue
      if_nonzero: pass
    spec: "Only needed on exit 0"
  - id: 05-hybrid-short-fail
    preflight:
      run: "exit 1"
      if_exit_0: continue
      if_nonzero: fail
    spec: "Only needed on exit 0"
  - id: 06-hybrid-continue
    preflight:
      run: "echo free-form notes"
      if_exit_0: continue
      if_nonzero: fail
    spec: "Evaluated by agent"
`)
	rules, err := ParseSuiteFile(suitePath)
	if err != nil {
		t.Fatalf("ParseSuiteFile: %v", err)
	}

	spy := &spyExecutor{verdict: StatusPass, summary: "agent ok"}
	runner, err := NewRunner(RunnerConfig{
		RepoRoot:    repo,
		Agent:       "claude",
		Executor:    spy,
		Concurrency: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := runner.Run(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}

	if got := spy.calls.Load(); got != 1 {
		t.Fatalf("expected executor to be invoked once (for 06-hybrid-continue), got %d", got)
	}

	byID := make(map[string]Result, len(report.Results))
	for _, res := range report.Results {
		byID[res.RuleID] = res
	}

	want := map[string]struct {
		status Status
		agent  string
	}{
		"01-pure-pass":         {StatusPass, "preflight"},
		"02-pure-fail":         {StatusFail, "preflight"},
		"03-pure-dep-skip":     {StatusSkip, "preflight"},
		"04-hybrid-short-pass": {StatusPass, "preflight"},
		"05-hybrid-short-fail": {StatusFail, "preflight"},
		"06-hybrid-continue":   {StatusPass, "claude"},
	}
	for id, exp := range want {
		res, ok := byID[id]
		if !ok {
			t.Fatalf("missing result for %s", id)
		}
		if res.Status != exp.status {
			t.Errorf("%s: status = %s, want %s", id, res.Status, exp.status)
		}
		if res.Agent != exp.agent {
			t.Errorf("%s: agent = %q, want %q", id, res.Agent, exp.agent)
		}
	}

}

func TestPreflightFailEvidenceTail20Lines(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	suitePath := writeSuiteFile(t, repo, "tail.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: tail-fail
    preflight:
      run: 'i=1; while [ "$i" -le 30 ]; do echo "line $i"; i=$((i+1)); done; echo ""; echo ""; exit 1'
      if_exit_0: pass
`)
	rules, err := ParseSuiteFile(suitePath)
	if err != nil {
		t.Fatalf("ParseSuiteFile: %v", err)
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot: repo,
		Executor: &spyExecutor{},
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := runner.Run(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(report.Results))
	}
	res := report.Results[0]
	if res.Status != StatusFail {
		t.Fatalf("status = %s, want FAIL", res.Status)
	}
	if len(res.Evidence) != 20 {
		t.Fatalf("len(Evidence) = %d, want 20; got %v", len(res.Evidence), res.Evidence)
	}
	for idx := 0; idx < 20; idx++ {
		want := fmt.Sprintf("line %d", idx+11)
		if res.Evidence[idx] != want {
			t.Errorf("Evidence[%d] = %q, want %q", idx, res.Evidence[idx], want)
		}
	}

	// Direct unit check on tailLines edge cases.
	if got := tailLines("  \n\n\t\r\n", 20); got != nil {
		t.Errorf("tailLines(blank) = %v, want nil", got)
	}
	got := tailLines("\n  a  \r\n  b\t\r\n\n", 20)
	if len(got) != 2 || got[0] != "  a" || got[1] != "  b" {
		t.Errorf("tailLines trimming got %q, want [\"  a\" \"  b\"]", strings.Join(got, "|"))
	}
}

type promptExecutor struct {
	mu       sync.Mutex
	prompts  map[string]string
	verdicts map[string]Status
}

func (e *promptExecutor) Execute(_ context.Context, req ExecRequest) (ExecResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.prompts == nil {
		e.prompts = map[string]string{}
	}
	e.prompts[req.Rule.ID] = req.Prompt
	v := e.verdicts[req.Rule.ID]
	if v == "" {
		v = StatusPass
	}
	return ExecResponse{Verdict: v, Summary: "agent"}, nil
}

func preflightRule(id, run string, exit0, nonzero PreflightAction) Rule {
	return Rule{ID: id, Title: id, Box: BoxWhite, Isolation: IsolationReadOnly, Body: "check",
		Judgment:  Judgment{Mode: JudgmentBoolean, Runs: 1},
		Preflight: &Preflight{Run: run, IfExit0: exit0, IfNonZero: nonzero}}
}

func TestPreflightEnvSkipStdoutAndState(t *testing.T) {
	repo := t.TempDir()
	stateDir := filepath.Join(repo, ".nl-test", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	statePath := func(id string) string { return (&Runner{cfg: RunnerConfig{RepoRoot: repo}}).statePaths(id).in }
	for id, content := range map[string]string{"fwd": "v1", "agent-fail": "old", "pre-fail": "old"} {
		if err := os.WriteFile(statePath(id), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeState := `printf '%s' "$NEW" > "$NLTEST_STATE_OUT"`
	rules := []Rule{
		preflightRule("fwd", `printf 'diff=[%s]\nin=%s\nprev=' "$NLTEST_DIFF_FILE" "$NLTEST_STATE_IN"; cat "$NLTEST_STATE_IN"; echo; NEW=v2; `+writeState, PreflightContinue, PreflightFail),
		preflightRule("skip", `NEW=s; `+writeState+`; echo nothing to review; exit 3`, PreflightContinue, PreflightSkip),
		preflightRule("agent-fail", `NEW=new; `+writeState, PreflightContinue, PreflightFail),
		preflightRule("pre-fail", `NEW=new; `+writeState+`; exit 1`, PreflightContinue, PreflightFail),
	}
	exec := &promptExecutor{verdicts: map[string]Status{"agent-fail": StatusFail}}
	runner, err := NewRunner(RunnerConfig{RepoRoot: repo, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(context.Background(), rules)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Result{}
	for _, res := range report.Results {
		byID[res.RuleID] = res
	}
	if byID["fwd"].Status != StatusPass || byID["skip"].Status != StatusSkip || byID["agent-fail"].Status != StatusFail || byID["pre-fail"].Status != StatusFail {
		t.Fatalf("unexpected statuses: %+v", report.Results)
	}
	if byID["skip"].Agent != "preflight" || byID["skip"].SkipReason == "" {
		t.Fatalf("skip result: %+v", byID["skip"])
	}
	if _, ok := exec.prompts["skip"]; ok {
		t.Fatal("skip action must not invoke an agent")
	}

	prompt := exec.prompts["fwd"]
	wantOut := "diff=[]\nin=" + statePath("fwd") + "\nprev=v1\n"
	if !strings.Contains(prompt, "## Preflight Output") || !strings.Contains(prompt, wantOut) {
		t.Fatalf("preflight stdout not forwarded verbatim; prompt:\n%s", prompt)
	}

	for id, want := range map[string]string{"fwd": "v2", "skip": "s", "agent-fail": "old", "pre-fail": "old"} {
		got, err := os.ReadFile(statePath(id))
		if err != nil || string(got) != want {
			t.Errorf("state %s = %q (err=%v), want %q", id, got, err, want)
		}
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 4 {
		t.Errorf("NLTEST_STATE_OUT dirs left behind: %d entries", len(entries))
	}
}

func TestDiffBaseSuppliesDiffFile(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := osexec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "新.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pathLog := filepath.Join(t.TempDir(), "diff-path")
	check := fmt.Sprintf(`echo "$NLTEST_DIFF_FILE" > %q; grep -q '^+changed' "$NLTEST_DIFF_FILE" && grep -q '^+untracked' "$NLTEST_DIFF_FILE"`, pathLog)
	rules := []Rule{preflightRule("diff", check, PreflightPass, PreflightFail)}

	runner, err := NewRunner(RunnerConfig{RepoRoot: repo, Executor: &spyExecutor{}, DiffBase: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(context.Background(), rules)
	if err != nil || !report.Success() {
		t.Fatalf("diff file missing tracked or untracked changes: err=%v report=%+v", err, report)
	}
	diffPath, _ := os.ReadFile(pathLog)
	if p := strings.TrimSpace(string(diffPath)); p == "" {
		t.Fatal("NLTEST_DIFF_FILE was empty with --diff-base")
	} else if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("diff file not cleaned up: %s", p)
	}

	full, err := NewRunner(RunnerConfig{RepoRoot: repo, Executor: &spyExecutor{}})
	if err != nil {
		t.Fatal(err)
	}
	report, err = full.Run(context.Background(), []Rule{preflightRule("full", `[ -z "$NLTEST_DIFF_FILE" ]`, PreflightPass, PreflightFail)})
	if err != nil || !report.Success() {
		t.Fatalf("full run must leave NLTEST_DIFF_FILE empty: err=%v report=%+v", err, report)
	}
}

func TestPreflightActionValidation(t *testing.T) {
	dir := t.TempDir()
	skipOnly := writeSuiteFile(t, dir, "skip.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: skip-only
    preflight:
      run: "true"
      if_exit_0: skip
`)
	rules, err := ParseSuiteFile(skipOnly)
	if err != nil || !rules[0].IsPreflightOnly() {
		t.Fatalf("skip/fail preflight must be preflight-only: err=%v", err)
	}
	bad := writeSuiteFile(t, dir, "bad.nltest.yaml", `
version: "1"
defaults:
  box: blackbox
tests:
  - id: bad
    spec: "x"
    preflight:
      run: "true"
      if_exit_0: skp
`)
	if _, err := ParseSuiteFile(bad); err == nil {
		t.Fatal("expected error for unknown preflight action")
	}
}

func TestStatePathsAreDistinctPerID(t *testing.T) {
	repo := t.TempDir()
	ids := []string{"a/b", "a-b", "foo", "foo.next", "..", "."}
	var rules []Rule
	for i, id := range ids {
		rules = append(rules, preflightRule(id, fmt.Sprintf(`cat "$NLTEST_STATE_IN" 2>/dev/null; printf '%d' > "$NLTEST_STATE_OUT"`, i), PreflightPass, PreflightFail))
	}
	runner, err := NewRunner(RunnerConfig{RepoRoot: repo, Executor: &spyExecutor{}})
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		report, err := runner.Run(context.Background(), rules)
		if err != nil || !report.Success() {
			t.Fatalf("round %d: err=%v report=%+v", round, err, report)
		}
	}
	stateDir := filepath.Join(repo, ".nl-test", "state")
	for i, id := range ids {
		path := runner.statePaths(id).in
		if filepath.Dir(path) != stateDir {
			t.Fatalf("state for %q escaped the state dir: %s", id, path)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != fmt.Sprint(i) {
			t.Errorf("state for %q = %q (err=%v), want %d", id, got, err, i)
		}
	}
	entries, _ := os.ReadDir(stateDir)
	if len(entries) != len(ids) {
		t.Fatalf("expected %d state files and no leftover out dirs, got %d", len(ids), len(entries))
	}
}

func TestSuiteRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"top":       "version: \"1\"\ndefaults:\n  box: blackbox\n  watch: [\"**\"]\ntests:\n  - id: x\n    spec: s\n",
		"rule":      "version: \"1\"\ndefaults:\n  box: blackbox\ntests:\n  - id: x\n    ignore: [a]\n    spec: s\n",
		"preflight": "version: \"1\"\ndefaults:\n  box: blackbox\ntests:\n  - id: x\n    spec: s\n    preflight:\n      run: \"true\"\n      if_exit0: pass\n",
		"origin":    "version: \"1\"\ndefaults:\n  box: blackbox\ntests:\n  - id: x\n    spec: s\n    origin:\n      quot: q\n",
	} {
		p := writeSuiteFile(t, dir, name+".nltest.yaml", body)
		if _, err := ParseSuiteFile(p); err == nil {
			t.Errorf("%s: expected unknown-field error", name)
		}
	}
}
