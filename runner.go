package nltest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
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
	PreflightDiagnostics string           `json:"preflight_diagnostics,omitempty"`
	RuleID               string           `json:"rule_id"`
	Title                string           `json:"title"`
	RulePath             string           `json:"rule_path"`
	Status               Status           `json:"status"`
	Score                *int             `json:"score,omitempty"`
	Dimensions           []DimensionScore `json:"dimensions,omitempty"`
	Summary              string           `json:"summary,omitempty"`
	Evidence             []string         `json:"evidence,omitempty"`
	SkipReason           string           `json:"skip_reason,omitempty"`
	Fingerprint          string           `json:"fingerprint"`
	WatchedCount         int              `json:"watched_count"`
	Agent                string           `json:"agent,omitempty"`
	Duration             time.Duration    `json:"duration_ns"`
	DurationMS           int64            `json:"duration_ms"`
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
	RepoRoot      string
	CachePath     string
	Executor      Executor
	Agent         string
	Model         string
	Mode          string
	Concurrency   int
	ContextWindow int
	NoCache       bool
	DryRun        bool
	DiffBase      string
	Only          map[string]bool
	Timeout       time.Duration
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
		cfg.Concurrency = DefaultConcurrency
	}
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = DefaultContextWindow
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
		if !r.selected(rule, rules) {
			continue
		}
		var fpOpts FingerprintOptions
		if !rule.IsPreflightOnly() {
			fpOpts = FingerprintOptions{
				Agent: r.effectiveAgent(rule),
				Model: r.effectiveModel(rule),
			}
		}
		fingerprintRule := rule
		if rule.Meta {
			fingerprintRule.Watch = nil
			fingerprintRule.Ignore = nil
			abs, err := filepath.Abs(rule.Path)
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(r.cfg.RepoRoot, abs)
			if err != nil {
				return nil, err
			}
			fingerprintRule.Context = append(append([]string(nil), rule.Context...), filepath.ToSlash(rel))
			for _, path := range rule.MetaFiles {
				abs, err := filepath.Abs(path)
				if err != nil {
					return nil, err
				}
				rel, err := filepath.Rel(r.cfg.RepoRoot, abs)
				if err != nil {
					return nil, err
				}
				fingerprintRule.Watch = append(fingerprintRule.Watch, filepath.ToSlash(rel))
			}
		}
		fp, err := Fingerprint(r.cfg.RepoRoot, fingerprintRule, fpOpts)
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
		if !rule.Meta && r.cfg.DiffBase != "" && !diffTouchesRule(rule, changed) {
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

	var contracts, ordinary []PlanItem
	for _, item := range plan {
		if item.Rule.Meta {
			contracts = append(contracts, item)
		} else {
			ordinary = append(ordinary, item)
		}
	}
	metaReport, err := r.runPlan(ctx, contracts)
	if err != nil {
		return metaReport, err
	}
	if ctx.Err() != nil && metaReport.Success() && len(metaReport.Results) > 0 {
		result := &metaReport.Results[0]
		if result.Status == StatusSkip {
			metaReport.Skipped--
		} else if result.Status == StatusPass {
			metaReport.Passed--
		}
		result.Status = StatusError
		result.Summary = ctx.Err().Error()
		result.SkipReason = ""
		metaReport.Errors++
	}
	if !metaReport.Success() {
		for i := range ordinary {
			ordinary[i].Action = "SKIP"
			ordinary[i].Reason = "project NL Test contract failed"
		}
	}
	report, err := r.runPlan(ctx, ordinary)
	report.Results = append(metaReport.Results, report.Results...)
	report.Total += metaReport.Total
	report.Passed += metaReport.Passed
	report.Failed += metaReport.Failed
	report.Skipped += metaReport.Skipped
	report.Errors += metaReport.Errors
	report.DurationMS = time.Since(start).Milliseconds()
	sort.Slice(report.Results, func(i, j int) bool { return report.Results[i].RuleID < report.Results[j].RuleID })
	return report, err
}

func (r *Runner) selected(rule Rule, rules []Rule) bool {
	if len(r.cfg.Only) == 0 || r.cfg.Only[rule.ID] {
		return true
	}
	if rule.Meta {
		for _, target := range rules {
			if target.Meta || !r.cfg.Only[target.ID] {
				continue
			}
			for _, path := range rule.MetaFiles {
				if path == target.Path {
					return true
				}
			}
		}
	}
	return false
}

func (r *Runner) runPlan(ctx context.Context, plan []PlanItem) (Report, error) {
	start := time.Now()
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

	initialReady := 0
	for _, item := range plan {
		if item.Action != "SKIP" && len(item.Rule.DependsOn) == 0 {
			initialReady++
		}
	}
	sched := newScheduler(r, initialReady)
	schedDone := make(chan struct{})
	go func() {
		sched.runLoop(ctx)
		close(schedDone)
	}()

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

			var groupMu *sync.Mutex
			if it.Rule.ParallelGroup != "" {
				groupMu = groupLocks[it.Rule.ParallelGroup]
			}
			results[idx] = r.executeOne(ctx, it, sched, groupMu)
		}(i, item)
	}
	wg.Wait()
	sched.stop()
	<-schedDone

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

func (r *Runner) executeOne(ctx context.Context, item PlanItem, sched *scheduler, groupMu *sync.Mutex) Result {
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
	var preflightDiagnostics string

	hadNoDeps := len(rule.DependsOn) == 0
	resolvedReady := false
	resolveReadyOnce := func() {
		if hadNoDeps && !resolvedReady {
			resolvedReady = true
			sched.markReadyResolved()
		}
	}
	defer resolveReadyOnce()

	// Resolve readiness BEFORE acquiring parallel_group lock so two initial rules
	// in the same group never block the scheduler's ready-roster barrier, while
	// still serializing whole-rule prep, preflight, and execution.
	if groupMu != nil {
		resolveReadyOnce()
		groupMu.Lock()
		defer groupMu.Unlock()
	}

	executeIn := func(workDir string) (ExecResponse, error) {
		var preflightFiles []string
		if rule.Preflight != nil && !r.cfg.DryRun {
			action, out, preErr := runPreflight(ruleCtx, workDir, *rule.Preflight)
			preflightFiles = out.Files
			preflightDiagnostics = out.Stderr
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
					Evidence: tailLines(strings.TrimSpace(out.Stdout+"\n"+out.Stderr), 20),
				}, nil
			}
		}

		var filesToPackage []string
		if preflightFiles != nil {
			filesToPackage = preflightFiles
		} else if (rule.Meta || rule.Box != BoxBlack) && len(item.WatchedFiles) > 0 {
			filesToPackage = item.WatchedFiles
		}

		packages, pkgErr := BuildFilePackages(workDir, filesToPackage, r.cfg.ContextWindow)
		if pkgErr != nil {
			return ExecResponse{Verdict: StatusError, Summary: pkgErr.Error()}, pkgErr
		}

		runs := rule.Judgment.Runs
		if runs <= 1 || r.cfg.DryRun {
			if r.cfg.DryRun {
				resolveReadyOnce()
				prompt := BuildPrompt(rule, workDir, item.WatchedFiles, item.ContextFiles, preflightFiles)
				return r.cfg.Executor.Execute(ruleCtx, ExecRequest{
					Rule:           rule,
					RepoRoot:       r.cfg.RepoRoot,
					WorkDir:        workDir,
					WatchedFiles:   item.WatchedFiles,
					ContextFiles:   item.ContextFiles,
					PreflightFiles: preflightFiles,
					Agent:          agent,
					Model:          model,
					Mode:           mode,
					Prompt:         prompt,
				})
			}
			sr := newSchedRule(ruleCtx, rule, workDir, item.WatchedFiles, item.ContextFiles, preflightFiles, agent, model, mode, packages)
			resolvedReady = true
			resps, errs := sched.submitRule(ruleCtx, sr, hadNoDeps)
			agg := aggregatePackageResponses(resps, errs, rule.Judgment)
			if agg.Verdict == StatusError {
				return agg, fmt.Errorf("%s", agg.Summary)
			}
			return agg, nil
		}

		attempts := make([]ExecResponse, 0, runs)
		for k := 0; k < runs; k++ {
			sr := newSchedRule(ruleCtx, rule, workDir, item.WatchedFiles, item.ContextFiles, preflightFiles, agent, model, mode, packages)
			useNoDeps := hadNoDeps && !resolvedReady
			resolvedReady = true
			resps, errs := sched.submitRule(ruleCtx, sr, useNoDeps)
			agg := aggregatePackageResponses(resps, errs, rule.Judgment)
			if agg.Verdict == StatusError {
				return agg, fmt.Errorf("%s", agg.Summary)
			}
			attempts = append(attempts, agg)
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
		PreflightDiagnostics: preflightDiagnostics,
		RuleID:               rule.ID,
		Title:                rule.Title,
		RulePath:             rule.Path,
		Status:               status,
		Score:                resp.Score,
		Dimensions:           resp.Dimensions,
		Summary:              summary,
		Evidence:             resp.Evidence,
		Fingerprint:          item.Fingerprint,
		WatchedCount:         item.WatchedCount,
		Agent:                resultAgent,
		Duration:             elapsed,
		DurationMS:           elapsed.Milliseconds(),
	}
}

type preflightOutput struct {
	Files  []string
	Stdout string
	Stderr string
}

func runPreflight(ctx context.Context, workDir string, p Preflight) (PreflightAction, preflightOutput, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", p.Run)
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := preflightOutput{Stdout: stdout.String(), Stderr: stderr.String()}
	action := p.IfExit0
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			return PreflightFail, out, err
		}
		action = p.IfNonZero
	}
	if action == PreflightContinue {
		if err := json.Unmarshal(stdout.Bytes(), &out.Files); err != nil || out.Files == nil {
			return action, out, fmt.Errorf("preflight continue stdout must be a JSON array of workspace-relative file paths; stdout=%q; stderr=%q", out.Stdout, out.Stderr)
		}
		workspace, resolveErr := filepath.EvalSymlinks(workDir)
		if resolveErr != nil {
			return action, out, resolveErr
		}
		for _, path := range out.Files {
			clean := filepath.Clean(path)
			if strings.ContainsRune(path, 0) || strings.Contains("/"+filepath.ToSlash(path)+"/", "/../") || path == "" || clean == "." || filepath.IsAbs(path) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
				return action, out, fmt.Errorf("preflight path must stay within workspace: %q", path)
			}
			full := filepath.Join(workDir, path)
			if info, statErr := os.Stat(full); statErr == nil && info.IsDir() {
				return action, out, fmt.Errorf("preflight path is a directory: %q", path)
			}
			// Deleted paths still need their nearest existing parent checked.
			for candidate := full; ; candidate = filepath.Dir(candidate) {
				resolved, resolveErr := filepath.EvalSymlinks(candidate)
				if resolveErr == nil {
					rel, relErr := filepath.Rel(workspace, resolved)
					if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						return action, out, fmt.Errorf("preflight path resolves outside workspace: %q", path)
					}
					break
				}
				if info, statErr := os.Lstat(candidate); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
					return action, out, fmt.Errorf("preflight path contains an unresolved symlink: %q: %w", path, resolveErr)
				}
				if !os.IsNotExist(resolveErr) || candidate == filepath.Dir(candidate) {
					return action, out, fmt.Errorf("preflight path cannot be resolved: %q: %w", path, resolveErr)
				}
			}
		}
	}
	return action, out, nil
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
