package nltest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runOne(t *testing.T, repo string, exec Executor, rule Rule) Result {
	t.Helper()
	runner, err := NewRunner(RunnerConfig{RepoRoot: repo, Executor: exec, ContextWindow: 300})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(context.Background(), []Rule{rule})
	if err != nil {
		t.Fatal(err)
	}
	return report.Results[0]
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func boardRule(id string) Rule {
	r := agentRule(id)
	r.Title = "Contracts run first"
	r.GoalChain = []string{"Maintainer", "Trustworthy rules", "Contracts gate tests"}
	return r
}

func TestBoardSkeletonAndRefresh(t *testing.T) {
	repo := t.TempDir()
	rule := boardRule("gate")
	path := boardPath(repo, rule.ID)
	if res := runOne(t, repo, &mockSessionExec{}, rule); res.Status != StatusPass {
		t.Fatalf("first run: %+v", res)
	}

	// Skeleton as created before the agent ran.
	run, err := beginBoard(filepath.Join(t.TempDir(), "b.md"), rule)
	if err != nil {
		t.Fatal(err)
	}
	wantSkeleton := "---\n" +
		"verdict: TODO\n" +
		"summary: \"\"\n" +
		"last_verdict: \"\"\n" +
		"preflight: {}\n" +
		"---\n" +
		boardSectionBegin + "\n" +
		"# Contracts run first\n\n" +
		"- Test: `gate`\n" +
		"- Goal chain: Maintainer → Trustworthy rules → Contracts gate tests → gate\n" +
		boardSectionEnd + "\n"
	if got := readFile(t, run.path); got != wantSkeleton {
		t.Fatalf("skeleton:\n%s\nwant:\n%s", got, wantSkeleton)
	}

	// Agent and preflight text around a stale program section survives a refresh.
	edited := "---\nverdict: PASS\nsummary: old\nlast_verdict: FAIL\npreflight: {rev: abc}\nowner: me\n---\n" +
		"intro kept\n" + boardSectionBegin + "\n# stale title\n" + boardSectionEnd + "\n\n## 待核查\n- [x] a  \n\ttrailing\n"
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen string
	exec := &mockSessionExec{onReq: func(_ context.Context, req ExecRequest) (ExecResponse, error) {
		seen = readFile(t, req.BoardPath)
		return ExecResponse{Verdict: StatusFail, Summary: "broken"}, nil
	}}
	if res := runOne(t, repo, exec, rule); res.Status != StatusFail || res.Summary != "broken" {
		t.Fatalf("second run: %+v", res)
	}
	wantSeen := "---\nverdict: TODO\nsummary: \"\"\nlast_verdict: PASS\npreflight: {rev: abc}\nowner: me\n---\n" +
		"intro kept\n" + boardSection(rule) + "\n\n## 待核查\n- [x] a  \n\ttrailing\n"
	if seen != wantSeen {
		t.Fatalf("refreshed board:\n%q\nwant:\n%q", seen, wantSeen)
	}
	if got := readFile(t, path); !strings.HasPrefix(got, "---\nverdict: FAIL\nsummary: broken\nlast_verdict: PASS\n") {
		t.Fatalf("persisted board:\n%s", got)
	}
}

func TestBoardTODONotMovedToLastVerdict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.md")
	if err := os.WriteFile(path, []byte("---\nverdict: TODO\nlast_verdict: FAIL\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := beginBoard(path, agentRule("x")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); !strings.Contains(got, "last_verdict: FAIL\n") || !strings.HasSuffix(got, "body\n") {
		t.Fatalf("TODO must not overwrite last_verdict:\n%s", got)
	}
}

func TestBoardVerdictErrorsRestoreOldBoard(t *testing.T) {
	for name, agent := range map[string]func(path string) error{
		"untouched":    func(string) error { return nil },
		"missing":      os.Remove,
		"invalid-yaml": func(p string) error { return os.WriteFile(p, []byte("---\nverdict: [PASS\n---\n"), 0o644) },
		"duplicate-key": func(p string) error {
			return os.WriteFile(p, []byte("---\nverdict: PASS\nverdict: FAIL\n---\n"), 0o644)
		},
		"no-frontmatter": func(p string) error { return os.WriteFile(p, []byte("verdict: PASS\n"), 0o644) },
		"invalid-value":  func(p string) error { return fillBoard(p, "PASSED", "") },
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			rule := agentRule("err")
			path := boardPath(repo, rule.ID)
			old := "---\nverdict: PASS\nsummary: kept\n---\nnotes\n"
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
				t.Fatal(err)
			}
			exec := &mockSessionExec{onReq: func(_ context.Context, req ExecRequest) (ExecResponse, error) {
				if err := agent(req.BoardPath); err != nil {
					t.Fatal(err)
				}
				return ExecResponse{Text: "VERDICT: PASS ```json\n{\"verdict\":\"PASS\"}\n```"}, nil
			}}
			res := runOne(t, repo, exec, rule)
			if res.Status != StatusError || !strings.Contains(res.Summary, "board") {
				t.Fatalf("final text must not be a verdict source: %+v", res)
			}
			if got := readFile(t, path); got != old {
				t.Fatalf("ERROR must restore the pre-run board, got:\n%s", got)
			}
		})
	}
}

func TestBoardErrorRemovesNewBoard(t *testing.T) {
	repo := t.TempDir()
	res := runOne(t, repo, &mockSessionExec{onReq: func(context.Context, ExecRequest) (ExecResponse, error) {
		return ExecResponse{}, nil
	}}, agentRule("fresh"))
	if res.Status != StatusError {
		t.Fatalf("unfilled board must be ERROR: %+v", res)
	}
	if _, err := os.Stat(boardPath(repo, "fresh")); !os.IsNotExist(err) {
		t.Fatalf("a board created by an ERROR run must not persist: %v", err)
	}
}

func TestBoardCorruptBeforeRunIsRecovered(t *testing.T) {
	for name, corrupt := range map[string]string{
		"invalid":  "---\n: : :\n---\nnotes\n",
		"unclosed": "---\nverdict: PASS\nnotes\n",
		"none":     "just notes\n",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			rule := agentRule("corrupt")
			path := boardPath(repo, rule.ID)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(corrupt), 0o644); err != nil {
				t.Fatal(err)
			}
			var seen string
			exec := &mockSessionExec{onReq: func(_ context.Context, req ExecRequest) (ExecResponse, error) {
				seen = readFile(t, req.BoardPath)
				return ExecResponse{Verdict: StatusPass, Summary: "ok"}, nil
			}}
			if res := runOne(t, repo, exec, rule); res.Status != StatusPass {
				t.Fatalf("corrupt board must be recovered, not ERROR: %+v", res)
			}
			want := "---\nverdict: TODO\nsummary: \"\"\nlast_verdict: \"\"\npreflight: {}\n---\n" + boardSection(rule) + "\n" + corrupt
			if seen != want {
				t.Fatalf("recovered board:\n%q\nwant:\n%q", seen, want)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("board mode = %v (err=%v), want 0644", info.Mode().Perm(), err)
			}
		})
	}
}

func TestParseBoardAcceptsCRLF(t *testing.T) {
	for _, data := range []string{
		"---\r\nverdict: FAIL\r\nsummary: crlf\r\n---\r\nbody\r\n",
		"---\r\nverdict: FAIL\r\nsummary: crlf\r\n---",
	} {
		b, err := parseBoard([]byte(data))
		if err != nil {
			t.Fatalf("%q: %v", data, err)
		}
		if v, summary, err := b.verdict(); err != nil || v != StatusFail || summary != "crlf" {
			t.Fatalf("%q: verdict=%s summary=%q err=%v", data, v, summary, err)
		}
	}
	b, _ := parseBoard([]byte("---\r\nverdict: FAIL\r\n---\r\nbody\r\n"))
	if b.body != "body\r\n" {
		t.Fatalf("CRLF body must be preserved, got %q", b.body)
	}
}

func TestRefreshSectionLeavesExactlyOneSection(t *testing.T) {
	sec := "<SEC>"
	begin, end := boardSectionBegin, boardSectionEnd
	for name, c := range map[string]struct{ body, want string }{
		"intact":        {"a\n" + begin + "\nold\n" + end + "\nb\n", "a\n<SEC>\nb\n"},
		"missing":       {"a\n", "<SEC>\na\n"},
		"end-deleted":   {begin + "\n# t\nagent text\n", "<SEC>\n# t\nagent text\n"},
		"begin-deleted": {"# t\n" + end + "\nagent\n", "<SEC>\n# t\nagent\n"},
		"duplicated":    {begin + "\nx\n" + end + "\nmid\n" + begin + "\ny\n" + end + "\ntail\n", "<SEC>\nmid\ntail\n"},
		"stale-begin":   {begin + "\nkeep\n" + begin + "\nold\n" + end + "\nz\n", "keep\n<SEC>\nz\n"},
	} {
		got := refreshSection(c.body, sec)
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
		if strings.Count(got, begin)+strings.Count(got, end) != 0 || strings.Count(got, sec) != 1 {
			t.Errorf("%s: not exactly one section: %q", name, got)
		}
	}
}

func TestBoardRunsGetCopiesAndMergedVerdict(t *testing.T) {
	repo := t.TempDir()
	rule := agentRule("multi")
	rule.Judgment.Runs = 3
	verdicts := []Status{StatusFail, StatusPass, StatusPass}
	var paths []string
	exec := &mockSessionExec{onReq: func(_ context.Context, req ExecRequest) (ExecResponse, error) {
		k := len(paths)
		paths = append(paths, req.BoardPath)
		if strings.Contains(readFile(t, req.BoardPath), "note from run") {
			t.Errorf("run %d saw another run's notes", k+1)
		}
		f, err := os.OpenFile(req.BoardPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(f, "note from run %d\n", k+1)
		f.Close()
		return ExecResponse{Verdict: verdicts[k], Summary: fmt.Sprintf("run %d", k+1)}, nil
	}}
	res := runOne(t, repo, exec, rule)
	if res.Status != StatusPass {
		t.Fatalf("majority of FAIL,PASS,PASS must be PASS: %+v", res)
	}
	if len(paths) != 3 || paths[0] == paths[1] || paths[0] == boardPath(repo, rule.ID) {
		t.Fatalf("each run needs its own board copy: %v", paths)
	}
	got := readFile(t, boardPath(repo, rule.ID))
	if !strings.HasPrefix(got, "---\nverdict: PASS\nsummary: run 1\n") || !strings.HasSuffix(got, "note from run 1\n") {
		t.Fatalf("persisted board must be run 1's copy with the merged verdict:\n%s", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(boardPath(repo, rule.ID)))
	if len(entries) != 1 {
		t.Fatalf("run copies left behind: %d entries", len(entries))
	}
}

// A compact steer landing after the verdict makes pi run another turn whose
// text replaces the final message; the board verdict must still hold.
func TestSteerAfterVerdictKeepsBoardVerdict(t *testing.T) {
	repo := t.TempDir()
	exec := &mockSessionExec{onReq: func(_ context.Context, req ExecRequest) (ExecResponse, error) {
		if err := fillBoard(req.BoardPath, StatusPass, "all good"); err != nil {
			t.Fatal(err)
		}
		req.OnLiveUsage(ContextUsage{Tokens: 500, Available: true, Source: "mock"})
		return ExecResponse{Text: "Compacted. Re-read the board; nothing left to do."}, nil
	}}
	res := runOne(t, repo, exec, agentRule("late-steer"))
	if res.Status != StatusPass || res.Summary != "all good" {
		t.Fatalf("board verdict lost after the extra turn: %+v", res)
	}
	if len(exec.steers["late-steer"]) != 1 {
		t.Fatalf("expected the steer to fire: %v", exec.steers)
	}
}

func TestPromptPointsAtBoard(t *testing.T) {
	p := BuildPrompt(ExecRequest{Rule: agentRule("p"), BoardPath: "/abs/board.md"})
	for _, want := range []string{"Board file: /abs/board.md", "re-read the board to resume", "`verdict: PASS`", "`summary`"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "```json") || strings.Contains(p, "final message") {
		t.Fatalf("prompt must not ask for a verdict in the final message:\n%s", p)
	}
}
