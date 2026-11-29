package nltest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestPreflightOnlyFingerprintIgnoresAgentAndModel(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	suitePath := writeSuiteFile(t, repo, "suite.nltest.yaml", `
version: "1"
defaults:
  box: whitebox
  watch: ["app.go"]
tests:
  - id: pure-check
    preflight:
      run: "true"
      if_exit_0: pass
  - id: agent-check
    spec: "Check app.go"
`)
	rules, err := ParseSuiteFile(suitePath)
	if err != nil {
		t.Fatalf("ParseSuiteFile: %v", err)
	}

	cachePath := filepath.Join(repo, ".nl-test", "cache.json")
	r1, err := NewRunner(RunnerConfig{
		RepoRoot:  repo,
		CachePath: cachePath,
		Agent:     "pi",
		Model:     "model-a",
		Executor:  &spyExecutor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan1, err := r1.Plan(rules)
	if err != nil {
		t.Fatal(err)
	}

	r2, err := NewRunner(RunnerConfig{
		RepoRoot:  repo,
		CachePath: cachePath,
		Agent:     "claude",
		Model:     "model-b",
		Executor:  &spyExecutor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan2, err := r2.Plan(rules)
	if err != nil {
		t.Fatal(err)
	}

	fp1 := map[string]string{}
	fp2 := map[string]string{}
	for _, it := range plan1 {
		fp1[it.Rule.ID] = it.Fingerprint
	}
	for _, it := range plan2 {
		fp2[it.Rule.ID] = it.Fingerprint
	}

	if fp1["pure-check"] != fp2["pure-check"] {
		t.Fatalf("pure-preflight fingerprint changed across agent/model overrides: %s vs %s", fp1["pure-check"], fp2["pure-check"])
	}
	if fp1["agent-check"] == fp2["agent-check"] {
		t.Fatalf("agent rule fingerprint should differ across agent/model overrides, both were %s", fp1["agent-check"])
	}

	// Run under r1 so cache records PASS, then verify r2 gets a cache hit (SKIP) on pure-check.
	if _, err := r1.Run(context.Background(), rules[:1]); err != nil {
		t.Fatal(err)
	}
	r2Reloaded, err := NewRunner(RunnerConfig{
		RepoRoot:  repo,
		CachePath: cachePath,
		Agent:     "claude",
		Model:     "model-b",
		Executor:  &spyExecutor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	planAfter, err := r2Reloaded.Plan(rules[:1])
	if err != nil {
		t.Fatal(err)
	}
	if planAfter[0].Action != "SKIP" {
		t.Fatalf("expected cache SKIP for pure-check after agent/model override, got %s (%s)", planAfter[0].Action, planAfter[0].Reason)
	}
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
  watch: ["sample.txt"]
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
      run: "printf '[]\\n'"
      if_exit_0: continue
      if_nonzero: fail
    spec: "Evaluated by agent"
`)
	rules, err := ParseSuiteFile(suitePath)
	if err != nil {
		t.Fatalf("ParseSuiteFile: %v", err)
	}

	spy := &spyExecutor{verdict: StatusPass, summary: "agent ok"}
	cachePath := filepath.Join(repo, ".nl-test", "cache.json")
	runner, err := NewRunner(RunnerConfig{
		RepoRoot:    repo,
		CachePath:   cachePath,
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

	// Second run: 01-pure-pass should be a cache SKIP and still report Agent == "preflight".
	runner2, err := NewRunner(RunnerConfig{
		RepoRoot:  repo,
		CachePath: cachePath,
		Agent:     "claude",
		Executor:  &spyExecutor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	report2, err := runner2.Run(context.Background(), rules[:1])
	if err != nil {
		t.Fatal(err)
	}
	if len(report2.Results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(report2.Results))
	}
	if report2.Results[0].Status != StatusSkip {
		t.Fatalf("expected SKIP on cached pure-preflight rule, got %s", report2.Results[0].Status)
	}
	if report2.Results[0].Agent != "preflight" {
		t.Fatalf("cached pure-preflight SKIP agent = %q, want %q", report2.Results[0].Agent, "preflight")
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
  watch: ["x.txt"]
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
		NoCache:  true,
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

func TestPreflightContinuePathContract(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(workspace, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(workspace, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, command  string
		exit0, nonzero PreflightAction
		wantErr        bool
	}{
		{"paths and stderr", `printf '["source file.go","quote\\\".go","line\\nbreak.go","deleted.go"]'; printf 'diagnostic diff --git\\n' >&2`, PreflightContinue, PreflightFail, false},
		{"empty list", `printf '[]'`, PreflightContinue, PreflightFail, false},
		{"nonzero continue", `printf '["a.go"]'; exit 1`, PreflightPass, PreflightContinue, false},
		{"raw diff rejected", `printf 'diff --git a/a.go b/a.go'`, PreflightContinue, PreflightFail, true},
		{"empty output rejected", `true`, PreflightContinue, PreflightFail, true},
		{"null rejected", `printf 'null'`, PreflightContinue, PreflightFail, true},
		{"symlink traversal rejected", `printf '["outside/../a.go"]'`, PreflightContinue, PreflightFail, true},
		{"escape rejected", `printf '["../a.go"]'`, PreflightContinue, PreflightFail, true},
		{"absolute rejected", `printf '["/tmp/a.go"]'`, PreflightContinue, PreflightFail, true},
		{"directory rejected", `printf '["."]'`, PreflightContinue, PreflightFail, true},
		{"dangling symlink rejected", `printf '["dangling"]'`, PreflightContinue, PreflightFail, true},
		{"dangling symlink child rejected", `printf '["dangling/deleted.go"]'`, PreflightContinue, PreflightFail, true},
		{"deleted symlink escape rejected", `printf '["outside/deleted.go"]'`, PreflightContinue, PreflightFail, true},
		{"symlink escape rejected", `printf '["outside"]'`, PreflightContinue, PreflightFail, true},
		{"pass accepts logs", `printf 'CLEAN'`, PreflightPass, PreflightFail, false},
		{"fail accepts logs", `printf 'failure'; printf 'details' >&2; exit 1`, PreflightPass, PreflightFail, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, out, err := runPreflight(context.Background(), workspace, Preflight{Run: tc.command, IfExit0: tc.exit0, IfNonZero: tc.nonzero})
			if (err != nil) != tc.wantErr {
				t.Fatalf("action=%s stdout=%q stderr=%q error=%v", action, out.Stdout, out.Stderr, err)
			}
			if tc.name == "paths and stderr" {
				if len(out.Files) != 4 || out.Files[0] != "source file.go" || out.Files[1] != "quote\".go" || out.Files[2] != "line\nbreak.go" {
					t.Fatalf("special-character paths changed: %#v", out.Files)
				}
				prompt := BuildPrompt(Rule{}, workspace, nil, nil, out.Files)
				if strings.Contains(prompt, "diagnostic") || !strings.Contains(out.Stderr, "diagnostic diff --git") || strings.Contains(prompt, "diff --git") {
					t.Fatalf("stderr mixed into prompt or lost: prompt=%q stderr=%q", prompt, out.Stderr)
				}
			}
		})
	}
}

func TestPreflightReviewFilesAreComplete(t *testing.T) {
	files := make([]string, 125)
	for i := range files {
		files[i] = fmt.Sprintf("src/file-%03d.go", i)
	}
	prompt := BuildPrompt(Rule{}, t.TempDir(), files, nil, files)
	for _, path := range files {
		if !strings.Contains(prompt, `- "`+path+`"`) {
			t.Fatalf("review path omitted: %s", path)
		}
	}
}
