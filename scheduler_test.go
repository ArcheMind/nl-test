package nltest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildFilePackagesAndOversizeSlicing(t *testing.T) {
	dir := t.TempDir()
	// ContextWindow = 300 -> 2/3 budget = 200 tokens (1 byte = 1 token conservative bound).
	small1 := strings.Repeat("a\n", 75) // 150 bytes -> 150 tokens
	small2 := strings.Repeat("b\n", 75) // 150 bytes -> 150 tokens
	small3 := strings.Repeat("c\n", 75) // 150 bytes -> 150 tokens
	// Oversize file: 450 bytes -> 450 tokens (> 200 budget), 45 lines of 10 bytes each.
	oversize := strings.Repeat("012345678\n", 45)

	for name, content := range map[string]string{
		"a.go": small1,
		"b.go": small2,
		"c.go": small3,
		"d.go": oversize,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	pkgs, err := BuildFilePackages(dir, []string{"a.go", "b.go", "c.go", "d.go"}, 300)
	if err != nil {
		t.Fatalf("BuildFilePackages failed: %v", err)
	}
	budget := PackageBudget(300)
	if budget != 200 {
		t.Fatalf("got budget %d, want 200", budget)
	}
	if len(pkgs) < 6 {
		t.Fatalf("expected >= 6 packages, got %d", len(pkgs))
	}

	var dSlices []FileSlice
	for _, p := range pkgs {
		if p.EstimatedContentTokens > budget {
			t.Fatalf("package %d exceeds budget: %d > %d", p.Index, p.EstimatedContentTokens, budget)
		}
		for _, sl := range p.Slices {
			if sl.Path == "d.go" {
				dSlices = append(dSlices, sl)
			}
		}
	}
	if len(dSlices) < 3 {
		t.Fatalf("expected oversize d.go to be split into >= 3 segments, got %d", len(dSlices))
	}
	if dSlices[0].StartLine != 1 || dSlices[len(dSlices)-1].EndLine != 45 {
		t.Fatalf("unexpected d.go line coverage: %+v", dSlices)
	}
}

func TestBuildFilePackagesOversizeSingleLineError(t *testing.T) {
	dir := t.TempDir()
	// Single line of 250 bytes -> 250 tokens > budget 200.
	if err := os.WriteFile(filepath.Join(dir, "minified.js"), []byte(strings.Repeat("x", 250)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := BuildFilePackages(dir, []string{"minified.js"}, 300)
	if err == nil || !strings.Contains(err.Error(), "oversize line") {
		t.Fatalf("expected explicit oversize line error, got %v", err)
	}
}

type mockSteerable struct {
	mu     sync.Mutex
	steers []string
}

func (m *mockSteerable) Steer(_ context.Context, msg string) SteerResult {
	m.mu.Lock()
	m.steers = append(m.steers, msg)
	m.mu.Unlock()
	return SteerResult{Delivered: true, Disposition: "steered"}
}

type mockSchedulerExec struct {
	mu           sync.Mutex
	active       int
	maxActive    int
	seq          atomic.Int64
	reqs         []ExecRequest
	order        []string
	steersByRule map[string][]string
	holdCh       chan struct{}
	onReq        func(req ExecRequest, sess *mockSteerable) (ExecResponse, error)
}

func (m *mockSchedulerExec) Execute(ctx context.Context, req ExecRequest) (ExecResponse, error) {
	return m.ExecuteWithSession(ctx, req, nil)
}

func (m *mockSchedulerExec) ExecuteWithSession(ctx context.Context, req ExecRequest, onStart func(SteerableSession)) (ExecResponse, error) {
	m.mu.Lock()
	m.active++
	if m.active > m.maxActive {
		m.maxActive = m.active
	}
	m.reqs = append(m.reqs, req)
	m.order = append(m.order, fmt.Sprintf("%s#p%d", req.Rule.ID, req.Package.Index+1))
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
	}()

	sess := &mockSteerable{}
	if onStart != nil {
		onStart(sess)
	}

	if m.holdCh != nil {
		select {
		case <-m.holdCh:
		case <-ctx.Done():
			if m.onReq != nil {
				return m.onReq(req, sess)
			}
			return ExecResponse{Verdict: StatusError, Summary: ctx.Err().Error()}, ctx.Err()
		}
	}

	var resp ExecResponse
	var err error
	if m.onReq != nil {
		resp, err = m.onReq(req, sess)
	} else {
		id := fmt.Sprintf("sess-%d", m.seq.Add(1))
		resp = ExecResponse{
			Verdict:   StatusPass,
			Summary:   "ok",
			SessionID: id,
			Usage:     ContextUsage{Tokens: 100, Available: true, Source: "mock.usage"},
		}
	}

	sess.mu.Lock()
	if len(sess.steers) > 0 {
		m.mu.Lock()
		if m.steersByRule == nil {
			m.steersByRule = make(map[string][]string)
		}
		m.steersByRule[req.Rule.ID] = append(m.steersByRule[req.Rule.ID], sess.steers...)
		m.mu.Unlock()
	}
	sess.mu.Unlock()
	return resp, err
}

func TestSchedulerGlobalCapFairnessAndSteer(t *testing.T) {
	dir := t.TempDir()
	// 4 files of 150 bytes each -> 4 packages at window=300 (budget=200).
	for i := 1; i <= 4; i++ {
		name := fmt.Sprintf("f%d.go", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("x\n", 75)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "small.go"), []byte("package small\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &mockSchedulerExec{
		holdCh: make(chan struct{}),
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		close(exec.holdCh)
	}()

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   3,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rules := []Rule{
		{ID: "large-rule", Title: "Large", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"f*.go"}, Body: "check"},
		{ID: "small-rule", Title: "Small", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"small.go"}, Body: "check"},
	}

	report, err := runner.Run(context.Background(), rules)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !report.Success() {
		t.Fatalf("expected report success, got %+v", report)
	}
	if exec.maxActive != 3 {
		t.Fatalf("expected exact global active-agent cap 3 overlap, got maxActive=%d", exec.maxActive)
	}
	// Fairness: both large-rule#p1 and small-rule#p1 must appear in first 3 initial assignments.
	first3 := strings.Join(exec.order[:3], ",")
	if !strings.Contains(first3, "small-rule#p1") || !strings.Contains(first3, "large-rule#p1") {
		t.Fatalf("expected fairness prioritizing small-rule in initial 3 slots, got order=%v", exec.order)
	}
	// Spare 3rd slot was used by large-rule#p2, which steered active large-rule#p1.
	if len(exec.steersByRule["large-rule"]) == 0 {
		t.Fatalf("expected English steers sent to other active same-test workers")
	}
	for _, st := range exec.steersByRule["large-rule"] {
		if !strings.Contains(st, "claimed") || !strings.Contains(st, ".go") {
			t.Fatalf("unexpected steer message: %q", st)
		}
	}
}

func TestSchedulerSameParallelGroupNoDeadlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "g1.go"), []byte("package g1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "g2.go"), []byte("package g2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &mockSchedulerExec{}
	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   3,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	report, err := runner.Run(ctx, []Rule{
		{ID: "grp-1", Title: "G1", Box: BoxWhite, Isolation: IsolationReadOnly, ParallelGroup: "db", Watch: []string{"g1.go"}, Body: "check"},
		{ID: "grp-2", Title: "G2", Box: BoxWhite, Isolation: IsolationReadOnly, ParallelGroup: "db", Watch: []string{"g2.go"}, Body: "check"},
	})
	if err != nil || !report.Success() {
		t.Fatalf("same parallel_group deadlocked or failed: err=%v report=%+v", err, report)
	}
	if exec.maxActive != 1 {
		t.Fatalf("expected same parallel_group serialized (maxActive=1), got %d", exec.maxActive)
	}

	// Verify pure-preflight rules in the same parallel_group also serialize without overlap.
	lockFile := filepath.Join(dir, "preflight.lock")
	pfScript := fmt.Sprintf("if [ -f %q ]; then echo OVERLAP >&2; exit 1; fi; touch %q; sleep 0.05; rm -f %q", lockFile, lockFile, lockFile)
	pfReport, err := runner.Run(ctx, []Rule{
		{ID: "pf-grp-1", Title: "PF1", Box: BoxBlack, Isolation: IsolationReadOnly, ParallelGroup: "pf", Preflight: &Preflight{Run: pfScript, IfExit0: PreflightPass}},
		{ID: "pf-grp-2", Title: "PF2", Box: BoxBlack, Isolation: IsolationReadOnly, ParallelGroup: "pf", Preflight: &Preflight{Run: pfScript, IfExit0: PreflightPass}},
	})
	if err != nil || !pfReport.Success() {
		t.Fatalf("same parallel_group pure-preflight overlapped or failed: err=%v report=%+v", err, pfReport)
	}
}

func TestSchedulerCancelThenReturnPassIsError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "t.go"), []byte("package t\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &mockSchedulerExec{
		holdCh: make(chan struct{}),
		onReq: func(_ ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			// Simulate an executor that ignores cancellation and returns PASS late.
			return ExecResponse{Verdict: StatusPass, Summary: "late pass"}, nil
		},
	}
	cachePath := filepath.Join(dir, ".nl-test", "cache.json")
	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		CachePath:     cachePath,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		Timeout:       50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(context.Background(), []Rule{
		{ID: "late-pass", Title: "LatePass", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"t.go"}, Body: "check"},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if report.Success() || report.Errors != 1 || report.Passed != 0 {
		t.Fatalf("expected ERROR and no PASS when ruleCtx timed out before late PASS, got %+v", report)
	}
	if _, ok := runner.cache.Hit("late-pass", report.Results[0].Fingerprint); ok {
		t.Fatal("timed-out rule must never be cached")
	}
}

func TestSchedulerAffinityAndRotationWithHandoff(t *testing.T) {
	dir := t.TempDir()
	// 3 files, each 150 bytes -> 3 packages at window=300 (budget=200).
	for _, name := range []string{"p1.go", "p2.go", "p3.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("y\n", 75)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var turn int
	exec := &mockSchedulerExec{
		onReq: func(req ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			turn++
			switch turn {
			case 1:
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "pkg1 ok",
					SessionID: "native-gen1",
					Usage:     ContextUsage{Tokens: 150, Available: true, Source: "mock.usage"},
				}, nil
			case 2:
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "pkg2 ok",
					SessionID: "native-gen1",
					Usage:     ContextUsage{Tokens: 350, Available: true, Source: "mock.usage"},
				}, nil
			default:
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "pkg3 ok",
					SessionID: "native-gen2",
					Usage:     ContextUsage{Tokens: 120, Available: true, Source: "mock.usage"},
				}, nil
			}
		},
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := runner.Run(context.Background(), []Rule{
		{ID: "rotate-rule", Title: "Rotate", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"p*.go"}, Body: "check"},
	})
	if err != nil || !report.Success() {
		t.Fatalf("Run failed: err=%v report=%+v", err, report)
	}
	if len(exec.reqs) != 3 {
		t.Fatalf("expected 3 package turns, got %d", len(exec.reqs))
	}
	if exec.reqs[1].SessionID != "native-gen1" || exec.reqs[1].Generation != 1 {
		t.Fatalf("expected turn 2 to reuse native-gen1 gen 1, got session=%q gen=%d", exec.reqs[1].SessionID, exec.reqs[1].Generation)
	}
	if exec.reqs[2].SessionID != "" || exec.reqs[2].Generation != 2 {
		t.Fatalf("expected turn 3 to rotate to new gen 2, got session=%q gen=%d", exec.reqs[2].SessionID, exec.reqs[2].Generation)
	}
	if len(exec.reqs[2].CompletedFiles) != 2 || exec.reqs[2].CompletedFiles[0] != "p1.go" || exec.reqs[2].CompletedFiles[1] != "p2.go" {
		t.Fatalf("expected handoff completed files [p1.go p2.go], got %v", exec.reqs[2].CompletedFiles)
	}
	if !strings.Contains(exec.reqs[2].Prompt, "Handoff Summary") || !strings.Contains(exec.reqs[2].Prompt, "p1.go") {
		t.Fatalf("expected English handoff in prompt, got:\n%s", exec.reqs[2].Prompt)
	}
}

func TestPartialSegmentRotationAndDeterministicAggregate(t *testing.T) {
	dir := t.TempDir()
	// 450 bytes -> 3 segments for big.go at window=300 (budget=200).
	if err := os.WriteFile(filepath.Join(dir, "big.go"), []byte(strings.Repeat("012345678\n", 45)), 0o644); err != nil {
		t.Fatal(err)
	}

	var turn int
	exec := &mockSchedulerExec{
		onReq: func(req ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			turn++
			if turn == 1 {
				// Exceeds window after segment 1 -> rotates, but big.go is NOT completed yet!
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "seg1 ok",
					SessionID: "seg-gen1",
					Usage:     ContextUsage{Tokens: 350, Available: true, Source: "mock.usage"},
				}, nil
			}
			return ExecResponse{
				Verdict:   StatusFail,
				Summary:   fmt.Sprintf("violation in seg %d", req.Package.Index+1),
				Evidence:  []string{fmt.Sprintf("big.go:seg%d", req.Package.Index+1)},
				SessionID: "seg-gen2",
				Usage:     ContextUsage{Tokens: 100, Available: true, Source: "mock.usage"},
			}, nil
		},
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := runner.Run(context.Background(), []Rule{
		{ID: "seg-rule", Title: "Seg", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"big.go"}, Body: "check"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if report.Success() || report.Failed != 1 {
		t.Fatalf("expected FAIL aggregation, got %+v", report)
	}
	// Turn 2 rotated after segment 1, so big.go must NOT be in CompletedFiles!
	if len(exec.reqs[1].CompletedFiles) != 0 {
		t.Fatalf("partial file big.go must not be marked completed after only 1 segment: %v", exec.reqs[1].CompletedFiles)
	}
}

func TestParseProviderUsageCodexNoDoubleCount(t *testing.T) {
	u, ok := parseProviderUsageJSON("codex", []byte(`{"inputTokens":1000,"cachedInputTokens":800,"outputTokens":200}`), "test")
	if !ok || u.Tokens != 1200 {
		t.Fatalf("codex usage got %+v ok=%v, want 1200", u, ok)
	}
}

func TestSchedulerLiveMidTurnOverflowRequeuesToNewGeneration(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"o1.go", "o2.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("k\n", 75)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var calls int
	exec := &mockSchedulerExec{
		onReq: func(req ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			calls++
			switch calls {
			case 1:
				// Package 1 completes under window.
				return ExecResponse{
					Verdict:    StatusPass,
					Summary:    "o1 ok",
					SessionID:  "s-gen1",
					ProcessPID: 1001,
					Usage:      ContextUsage{Tokens: 200, Available: true, Source: "mock.live"},
				}, nil
			case 2:
				// Package 2 overflows mid-turn via OnLiveUsage -> cancels turnCtx and requeues!
				if req.OnLiveUsage != nil {
					req.OnLiveUsage(ContextUsage{Tokens: 450, Available: true, Source: "mock.live"})
				}
				return ExecResponse{Verdict: StatusError, Summary: "cancelled on overflow"}, context.Canceled
			default:
				// Package 2 retried on fresh generation 2 with o1.go in CompletedFiles handoff!
				return ExecResponse{
					Verdict:    StatusPass,
					Summary:    "o2 ok on gen2",
					SessionID:  "s-gen2",
					ProcessPID: 1002,
					Usage:      ContextUsage{Tokens: 180, Available: true, Source: "mock.live"},
				}, nil
			}
		},
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := runner.Run(context.Background(), []Rule{
		{ID: "live-overflow", Title: "LiveOverflow", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"o*.go"}, Body: "check"},
	})
	if err != nil || !report.Success() {
		t.Fatalf("expected live overflow requeue to succeed on gen2, got err=%v report=%+v", err, report)
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls (pkg1, pkg2 overflow, pkg2 retry), got %d", calls)
	}
	if exec.reqs[2].Generation != 2 || exec.reqs[2].SessionID != "" {
		t.Fatalf("expected retry on fresh gen 2, got gen=%d session=%q", exec.reqs[2].Generation, exec.reqs[2].SessionID)
	}
	if len(exec.reqs[2].CompletedFiles) != 1 || exec.reqs[2].CompletedFiles[0] != "o1.go" {
		t.Fatalf("expected handoff [o1.go] on retry, got %v", exec.reqs[2].CompletedFiles)
	}
}

func TestSDKExecutorReusedHandleUpdatesOnLiveUsageCallback(t *testing.T) {
	dir := t.TempDir()
	mockBin := filepath.Join(dir, "pi")
	script := `#!/bin/sh
turn=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"get_state"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","type":"response","command":"get_state","success":true,"data":{"sessionId":"pi-s1"}}\n' "$id"
      ;;
    *'"type":"prompt"'*)
      turn=$((turn + 1))
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      printf '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}\n' "$id"
      if [ "$turn" -eq 1 ]; then
        printf '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"VERDICT: PASS"}],"usage":{"input":100,"output":20,"totalTokens":120}}}\n'
      else
        printf '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"VERDICT: PASS"}],"usage":{"input":900,"output":50,"totalTokens":950}}}\n'
      fi
      printf '{"type":"agent_end"}\n'
      printf '{"type":"agent_settled"}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ex := SDKExecutor{DefaultAgent: "pi"}
	var turn1Tokens, turn2Tokens int
	resp1, err := ex.ExecuteWithSession(context.Background(), ExecRequest{
		Agent:       "pi",
		WorkDir:     dir,
		Prompt:      "turn 1",
		OnLiveUsage: func(u ContextUsage) { turn1Tokens = u.Tokens },
	}, nil)
	if err != nil || resp1.Verdict != StatusPass {
		t.Fatalf("turn 1 failed: err=%v resp=%+v", err, resp1)
	}
	defer closePersistentSession(resp1.PersistentSession)

	resp2, err := ex.ExecuteWithSession(context.Background(), ExecRequest{
		Agent:             "pi",
		WorkDir:           dir,
		Prompt:            "turn 2",
		PersistentSession: resp1.PersistentSession,
		OnLiveUsage:       func(u ContextUsage) { turn2Tokens = u.Tokens },
	}, nil)
	if err != nil || resp2.Verdict != StatusPass {
		t.Fatalf("turn 2 failed: err=%v resp=%+v", err, resp2)
	}
	if turn1Tokens != 120 || turn2Tokens != 950 {
		t.Fatalf("expected turn1=120 turn2=950 via rebound OnLiveUsage, got turn1=%d turn2=%d", turn1Tokens, turn2Tokens)
	}
}

func TestSchedulerLiveOverflowForcesFreshGenOverIdle(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"f1.go", "f2.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("a\n", 75)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var calls int
	exec := &mockSchedulerExec{
		onReq: func(req ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			calls++
			switch calls {
			case 1:
				// Pkg 1 finishes under window -> leaves an idle session in sr.idle!
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "f1 ok",
					SessionID: "idle-gen1",
					Usage:     ContextUsage{Tokens: 150, Available: true, Source: "mock.live"},
				}, nil
			case 2:
				// Pkg 2 reuses idle-gen1 and overflows live -> must requeue with pkgForceFresh!
				if req.OnLiveUsage != nil {
					req.OnLiveUsage(ContextUsage{Tokens: 450, Available: true, Source: "mock.live"})
				}
				return ExecResponse{Verdict: StatusError, Summary: "overflow", ProcessPID: 2001}, context.Canceled
			default:
				// Even if another idle session existed, retry MUST use a fresh generation (SessionID == "").
				return ExecResponse{
					Verdict:   StatusPass,
					Summary:   "f2 ok",
					SessionID: "fresh-gen2",
					Usage:     ContextUsage{Tokens: 120, Available: true, Source: "mock.live"},
				}, nil
			}
		},
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(context.Background(), []Rule{
		{ID: "force-fresh", Title: "ForceFresh", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"f*.go"}, Body: "check"},
	})
	if err != nil || !report.Success() {
		t.Fatalf("expected success, got err=%v report=%+v", err, report)
	}
	if exec.reqs[2].Generation != 2 || exec.reqs[2].SessionID != "" {
		t.Fatalf("expected forced fresh generation 2 with empty SessionID, got gen=%d session=%q", exec.reqs[2].Generation, exec.reqs[2].SessionID)
	}
}

func TestSchedulerParentCancelWithLiveOverflowAlwaysErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	exec := &mockSchedulerExec{
		onReq: func(req ExecRequest, _ *mockSteerable) (ExecResponse, error) {
			if req.OnLiveUsage != nil {
				req.OnLiveUsage(ContextUsage{Tokens: 999, Available: true, Source: "mock.live"})
			}
			cancel()
			// Even if executor returns PASS late after parent cancel + liveOverflow, must be ERROR!
			return ExecResponse{Verdict: StatusPass, Summary: "late pass"}, nil
		},
	}

	runner, err := NewRunner(RunnerConfig{
		RepoRoot:      dir,
		Executor:      exec,
		Concurrency:   1,
		ContextWindow: 300,
		NoCache:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := runner.Run(ctx, []Rule{
		{ID: "parent-cancel-overflow", Title: "ParentCancel", Box: BoxWhite, Isolation: IsolationReadOnly, Watch: []string{"p.go"}, Body: "check"},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if report.Success() || report.Errors != 1 || report.Passed != 0 {
		t.Fatalf("expected ERROR and no PASS when parent cancelled alongside liveOverflow, got %+v", report)
	}
}
