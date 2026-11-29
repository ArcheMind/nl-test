package nltest

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type agentSession struct {
	NativeSessionID   string
	ProcessPID        int
	PersistentSession any
	Generation        int
	Usage             ContextUsage
}

func closePersistentSession(ps any) {
	if c, ok := ps.(io.Closer); ok && c != nil {
		_ = c.Close()
	}
}

type activeWorker struct {
	generation           int
	pkgIndex             int
	retiredFromSessionID string
	retiredFromPID       int
	retiredFromGen       int
	retiredReason        string

	mu      sync.Mutex
	readyCh chan struct{}
	closed  bool
	session SteerableSession
}

func newActiveWorker(gen, pkgIdx int) *activeWorker {
	return &activeWorker{
		generation: gen,
		pkgIndex:   pkgIdx,
		readyCh:    make(chan struct{}),
	}
}

func (w *activeWorker) attachSession(s SteerableSession) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.session = s
	select {
	case <-w.readyCh:
	default:
		close(w.readyCh)
	}
}

func (w *activeWorker) markClosed() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	select {
	case <-w.readyCh:
	default:
		close(w.readyCh)
	}
}

func (w *activeWorker) sendSteer(ctx context.Context, msg string) SteerResult {
	select {
	case <-w.readyCh:
	case <-ctx.Done():
		return SteerResult{Disposition: "error", Error: ctx.Err().Error()}
	}
	w.mu.Lock()
	s := w.session
	closed := w.closed
	w.mu.Unlock()
	if closed || s == nil {
		return SteerResult{Disposition: "idle", Error: "worker already finished or non-steerable"}
	}
	return s.Steer(ctx, msg)
}

type schedRule struct {
	ctx            context.Context
	rule           Rule
	workDir        string
	watchedFiles   []string
	contextFiles   []string
	preflightFiles []string
	agent          string
	model          string
	mode           string

	packages        []FilePackage
	pending         []int
	active          []*activeWorker
	idle            []*agentSession
	totalSlices     map[string]int
	completedSlices map[string]int
	completedFiles  []string
	pkgRetries      map[int]int
	pkgForceFresh   map[int]bool
	nextGen         int

	results []ExecResponse
	errs    []error
	doneCh  chan struct{}
	closed  bool
}

func newSchedRule(
	ctx context.Context,
	rule Rule,
	workDir string,
	watchedFiles, contextFiles, preflightFiles []string,
	agent, model, mode string,
	packages []FilePackage,
) *schedRule {
	if len(packages) == 0 {
		packages = []FilePackage{{Index: 0}}
	}
	totalSlices := make(map[string]int)
	pending := make([]int, len(packages))
	for i, pkg := range packages {
		pending[i] = i
		for _, sl := range pkg.Slices {
			totalSlices[sl.Path]++
		}
	}
	return &schedRule{
		ctx:             ctx,
		rule:            rule,
		workDir:         workDir,
		watchedFiles:    watchedFiles,
		contextFiles:    contextFiles,
		preflightFiles:  preflightFiles,
		agent:           agent,
		model:           model,
		mode:            mode,
		packages:        packages,
		pending:         pending,
		totalSlices:     totalSlices,
		completedSlices: make(map[string]int),
		pkgRetries:      make(map[int]int),
		pkgForceFresh:   make(map[int]bool),
		results:         make([]ExecResponse, len(packages)),
		errs:            make([]error, len(packages)),
		doneCh:          make(chan struct{}),
	}
}

type scheduler struct {
	runner       *Runner
	mu           sync.Mutex
	cond         *sync.Cond
	rules        []*schedRule
	rrCursor     int
	active       int
	pendingReady int
	stopped      bool
	stopCh       chan struct{}
}

func newScheduler(r *Runner, initialReady int) *scheduler {
	s := &scheduler{
		runner:       r,
		pendingReady: initialReady,
		stopCh:       make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *scheduler) runLoop(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
		case <-s.stopCh:
			return
		}
	}()

	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		// Close any rules that have no pending work (or ctx cancelled/expired) and no active workers
		// BEFORE dispatching so released parallel_group locks are immediately available.
		for _, sr := range s.rules {
			ruleErr := ctx.Err()
			if ruleErr == nil && sr.ctx != nil {
				ruleErr = sr.ctx.Err()
			}
			if !sr.closed && len(sr.active) == 0 && (len(sr.pending) == 0 || ruleErr != nil) {
				if ruleErr != nil {
					for _, pIdx := range sr.pending {
						sr.results[pIdx] = ExecResponse{Verdict: StatusError, Summary: ruleErr.Error()}
						sr.errs[pIdx] = ruleErr
					}
					sr.pending = nil
				}
				for _, idleSess := range sr.idle {
					closePersistentSession(idleSess.PersistentSession)
				}
				sr.idle = nil
				sr.closed = true
				close(sr.doneCh)
			}
		}

		if s.pendingReady <= 0 {
			for !s.stopped && ctx.Err() == nil && s.active < s.runner.cfg.Concurrency {
				sr, pkgIdx := s.pickNextAssignmentLocked()
				if sr == nil {
					break
				}
				s.launchAssignmentLocked(ctx, sr, pkgIdx)
			}
		}

		if s.stopped && s.active == 0 {
			return
		}
		s.cond.Wait()
	}
}

func (s *scheduler) stop() {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.stopCh)
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *scheduler) markReadyResolved() {
	s.mu.Lock()
	if s.pendingReady > 0 {
		s.pendingReady--
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *scheduler) submitRule(ctx context.Context, sr *schedRule, hadNoDeps bool) ([]ExecResponse, []error) {
	s.mu.Lock()
	s.rules = append(s.rules, sr)
	if hadNoDeps && s.pendingReady > 0 {
		s.pendingReady--
	}
	s.cond.Broadcast()
	s.mu.Unlock()

	if sr.ctx != nil {
		go func() {
			select {
			case <-sr.ctx.Done():
				s.mu.Lock()
				s.cond.Broadcast()
				s.mu.Unlock()
			case <-sr.doneCh:
			}
		}()
	}

	<-sr.doneCh
	return sr.results, sr.errs
}

// pickNextAssignmentLocked implements fairness:
// Pass 1: prioritize a rule with pending packages and 0 active workers.
// Pass 2: if all rules with pending packages already have >=1 active worker,
// use spare slots for parallel packages of a single large test.
func (s *scheduler) pickNextAssignmentLocked() (*schedRule, int) {
	n := len(s.rules)
	if n == 0 {
		return nil, -1
	}
	for pass := 0; pass < 2; pass++ {
		for offset := 0; offset < n; offset++ {
			idx := (s.rrCursor + offset) % n
			sr := s.rules[idx]
			if sr.closed || len(sr.pending) == 0 || (sr.ctx != nil && sr.ctx.Err() != nil) {
				continue
			}
			if pass == 0 && len(sr.active) > 0 {
				continue
			}
			pkgIdx := sr.pending[0]
			sr.pending = sr.pending[1:]
			s.rrCursor = (idx + 1) % n
			return sr, pkgIdx
		}
	}
	return nil, -1
}

func (s *scheduler) launchAssignmentLocked(ctx context.Context, sr *schedRule, pkgIdx int) {
	pkg := sr.packages[pkgIdx]

	var reuse *agentSession
	var retiredFromID string
	var retiredFromPID int
	var retiredFromGen int
	var retiredReason string

	// Prefer reusing an existing idle same-test agent if its measured context
	// usage is known and within the configured window, unless this package was
	// requeued from a live overflow and must use a fresh generation.
	if !sr.pkgForceFresh[pkgIdx] {
		for len(sr.idle) > 0 {
			cand := sr.idle[len(sr.idle)-1]
			sr.idle = sr.idle[:len(sr.idle)-1]
			if cand.Usage.Available && cand.Usage.Tokens <= s.runner.cfg.ContextWindow {
				reuse = cand
				break
			}
			closePersistentSession(cand.PersistentSession)
			retiredFromID = cand.NativeSessionID
			retiredFromPID = cand.ProcessPID
			retiredFromGen = cand.Generation
			if !cand.Usage.Available {
				retiredReason = fmt.Sprintf("usage_unavailable(source=%s)", cand.Usage.Source)
			} else {
				retiredReason = fmt.Sprintf("context_exceeded(%d>%d,source=%s)", cand.Usage.Tokens, s.runner.cfg.ContextWindow, cand.Usage.Source)
			}
			fmt.Fprintf(os.Stderr, "[nl-test] rotate ts=%s rule=%s old_gen=%d old_pid=%d old_session=%q reason=%s -> closing old process and spawning new generation\n",
				time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, retiredFromGen, retiredFromPID, retiredFromID, retiredReason)
		}
	}
	delete(sr.pkgForceFresh, pkgIdx)

	var gen int
	var sessionID string
	var prevPID int
	var persistentSess any
	var handoffFiles []string

	if reuse != nil {
		gen = reuse.Generation
		sessionID = reuse.NativeSessionID
		prevPID = reuse.ProcessPID
		persistentSess = reuse.PersistentSession
	} else {
		sr.nextGen++
		gen = sr.nextGen
		handoffFiles = append([]string(nil), sr.completedFiles...)
		if retiredFromGen > 0 {
			var pendingLabels []string
			for _, pIdx := range sr.pending {
				pendingLabels = append(pendingLabels, sr.packages[pIdx].Labels()...)
			}
			fmt.Fprintf(os.Stderr, "[nl-test] handoff ts=%s rule=%s gen=%d completed=%q pending=%q\n",
				time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, gen, handoffFiles, pendingLabels)
		}
	}

	worker := newActiveWorker(gen, pkgIdx)
	worker.retiredFromSessionID = retiredFromID
	worker.retiredFromPID = retiredFromPID
	worker.retiredFromGen = retiredFromGen
	worker.retiredReason = retiredReason

	otherActive := append([]*activeWorker(nil), sr.active...)
	sr.active = append(sr.active, worker)
	s.active++

	fmt.Fprintf(os.Stderr, "[nl-test] assign_start ts=%s rule=%s pkg=%d/%d gen=%d active=%d/%d reused=%v prev_pid=%d prev_session=%q handoff_completed=%d\n",
		time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, pkg.Index+1, len(sr.packages), gen, s.active, s.runner.cfg.Concurrency, reuse != nil, prevPID, sessionID, len(handoffFiles))

	// Send English steer to every OTHER active worker on the same test naming claimed files.
	var steerWG sync.WaitGroup
	var steerMu sync.Mutex
	var steerErrs []string
	if len(otherActive) > 0 && len(pkg.Slices) > 0 {
		claimed := strings.Join(pkg.Labels(), ", ")
		steerMsg := fmt.Sprintf(
			"Coordination update for test %q: another active worker (generation %d, package %d/%d) has claimed these files/segments: %s. Do not duplicate work on them; focus on your assigned package.",
			sr.rule.ID, gen, pkg.Index+1, len(sr.packages), claimed,
		)
		for _, other := range otherActive {
			steerWG.Add(1)
			go func(target *activeWorker, targetPkg int) {
				defer steerWG.Done()
				res := target.sendSteer(ctx, steerMsg)
				fmt.Fprintf(os.Stderr, "[nl-test] steer ts=%s rule=%s from_pkg=%d to_pkg=%d delivered=%v disposition=%s err=%q files=%q\n",
					time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, pkg.Index+1, targetPkg+1, res.Delivered, res.Disposition, res.Error, claimed)
				if !res.Delivered && res.Disposition != "idle" && ctx.Err() == nil && (sr.ctx == nil || sr.ctx.Err() == nil) {
					steerMu.Lock()
					steerErrs = append(steerErrs, fmt.Sprintf("steer to pkg %d failed (disposition=%s err=%s)", targetPkg+1, res.Disposition, res.Error))
					steerMu.Unlock()
				}
			}(other, other.pkgIndex)
		}
	}

	var liveOverflow atomic.Bool
	var overflowTokens atomic.Int64
	var overflowSource atomic.Value

	parentCtx := sr.ctx
	if parentCtx == nil {
		parentCtx = ctx
	}
	turnCtx, turnCancel := context.WithCancel(parentCtx)

	req := ExecRequest{
		Rule:              sr.rule,
		RepoRoot:          s.runner.cfg.RepoRoot,
		WorkDir:           sr.workDir,
		WatchedFiles:      sr.watchedFiles,
		ContextFiles:      sr.contextFiles,
		PreflightFiles:    sr.preflightFiles,
		Package:           &pkg,
		TotalPackages:     len(sr.packages),
		CompletedFiles:    handoffFiles,
		Generation:        gen,
		SessionID:         sessionID,
		PersistentSession: persistentSess,
		Agent:             sr.agent,
		Model:             sr.model,
		Mode:              sr.mode,
		OnLiveUsage: func(u ContextUsage) {
			if u.Available && u.Tokens > s.runner.cfg.ContextWindow {
				if liveOverflow.CompareAndSwap(false, true) {
					overflowTokens.Store(int64(u.Tokens))
					overflowSource.Store(u.Source)
					turnCancel()
				}
			}
		},
	}
	req.Prompt = BuildPackagePrompt(req)

	go func() {
		defer turnCancel()

		var resp ExecResponse
		var err error
		if sessExec, ok := s.runner.cfg.Executor.(SessionExecutor); ok {
			resp, err = sessExec.ExecuteWithSession(turnCtx, req, func(sess SteerableSession) {
				worker.attachSession(sess)
			})
		} else {
			worker.markClosed()
			resp, err = s.runner.cfg.Executor.Execute(turnCtx, req)
		}
		worker.markClosed()
		steerWG.Wait()

		// Handle live mid-turn context overflow: close/await old transport stop,
		// do NOT mark package completed, and requeue for a fresh generation (bounded).
		if liveOverflow.Load() && parentCtx.Err() == nil {
			closePersistentSession(resp.PersistentSession)
			closePersistentSession(persistentSess)
			resp.PersistentSession = nil
			src, _ := overflowSource.Load().(string)
			toks := int(overflowTokens.Load())

			s.mu.Lock()
			retries := sr.pkgRetries[pkgIdx]
			if retries < 1 {
				sr.pkgRetries[pkgIdx] = retries + 1
				sr.pkgForceFresh[pkgIdx] = true
				sr.pending = append([]int{pkgIdx}, sr.pending...)
				for i, aw := range sr.active {
					if aw == worker {
						sr.active = append(sr.active[:i], sr.active[i+1:]...)
						break
					}
				}
				s.active--
				oldPID := prevPID
				if resp.ProcessPID != 0 {
					oldPID = resp.ProcessPID
				}
				fmt.Fprintf(os.Stderr, "[nl-test] live_overflow_requeue ts=%s rule=%s pkg=%d/%d old_gen=%d old_pid=%d tokens=%d window=%d source=%q -> requeuing unfinished package\n",
					time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, pkg.Index+1, len(sr.packages), gen, oldPID, toks, s.runner.cfg.ContextWindow, src)
				s.cond.Broadcast()
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			err = fmt.Errorf("package %d exceeded context window (%d > %d, source=%s) even on fresh generation", pkg.Index+1, toks, s.runner.cfg.ContextWindow, src)
			resp.Verdict = StatusError
			resp.Summary = err.Error()
		}

		steerMu.Lock()
		if len(steerErrs) > 0 && err == nil {
			err = fmt.Errorf("live steer delivery failed: %s", strings.Join(steerErrs, "; "))
			resp.Verdict = StatusError
			resp.Summary = err.Error()
		}
		steerMu.Unlock()

		if parentCtx.Err() != nil {
			closePersistentSession(resp.PersistentSession)
			resp.PersistentSession = nil
			err = parentCtx.Err()
			resp.Verdict = StatusError
			resp.Summary = parentCtx.Err().Error()
		} else if turnCtx.Err() != nil && !liveOverflow.Load() {
			closePersistentSession(resp.PersistentSession)
			resp.PersistentSession = nil
			err = turnCtx.Err()
			resp.Verdict = StatusError
			resp.Summary = turnCtx.Err().Error()
		}
		if err != nil && resp.Verdict == "" {
			resp.Verdict = StatusError
			resp.Summary = err.Error()
		}
		if err != nil || resp.Verdict == StatusError {
			closePersistentSession(resp.PersistentSession)
			resp.PersistentSession = nil
		}
		if retiredFromGen > 0 {
			fmt.Fprintf(os.Stderr, "[nl-test] rotated ts=%s rule=%s old_gen=%d old_pid=%d old_session=%q new_gen=%d new_pid=%d new_session=%q reason=%s\n",
				time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, retiredFromGen, retiredFromPID, retiredFromID, gen, resp.ProcessPID, resp.SessionID, retiredReason)
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		sr.results[pkgIdx] = resp
		sr.errs[pkgIdx] = err

		if err == nil && resp.Verdict != StatusError && turnCtx.Err() == nil {
			for _, sl := range pkg.Slices {
				sr.completedSlices[sl.Path]++
				if sr.completedSlices[sl.Path] == sr.totalSlices[sl.Path] {
					sr.completedFiles = append(sr.completedFiles, sl.Path)
				}
			}
			sort.Strings(sr.completedFiles)
			if resp.SessionID != "" || resp.PersistentSession != nil {
				sr.idle = append(sr.idle, &agentSession{
					NativeSessionID:   resp.SessionID,
					ProcessPID:        resp.ProcessPID,
					PersistentSession: resp.PersistentSession,
					Generation:        gen,
					Usage:             resp.Usage,
				})
			}
		}

		// Remove worker from active slice.
		for i, aw := range sr.active {
			if aw == worker {
				sr.active = append(sr.active[:i], sr.active[i+1:]...)
				break
			}
		}
		s.active--
		fmt.Fprintf(os.Stderr, "[nl-test] assign_end ts=%s rule=%s pkg=%d/%d gen=%d pid=%d session=%q usage=%d source=%q available=%v active=%d/%d verdict=%s\n",
			time.Now().UTC().Format(time.RFC3339Nano), sr.rule.ID, pkg.Index+1, len(sr.packages), gen, resp.ProcessPID, resp.SessionID, resp.Usage.Tokens, resp.Usage.Source, resp.Usage.Available, s.active, s.runner.cfg.Concurrency, resp.Verdict)
		s.cond.Broadcast()
	}()
}

// aggregatePackageResponses deterministically combines per-package ExecResponses
// into a single ExecResponse for one test run.
func aggregatePackageResponses(resps []ExecResponse, errs []error, j Judgment) ExecResponse {
	if len(resps) == 0 {
		return ExecResponse{Verdict: StatusError, Summary: "no package responses"}
	}
	if len(resps) == 1 && (len(errs) == 0 || errs[0] == nil) {
		return resps[0]
	}

	var (
		hasError bool
		hasFail  bool
		summaries []string
		evidence  []string
		raws      []string
		scores    []int
		dimSum    = make(map[string]int)
		dimCount  = make(map[string]int)
		dimWeight = make(map[string]int)
		dimOrder  []string
	)

	for i, r := range resps {
		var err error
		if i < len(errs) {
			err = errs[i]
		}
		if err != nil || r.Verdict == StatusError {
			hasError = true
			msg := r.Summary
			if msg == "" && err != nil {
				msg = err.Error()
			}
			summaries = append(summaries, fmt.Sprintf("pkg %d ERROR: %s", i+1, msg))
		} else if r.Verdict == StatusFail {
			hasFail = true
			summaries = append(summaries, fmt.Sprintf("pkg %d FAIL: %s", i+1, r.Summary))
		} else {
			summaries = append(summaries, fmt.Sprintf("pkg %d PASS: %s", i+1, r.Summary))
		}
		evidence = append(evidence, r.Evidence...)
		if r.Raw != "" {
			raws = append(raws, r.Raw)
		}
		if r.Score != nil {
			scores = append(scores, *r.Score)
		}
		for _, d := range r.Dimensions {
			if _, ok := dimSum[d.Name]; !ok {
				dimOrder = append(dimOrder, d.Name)
				dimWeight[d.Name] = d.Weight
			}
			dimSum[d.Name] += d.Score
			dimCount[d.Name]++
		}
	}

	verdict := StatusPass
	if hasError {
		verdict = StatusError
	} else if hasFail {
		verdict = StatusFail
	}

	out := ExecResponse{
		Verdict:  verdict,
		Summary:  strings.Join(summaries, " | "),
		Evidence: evidence,
		Raw:      strings.Join(raws, "\n---\n"),
	}
	if j.Mode == JudgmentRubric && len(scores) > 0 && !hasError {
		minScore := scores[0]
		for _, sc := range scores[1:] {
			if sc < minScore {
				minScore = sc
			}
		}
		out.Score = &minScore
		for _, name := range dimOrder {
			out.Dimensions = append(out.Dimensions, DimensionScore{
				Name:   name,
				Weight: dimWeight[name],
				Score:  dimSum[name] / dimCount[name],
			})
		}
		if minScore < j.MinScore {
			out.Verdict = StatusFail
		}
	}
	return out
}
