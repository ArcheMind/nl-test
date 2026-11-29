package nltest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type contractExecutor struct {
	verdict Status
	calls   []string
	cancel  context.CancelFunc
}

func (e *contractExecutor) Execute(_ context.Context, req ExecRequest) (ExecResponse, error) {
	e.calls = append(e.calls, req.Rule.ID)
	if req.Rule.Meta {
		if e.cancel != nil {
			e.cancel()
		}
		if !strings.Contains(req.Prompt, "Do NOT execute their business specifications") {
			return ExecResponse{}, fmt.Errorf("missing definition-only instruction")
		}
		if e.verdict == StatusError {
			return ExecResponse{}, fmt.Errorf("contract unavailable")
		}
		return ExecResponse{Verdict: e.verdict}, nil
	}
	return ExecResponse{Verdict: StatusPass}, nil
}
func contractFixture(t *testing.T) (string, string, []Rule) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "nl-tests")
	if err := os.MkdirAll(filepath.Join(dir, "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	suite := func(id string) string {
		return fmt.Sprintf("version: \"1\"\ndefaults:\n  box: whitebox\ntests:\n  - id: %s\n    watch: [\"nl-tests/**/*.yaml\"]\n    spec: Verify the observable project contract.\n", id)
	}
	writeSuiteFile(t, dir, "meta.nltest.yaml", suite("root-meta"))
	writeSuiteFile(t, filepath.Join(dir, "nested"), "meta.nltest.yaml", suite("nested-meta"))
	writeSuiteFile(t, dir, "root.yaml", suite("root-test"))
	writeSuiteFile(t, filepath.Join(dir, "nested"), "child.yaml", suite("child-test"))
	rules, err := LoadRules(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root, dir, rules
}
func TestProjectContractScopeAndSelection(t *testing.T) {
	root, _, rules := contractFixture(t)
	exec := &contractExecutor{verdict: StatusPass}
	runner, err := NewRunner(RunnerConfig{RepoRoot: root, Executor: exec, NoCache: true, Only: map[string]bool{"child-test": true}, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		if rule.Meta {
			want := 2
			if rule.ID == "nested-meta" {
				want = 1
			}
			if len(rule.MetaFiles) != want {
				t.Fatalf("scope %s: %v", rule.ID, rule.MetaFiles)
			}
		}
	}
	report, err := runner.Run(context.Background(), rules)
	if err != nil || !report.Success() || report.Total != 3 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if len(exec.calls) != 3 || exec.calls[2] != "child-test" {
		t.Fatalf("execution order %v", exec.calls)
	}
}
func TestProjectContractFailureBlocksBusiness(t *testing.T) {
	for _, verdict := range []Status{StatusFail, StatusError} {
		t.Run(string(verdict), func(t *testing.T) {
			root, _, rules := contractFixture(t)
			exec := &contractExecutor{verdict: verdict}
			runner, _ := NewRunner(RunnerConfig{RepoRoot: root, Executor: exec, NoCache: true, Concurrency: 1})
			report, err := runner.Run(context.Background(), rules)
			if err != nil || report.Success() || report.Skipped != 2 {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			for _, id := range exec.calls {
				if strings.HasSuffix(id, "test") {
					t.Fatalf("business executed: %v", exec.calls)
				}
			}
		})
	}
}
func TestProjectContractCacheTracksDefinitions(t *testing.T) {
	root, dir, rules := contractFixture(t)
	exec := &contractExecutor{verdict: StatusPass}
	runner, _ := NewRunner(RunnerConfig{RepoRoot: root, Executor: exec, Concurrency: 1})
	if report, err := runner.Run(context.Background(), rules); err != nil || !report.Success() {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	check := func(want string) {
		t.Helper()
		loaded, err := LoadRules(dir)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := runner.Plan(loaded)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range plan {
			if item.Rule.ID == "root-meta" && item.Action != want {
				t.Fatalf("root contract action=%s want=%s", item.Action, want)
			}
		}
	}
	check("SKIP")
	path := filepath.Join(dir, "root.yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(content, []byte("# changed definition\n")...), 0644); err != nil {
		t.Fatal(err)
	}
	check("RUN")
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	check("SKIP")
	writeSuiteFile(t, dir, "extra.yaml", strings.ReplaceAll(string(content), "root-test", "extra-test"))
	check("RUN")
	if err := os.Remove(filepath.Join(dir, "extra.yaml")); err != nil {
		t.Fatal(err)
	}
	check("SKIP")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("RUN")
}

func TestCancelledProjectContractRunBlocksBusiness(t *testing.T) {
	root, _, rules := contractFixture(t)
	exec := &contractExecutor{verdict: StatusPass}
	runner, _ := NewRunner(RunnerConfig{RepoRoot: root, Executor: exec, Concurrency: 1})
	if _, err := runner.Run(context.Background(), rules); err != nil {
		t.Fatal(err)
	}
	exec.calls = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := runner.Run(ctx, rules)
	if err != nil || report.Success() || report.Errors != 1 || report.Skipped != 3 || len(exec.calls) != 0 {
		t.Fatalf("report=%+v err=%v calls=%v", report, err, exec.calls)
	}
}

func TestActiveContractCancellationBlocksBusiness(t *testing.T) {
	root, _, rules := contractFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exec := &contractExecutor{verdict: StatusPass, cancel: cancel}
	runner, _ := NewRunner(RunnerConfig{RepoRoot: root, Executor: exec, NoCache: true, Concurrency: 1})
	report, err := runner.Run(ctx, rules)
	if err != nil || report.Success() || report.Errors == 0 || report.Skipped != 2 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	for _, id := range exec.calls {
		if strings.HasSuffix(id, "test") {
			t.Fatalf("business executed: %v", exec.calls)
		}
	}
}
