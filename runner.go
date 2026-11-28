package nltest

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status represents the verification outcome of a test.
type Status string

const (
	StatusPass  Status = "PASS"
	StatusFail  Status = "FAIL"
	StatusSkip  Status = "SKIP"
	StatusError Status = "ERROR"
)

// Result holds the execution outcome for one test.
type Result struct {
	RuleID       string           `json:"rule_id"`
	Title        string           `json:"title"`
	RulePath     string           `json:"rule_path"`
	Status       Status           `json:"status"`
	Score        *int             `json:"score,omitempty"`
	Dimensions   []DimensionScore `json:"dimensions,omitempty"`
	Summary      string           `json:"summary,omitempty"`
	Evidence     []string         `json:"evidence,omitempty"`
	SkipReason   string           `json:"skip_reason,omitempty"`
	Fingerprint  string           `json:"fingerprint"`
	WatchedCount int              `json:"watched_count"`
	Agent        string           `json:"agent,omitempty"`
	Duration     time.Duration    `json:"duration_ns"`
	DurationMS   int64            `json:"duration_ms"`
}

// PlanItem describes whether a test would run or be skipped.
type PlanItem struct {
	Rule         Rule     `json:"rule"`
	Action       string   `json:"action"` // "RUN" or "SKIP"
	Reason       string   `json:"reason"`
	Fingerprint  string   `json:"fingerprint"`
	WatchedCount int      `json:"watched_count"`
	WatchedFiles []string `json:"-"`
	ContextFiles []string `json:"-"`
}

// Report aggregates results across all tests in a run.
type Report struct {
	RepoRoot   string   `json:"repo_root"`
	Total      int      `json:"total"`
	Passed     int      `json:"passed"`
	Failed     int      `json:"failed"`
	Skipped    int      `json:"skipped"`
	Errors     int      `json:"errors"`
	DurationMS int64    `json:"duration_ms"`
	Results    []Result `json:"results"`
}

// Success reports true when no tests failed or errored.
func (r Report) Success() bool {
	return r.Failed == 0 && r.Errors == 0
}

// RunnerConfig configures test planning and parallel execution.
type RunnerConfig struct {
	RepoRoot    string
	CachePath   string
	Executor    Executor
	Agent       string
	Model       string
	Mode        string
	Concurrency int
	NoCache     bool
	DryRun      bool
	DiffBase    string
	Only        map[string]bool
	Timeout     time.Duration
}

// Runner orchestrates change detection, caching, dependency DAG, and parallel execution.
type Runner struct {
	cfg   RunnerConfig
	cache *Cache
}

// NewRunner creates a Runner and loads its cache if enabled.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.RepoRoot == "" {
		cfg.RepoRoot = "."
	}
	absRoot, err := filepath.Abs(cfg.RepoRoot)
	if err != nil {
		return nil, err
	}
	cfg.RepoRoot = absRoot
	if cfg.CachePath == "" {
		cfg.CachePath = filepath.Join(absRoot, ".nl-test", "cache.json")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 4
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Minute
	}
	if cfg.DryRun {
		cfg.Executor = DryRunExecutor{}
	} else if cfg.Executor == nil {
		cfg.Executor = SDKExecutor{DefaultAgent: cfg.Agent}
	}

	var cache *Cache
	if !cfg.NoCache {
		cache, err = LoadCache(cfg.CachePath)
		if err != nil {
			return nil, fmt.Errorf("load cache: %w", err)
		}
	}
	return &Runner{cfg: cfg, cache: cache}, nil
}

// Plan computes which tests would run vs skip without invoking any Executor.
func (r *Runner) Plan(rules []Rule) ([]PlanItem, error) {
	var changed []string
	if r.cfg.DiffBase != "" {
		var err error
		changed, err = gitChangedFiles(r.cfg.RepoRoot, r.cfg.DiffBase)
		if err != nil {
			return nil, err
		}
	}

	items := make([]PlanItem, 0, len(rules))
	for _, rule := range rules {
		if len(r.cfg.Only) > 0 && !r.cfg.Only[rule.ID] {
			continue
		}
		var fpOpts FingerprintOptions
		if !rule.IsPreflightOnly() {
			fpOpts = FingerprintOptions{
				Agent: r.effectiveAgent(rule),
				Model: r.effectiveModel(rule),
			}
		}
		fp, err := Fingerprint(r.cfg.RepoRoot, rule, fpOpts)
		if err != nil {
			return nil, fmt.Errorf("fingerprint %s: %w", rule.ID, err)
		}

		item := PlanItem{
			Rule:         rule,
			Action:       "RUN",
			Reason:       "changed or uncached",
			Fingerprint:  fp.Hash,
			WatchedCount: len(fp.WatchedFiles),
			WatchedFiles: fp.WatchedFiles,
			ContextFiles: fp.ContextFiles,
		}
		if r.cache != nil {
			if entry, ok := r.cache.Hit(rule.ID, fp.Hash); ok {
				item.Action = "SKIP"
				if entry.DurationMS > 0 {
					item.Reason = fmt.Sprintf("unchanged (cache hit, last %dms)", entry.DurationMS)
				} else {
					item.Reason = "unchanged (cache hit)"
				}
				items = append(items, item)
				continue
			}
		}
		if r.cfg.DiffBase != "" && !diffTouchesRule(rule, changed) {
			item.Action = "SKIP"
			item.Reason = fmt.Sprintf("no watched files changed vs %s", r.cfg.DiffBase)
		}
		items = append(items, item)
	}
	return items, nil
}

// Run executes all non-skipped tests respecting depends_on and parallel_group,
// and updates the cache for passing tests.
func (r *Runner) Run(ctx context.Context, rules []Rule) (Report, error) {
	start := time.Now()
	plan, err := r.Plan(rules)
	if err != nil {
		return Report{}, err
	}

	byID := make(map[string]int, len(plan))
	for i, item := range plan {
		byID[item.Rule.ID] = i
	}

	results := make([]Result, len(plan))
	done := make([]chan struct{}, len(plan))
	for i := range plan {
		done[i] = make(chan struct{})
	}

	groupLocks := make(map[string]*sync.Mutex)
	for _, item := range plan {
		if item.Rule.ParallelGroup != "" {
			if _, ok := groupLocks[item.Rule.ParallelGroup]; !ok {
				groupLocks[item.Rule.ParallelGroup] = &sync.Mutex{}
			}
		}
	}

	sem := make(chan struct{}, r.cfg.Concurrency)
	var wg sync.WaitGroup

	for i, item := range plan {
		if item.Action == "SKIP" {
			results[i] = Result{
				RuleID:       item.Rule.ID,
				Title:        item.Rule.Title,
				RulePath:     item.Rule.Path,
				Status:       StatusSkip,
				SkipReason:   item.Reason,
				Fingerprint:  item.Fingerprint,
				WatchedCount: item.WatchedCount,
				Agent:        r.effectiveAgent(item.Rule),
			}
			close(done[i])
			continue
		}

		wg.Add(1)
		go func(idx int, it PlanItem) {
			defer wg.Done()
			defer close(done[idx])

			// Wait for dependencies if present in this plan.
			for _, depID := range it.Rule.DependsOn {
				depIdx, ok := byID[depID]
				if !ok {
					continue
				}
				select {
				case <-done[depIdx]:
				case <-ctx.Done():
					results[idx] = Result{
						RuleID:      it.Rule.ID,
						Title:       it.Rule.Title,
						RulePath:    it.Rule.Path,
						Status:      StatusError,
						Summary:     ctx.Err().Error(),
						Fingerprint: it.Fingerprint,
					}
					return
				}
				depStatus := results[depIdx].Status
				if depStatus == StatusFail || depStatus == StatusError {
					results[idx] = Result{
						RuleID:       it.Rule.ID,
						Title:        it.Rule.Title,
						RulePath:     it.Rule.Path,
						Status:       StatusSkip,
						SkipReason:   fmt.Sprintf("dependency %q %s", depID, depStatus),
						Fingerprint:  it.Fingerprint,
						WatchedCount: it.WatchedCount,
						Agent:        r.effectiveAgent(it.Rule),
					}
					return
				}
			}

			if it.Rule.ParallelGroup != "" {
				mu := groupLocks[it.Rule.ParallelGroup]
				mu.Lock()
				defer mu.Unlock()
			}

			sem <- struct{}{}
			defer func() { <-sem }()

			results[idx] = r.executeOne(ctx, it)
		}(i, item)
	}
	wg.Wait()

	report := Report{
		RepoRoot:   r.cfg.RepoRoot,
		Total:      len(results),
		DurationMS: time.Since(start).Milliseconds(),
		Results:    results,
	}
	for _, res := range results {
		switch res.Status {
		case StatusPass:
			report.Passed++
			if r.cache != nil && !r.cfg.DryRun {
				r.cache.Record(res.RuleID, CacheEntry{
					Fingerprint: res.Fingerprint,
					Status:      StatusPass,
					Summary:     res.Summary,
					DurationMS:  res.DurationMS,
					PassedAt:    time.Now().UTC(),
				})
			}
		case StatusFail:
			report.Failed++
		case StatusSkip:
			report.Skipped++
		case StatusError:
			report.Errors++
		}
	}
	sort.Slice(report.Results, func(i, j int) bool {
		return report.Results[i].RuleID < report.Results[j].RuleID
	})

	if r.cache != nil && !r.cfg.DryRun {
		if err := r.cache.Save(); err != nil {
			return report, fmt.Errorf("save cache: %w", err)
		}
	}
	return report, nil
}

func (r *Runner) executeOne(ctx context.Context, item PlanItem) Result {
	rule := item.Rule
	agent := r.effectiveAgent(rule)
	model := r.effectiveModel(rule)
	mode := r.cfg.Mode
	if mode == "" {
		mode = rule.Mode
	}
	timeout := r.cfg.Timeout
	if rule.Timeout > 0 {
		timeout = rule.Timeout
	}

	ruleCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	resultAgent := agent
	var resp ExecResponse
	var err error

	executeIn := func(workDir string) (ExecResponse, error) {
		preflightOut := ""
		if rule.Preflight != nil && !r.cfg.DryRun {
			action, out, preErr := runPreflight(ruleCtx, workDir, *rule.Preflight)
			preflightOut = out
			if preErr != nil {
				resultAgent = "preflight"
				return ExecResponse{Verdict: StatusError, Summary: preErr.Error()}, preErr
			}
			switch action {
			case PreflightPass:
				resultAgent = "preflight"
				return ExecResponse{
					Verdict: StatusPass,
					Summary: "preflight passed",
				}, nil
			case PreflightFail:
				resultAgent = "preflight"
				return ExecResponse{
					Verdict:  StatusFail,
					Summary:  "preflight failed",
					Evidence: tailLines(out, 20),
				}, nil
			}
		}

		runs := rule.Judgment.Runs
		if runs <= 1 || r.cfg.DryRun {
			prompt := BuildPrompt(rule, workDir, item.WatchedFiles, item.ContextFiles, preflightOut)
			return r.cfg.Executor.Execute(ruleCtx, ExecRequest{
				Rule:            rule,
				RepoRoot:        r.cfg.RepoRoot,
				WorkDir:         workDir,
				WatchedFiles:    item.WatchedFiles,
				ContextFiles:    item.ContextFiles,
				PreflightOutput: preflightOut,
				Agent:           agent,
				Model:           model,
				Mode:            mode,
				Prompt:          prompt,
			})
		}

		attempts := make([]ExecResponse, 0, runs)
		for k := 0; k < runs; k++ {
			prompt := BuildPrompt(rule, workDir, item.WatchedFiles, item.ContextFiles, preflightOut)
			res, execErr := r.cfg.Executor.Execute(ruleCtx, ExecRequest{
				Rule:            rule,
				RepoRoot:        r.cfg.RepoRoot,
				WorkDir:         workDir,
				WatchedFiles:    item.WatchedFiles,
				ContextFiles:    item.ContextFiles,
				PreflightOutput: preflightOut,
				Agent:           agent,
				Model:           model,
				Mode:            mode,
				Prompt:          prompt,
			})
			if execErr != nil {
				return res, execErr
			}
			attempts = append(attempts, res)
		}
		return aggregateResponses(attempts, rule.Judgment), nil
	}

	switch rule.Isolation {
	case IsolationWorktree:
		if r.cfg.DryRun {
			resp, err = executeIn(r.cfg.RepoRoot)
		} else {
			err = withWorktree(r.cfg.RepoRoot, rule.ID, func(workDir string) error {
				var execErr error
				resp, execErr = executeIn(workDir)
				return execErr
			})
		}
	case IsolationTempDir:
		if r.cfg.DryRun {
			resp, err = executeIn(r.cfg.RepoRoot)
		} else {
			err = withTempDir(func(workDir string) error {
				var execErr error
				resp, execErr = executeIn(workDir)
				return execErr
			})
		}
	default:
		resp, err = executeIn(r.cfg.RepoRoot)
	}

	elapsed := time.Since(start)
	status := resp.Verdict
	summary := resp.Summary
	if err != nil {
		status = StatusError
		if summary == "" {
			summary = err.Error()
		}
	}
	return Result{
		RuleID:       rule.ID,
		Title:        rule.Title,
		RulePath:     rule.Path,
		Status:       status,
		Score:        resp.Score,
		Dimensions:   resp.Dimensions,
		Summary:      summary,
		Evidence:     resp.Evidence,
		Fingerprint:  item.Fingerprint,
		WatchedCount: item.WatchedCount,
		Agent:        resultAgent,
		Duration:     elapsed,
		DurationMS:   elapsed.Milliseconds(),
	}
}

func runPreflight(ctx context.Context, workDir string, p Preflight) (PreflightAction, string, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", p.Run)
	cmd.Dir = workDir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if err == nil {
		return p.IfExit0, out, nil
	}
	if _, ok := err.(*exec.ExitError); ok {
		return p.IfNonZero, out, nil
	}
	return PreflightFail, out, err
}

func aggregateResponses(attempts []ExecResponse, j Judgment) ExecResponse {
	if j.Mode == JudgmentRubric {
		var scores []int
		for _, a := range attempts {
			if a.Score != nil {
				scores = append(scores, *a.Score)
			}
		}
		if len(scores) > 0 {
			sort.Ints(scores)
			median := scores[len(scores)/2]
			verdict := StatusFail
			if median >= j.MinScore {
				verdict = StatusPass
			}
			rep := attempts[len(attempts)/2]
			rep.Score = &median
			rep.Verdict = verdict
			return rep
		}
	}

	passes := 0
	fails := 0
	for _, a := range attempts {
		switch a.Verdict {
		case StatusPass:
			passes++
		case StatusFail:
			fails++
		}
	}
	rep := attempts[0]
	if j.Aggregation == "all" {
		if passes == len(attempts) {
			rep.Verdict = StatusPass
		} else {
			rep.Verdict = StatusFail
		}
		return rep
	}
	if passes >= fails {
		rep.Verdict = StatusPass
	} else {
		rep.Verdict = StatusFail
	}
	return rep
}

func tailLines(s string, max int) []string {
	if max <= 0 {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	raw := strings.Split(s, "\n")
	for len(raw) > 0 && strings.TrimSpace(raw[len(raw)-1]) == "" {
		raw = raw[:len(raw)-1]
	}
	for len(raw) > 0 && strings.TrimSpace(raw[0]) == "" {
		raw = raw[1:]
	}
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > max {
		raw = raw[len(raw)-max:]
	}
	out := make([]string, len(raw))
	for i, line := range raw {
		out[i] = strings.TrimRight(line, " \t\r")
	}
	return out
}

func (r *Runner) effectiveAgent(rule Rule) string {
	if rule.IsPreflightOnly() {
		return "preflight"
	}
	if r.cfg.Agent != "" {
		return r.cfg.Agent
	}
	if rule.Agent != "" {
		return rule.Agent
	}
	return "pi"
}

func (r *Runner) effectiveModel(rule Rule) string {
	if r.cfg.Model != "" {
		return r.cfg.Model
	}
	return rule.Model
}

func diffTouchesRule(rule Rule, changed []string) bool {
	ruleRel := filepath.ToSlash(rule.Path)
	for _, f := range changed {
		if f == ruleRel || (filepath.Base(f) == filepath.Base(ruleRel) && matchAnyGlob(rule.Watch, f)) {
			return true
		}
		if matchAnyGlob(rule.Context, f) {
			return true
		}
		if matchAnyGlob(rule.Ignore, f) {
			continue
		}
		if matchAnyGlob(rule.Watch, f) {
			return true
		}
	}
	return false
}
