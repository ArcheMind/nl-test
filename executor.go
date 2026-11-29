package nltest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	smsdk "github.com/ArcheMind/sessionman/sdk"
)

// DimensionScore records one rubric criterion's score and feedback.
type DimensionScore struct {
	Name    string `json:"name"`
	Weight  int    `json:"weight,omitempty"`
	Score   int    `json:"score"`
	Comment string `json:"comment,omitempty"`
}

// ExecRequest describes a single test verification task sent to an Executor.
type ExecRequest struct {
	Rule               Rule
	RepoRoot           string
	WorkDir            string
	WatchedFiles       []string
	ContextFiles       []string
	PreflightFiles     []string
	Package            *FilePackage
	TotalPackages      int
	CompletedFiles     []string
	Generation         int
	SessionID          string
	PersistentSession  any
	Agent              string
	Model              string
	Mode               string
	Prompt             string
	OnLiveUsage        func(ContextUsage) `json:"-"`
}

// ExecResponse is the parsed outcome of executing a test.
type ExecResponse struct {
	Verdict            Status            `json:"verdict"`
	Score              *int              `json:"score,omitempty"`
	Dimensions         []DimensionScore  `json:"dimensions,omitempty"`
	Summary            string            `json:"summary"`
	Evidence           []string          `json:"evidence,omitempty"`
	Raw                string            `json:"raw,omitempty"`
	SessionID         string           `json:"session_id,omitempty"`
	ProcessPID        int              `json:"process_pid,omitempty"`
	PersistentSession any              `json:"-"`
	Usage             ContextUsage     `json:"usage,omitempty"`
}

// Executor runs a natural-language verification prompt against a workspace.
type Executor interface {
	Execute(ctx context.Context, req ExecRequest) (ExecResponse, error)
}

// ResolveExecutor selects an execution backend by name ("auto", "sdk", "sm").
func ResolveExecutor(name, defaultAgent string) (Executor, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "auto", "sdk":
		return SDKExecutor{DefaultAgent: defaultAgent}, nil
	case "sm":
		return SMExecutor{DefaultAgent: defaultAgent}, nil
	default:
		return nil, fmt.Errorf("unknown executor %q (want auto|sdk|sm)", name)
	}
}

// isolatedConfigDir keeps nl-test's agent spawns off the user's own agent
// config so verdicts don't depend on personal skills, prompts or settings.
func isolatedConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve HOME for nl-test config dir: %w", err)
	}
	dir := filepath.Join(home, ".local", "state", "nl-test", "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create nl-test config dir %s: %w", dir, err)
	}
	return dir, nil
}

// smTurnRequest builds the base sm request shared by every SDK call site.
func smTurnRequest(agent string, req ExecRequest) (smsdk.TurnRequest, error) {
	configDir, err := isolatedConfigDir()
	if err != nil {
		return smsdk.TurnRequest{}, err
	}
	return smsdk.TurnRequest{
		Agent:     agent,
		Cwd:       req.WorkDir,
		Model:     req.Model,
		Mode:      req.Mode,
		Session:   req.SessionID,
		ConfigDir: configDir,
	}, nil
}

// SDKExecutor runs verification prompts via SessionMan's Go SDK
// (github.com/ArcheMind/sessionman/sdk), using native headless transports
// (ACP for agy, stream-json for claude, app-server for codex, rpc for pi)
// without requiring the `sm` binary.
type SDKExecutor struct {
	DefaultAgent string
}

func (e SDKExecutor) Execute(ctx context.Context, req ExecRequest) (ExecResponse, error) {
	agent := req.Agent
	if agent == "" {
		agent = e.DefaultAgent
	}
	if agent == "" {
		agent = "pi"
	}

	turn, err := smTurnRequest(agent, req)
	if err != nil {
		return ExecResponse{Verdict: StatusError, Summary: err.Error()}, err
	}
	turn.Prompt = req.Prompt
	var rawLines []string
	turn.OnLine = func(line string) {
		rawLines = append(rawLines, line)
	}
	res, err := smsdk.RunTurn(ctx, turn)
	raw := strings.Join(rawLines, "\n")
	if err != nil {
		return ExecResponse{Verdict: StatusError, Summary: err.Error(), Raw: raw, SessionID: res.SessionID}, err
	}
	if res.Cancelled {
		return ExecResponse{Verdict: StatusError, Summary: "agent turn cancelled", Raw: raw, SessionID: res.SessionID}, fmt.Errorf("%s turn cancelled", agent)
	}
	if res.Failure != "" {
		return ExecResponse{Verdict: StatusError, Summary: res.Failure, Raw: raw, SessionID: res.SessionID}, fmt.Errorf("%s turn failed: %s", agent, res.Failure)
	}
	text := strings.TrimSpace(res.Text)
	if text == "" {
		text = extractTextFromOutput(raw)
	}
	resp := parseVerdict(text, req.Rule.Judgment)
	resp.SessionID = res.SessionID
	resp.Usage = resolveNativeContextUsage(agent, rawLines, res.Usage)
	return resp, nil
}

// SMExecutor invokes SessionMan (`sm`) to run an agent non-interactively.
type SMExecutor struct {
	SMBinary     string
	DefaultAgent string
}

// Execute runs the prompt via `sm agent exec` (for pi/agy) or
// `sm --json session continue` (for claude/codex/pi/agy).
func (e SMExecutor) Execute(ctx context.Context, req ExecRequest) (ExecResponse, error) {
	bin := e.SMBinary
	if bin == "" {
		bin = "sm"
	}
	agent := req.Agent
	if agent == "" {
		agent = e.DefaultAgent
	}
	if agent == "" {
		agent = "pi"
	}

	if agent == "pi" || agent == "agy" {
		return e.execAgentExec(ctx, bin, agent, req)
	}
	return e.execSessionContinue(ctx, bin, agent, req)
}

// ExecuteWithSession runs the turn over `sm` without live duplex steer.
// Prefer SDKExecutor (default) which uses sessionman/sdk.OpenSession for live Steer.
func (e SMExecutor) ExecuteWithSession(ctx context.Context, req ExecRequest, _ func(SteerableSession)) (ExecResponse, error) {
	return e.Execute(ctx, req)
}

func (e SMExecutor) execAgentExec(ctx context.Context, bin, agent string, req ExecRequest) (ExecResponse, error) {
	args := []string{"agent", "exec", agent}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.WorkDir != "" {
		args = append(args, "--cwd", req.WorkDir)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = strings.NewReader(req.Prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	output := extractTextFromOutput(stdout.String())
	if output == "" {
		output = strings.TrimSpace(stdout.String())
	}
	if err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return ExecResponse{Verdict: StatusError, Summary: errMsg, Raw: stdout.String()}, fmt.Errorf("sm agent exec %s: %s", agent, errMsg)
	}
	return parseVerdict(output, req.Rule.Judgment), nil
}

func (e SMExecutor) execSessionContinue(ctx context.Context, bin, agent string, req ExecRequest) (ExecResponse, error) {
	args := []string{"--json", "session", "continue", agent}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Mode != "" {
		args = append(args, "--mode", req.Mode)
	}

	transcript := map[string]any{
		"protocolVersion": "2.0",
		"id":              "nl-test-" + req.Rule.ID,
		"provider":        "harness",
		"workspace":       req.WorkDir,
		"messages": []map[string]any{
			{
				"id":   "m1",
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": req.Prompt},
				},
			},
		},
	}
	payload, err := json.Marshal(transcript)
	if err != nil {
		return ExecResponse{Verdict: StatusError}, err
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return ExecResponse{Verdict: StatusError, Summary: errMsg, Raw: stdout.String()}, fmt.Errorf("sm session continue %s: %s", agent, errMsg)
	}

	output := extractTextFromContinueJSON(stdout.String())
	if output == "" {
		output = strings.TrimSpace(stdout.String())
	}
	return parseVerdict(output, req.Rule.Judgment), nil
}

// DryRunExecutor simulates execution without calling an external agent.
type DryRunExecutor struct{}

func (DryRunExecutor) Execute(_ context.Context, req ExecRequest) (ExecResponse, error) {
	resp := ExecResponse{
		Verdict: StatusPass,
		Summary: fmt.Sprintf("dry-run: would verify %q (%d watched files, isolation=%s, mode=%s) using %s",
			req.Rule.ID, len(req.WatchedFiles), req.Rule.Isolation, req.Rule.Judgment.Mode, req.Agent),
	}
	if req.Rule.Judgment.Mode == JudgmentRubric {
		s := req.Rule.Judgment.MinScore
		resp.Score = &s
	}
	return resp, nil
}

// BuildPrompt formats the natural-language specification and context for the agent.
func BuildPrompt(rule Rule, workDir string, watchedFiles, contextFiles []string, preflightFiles []string) string {
	return BuildPackagePrompt(ExecRequest{
		Rule:           rule,
		WorkDir:        workDir,
		WatchedFiles:   watchedFiles,
		ContextFiles:   contextFiles,
		PreflightFiles: preflightFiles,
	})
}

// BuildPackagePrompt formats the verification prompt for a specific file package,
// including any English handoff of completed/scanned files from prior generations.
func BuildPackagePrompt(req ExecRequest) string {
	rule := req.Rule
	workDir := req.WorkDir
	watchedFiles := req.WatchedFiles
	contextFiles := req.ContextFiles
	preflightFiles := req.PreflightFiles

	var b strings.Builder
	b.WriteString("You are verifying a project test/rule in a repository.\n")
	b.WriteString("Inspect the repository in the workspace and verify the specification below.\n")
	if rule.Isolation == IsolationReadOnly {
		b.WriteString("Do NOT modify repository files.\n")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "Test ID: %s\n", rule.ID)
	fmt.Fprintf(&b, "Title: %s\n", rule.Title)
	fmt.Fprintf(&b, "Workspace: %s\n", workDir)
	fmt.Fprintf(&b, "Box: %s\n", rule.Box)
	fmt.Fprintf(&b, "Isolation: %s\n", rule.Isolation)
	if req.Generation > 0 {
		fmt.Fprintf(&b, "Agent Generation: %d\n", req.Generation)
	}
	if req.Package != nil && req.TotalPackages > 0 {
		fmt.Fprintf(&b, "Assigned Package: %d of %d (estimated content tokens: %d)\n", req.Package.Index+1, req.TotalPackages, req.Package.EstimatedContentTokens)
	}
	if rule.Meta {
		b.WriteString("Project NL Test contract: review only the ordinary NL Test definitions in the assigned files against this contract. Do NOT execute their business specifications, preflights, or nested nl-test commands. Other meta.nltest.yaml files are excluded from this review.\n")
	}
	if rule.Box == BoxBlack {
		b.WriteString("Approach: BLACK-BOX — verify behavior via CLI commands, outputs, docs, and preflight results; do NOT inspect internal source files.\n")
	} else if rule.Box == BoxWhite {
		b.WriteString("Approach: WHITE-BOX — inspect internal implementation source files and code paths directly.\n")
	}
	if len(rule.GoalChain) > 0 {
		fmt.Fprintf(&b, "Goal Chain: %s -> %s\n", strings.Join(rule.GoalChain, " -> "), rule.ID)
	}

	if rule.Origin != nil {
		b.WriteString("\n## Origin\n")
		if rule.Origin.Date != "" {
			fmt.Fprintf(&b, "- Date: %s\n", rule.Origin.Date)
		}
		if rule.Origin.Ref != "" {
			fmt.Fprintf(&b, "- Reference: %s\n", rule.Origin.Ref)
		}
		if rule.Origin.Quote != "" {
			fmt.Fprintf(&b, "- Quote: %s\n", rule.Origin.Quote)
		}
	}

	if len(contextFiles) > 0 {
		b.WriteString("Required context files (read these first):\n")
		for _, f := range contextFiles {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	}

	if req.Package != nil && len(req.Package.Slices) > 0 {
		b.WriteString("\n## Assigned File Package\nVerify the specification against these assigned workspace-relative files/segments (and follow necessary call chains). Do not duplicate work on files claimed by other active workers.\n")
		for _, sl := range req.Package.Slices {
			if sl.IsWholeFile() {
				encoded, _ := json.Marshal(sl.Path)
				fmt.Fprintf(&b, "- %s\n", encoded)
			} else {
				encoded, _ := json.Marshal(sl.Path)
				fmt.Fprintf(&b, "- %s (lines %d-%d)\n", encoded, sl.StartLine, sl.EndLine)
			}
		}
		if len(req.CompletedFiles) > 0 || req.Generation > 1 {
			b.WriteString("\n## Handoff Summary (Prior Generation)\n")
			b.WriteString("You are a fresh agent generation continuing verification for this test after context rotation.\n")
			if len(req.CompletedFiles) > 0 {
				b.WriteString("Already completed/scanned files in prior turns:\n")
				for _, cf := range req.CompletedFiles {
					encoded, _ := json.Marshal(cf)
					fmt.Fprintf(&b, "- %s\n", encoded)
				}
			} else {
				b.WriteString("Already completed/scanned files in prior turns: (none yet)\n")
			}
			b.WriteString("Focus on the newly assigned file package above; do not re-scan completed files unless needed for call-chain context.\n")
		}
	} else {
		if (rule.Meta || rule.Box != BoxBlack) && len(watchedFiles) > 0 {
			limit := len(watchedFiles)
			if limit > 60 {
				limit = 60
			}
			b.WriteString("Watched files (sample):\n")
			for _, f := range watchedFiles[:limit] {
				fmt.Fprintf(&b, "- %s\n", f)
			}
			if len(watchedFiles) > limit {
				fmt.Fprintf(&b, "- ... (%d more)\n", len(watchedFiles)-limit)
			}
		}
		if preflightFiles != nil {
			b.WriteString("\n## Preflight Review Files\nComplete list of workspace-relative paths (JSON strings; not a sample). Read these files as needed and follow necessary call chains. For deleted files, inspect their changes in git.\n")
			for _, path := range preflightFiles {
				encoded, _ := json.Marshal(path)
				fmt.Fprintf(&b, "- %s\n", encoded)
			}
		}
	}

	b.WriteString("\n## Specification\n\n")
	b.WriteString(rule.Body)

	if rule.Judgment.Mode == JudgmentRubric {
		b.WriteString("\n\n## Rubric Scoring Criteria\n")
		fmt.Fprintf(&b, "Pass threshold: score >= %d (0-100)\n", rule.Judgment.MinScore)
		for _, c := range rule.Judgment.Criteria {
			fmt.Fprintf(&b, "- %s (weight %d): %s\n", c.Name, c.Weight, c.Desc)
		}
		b.WriteString("\n## Required Output Format\n")
		b.WriteString("At the very end of your response, output a single JSON block:\n")
		b.WriteString("```json\n")
		b.WriteString(`{"verdict":"PASS","score":90,"dimensions":[{"name":"criterion","score":90,"comment":"..."}],"summary":"one-line explanation","evidence":["file:line or command output"]}`)
		b.WriteString("\n```\n")
		return b.String()
	}

	b.WriteString("\n\n## Required Output Format\n")
	b.WriteString("At the very end of your response, output a single JSON block:\n")
	b.WriteString("```json\n")
	b.WriteString(`{"verdict":"PASS","summary":"one-line explanation","evidence":["file:line or command output"]}`)
	b.WriteString("\n```\n")
	b.WriteString(`Use "PASS" if the specification is satisfied or "FAIL" if any violation is found.`)
	b.WriteString("\n")
	return b.String()
}

var jsonFenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")

func parseVerdict(raw string, judgment Judgment) ExecResponse {
	trimmed := strings.TrimSpace(raw)
	matches := jsonFenceRe.FindAllStringSubmatch(trimmed, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		if resp, ok := decodeVerdictJSON([]byte(matches[i][1]), trimmed, judgment); ok {
			return resp
		}
	}
	if resp, ok := decodeVerdictJSON([]byte(trimmed), trimmed, judgment); ok {
		return resp
	}

	upper := strings.ToUpper(trimmed)
	if strings.Contains(upper, "VERDICT: PASS") {
		return ExecResponse{Verdict: StatusPass, Summary: firstNonEmptyLine(trimmed), Raw: trimmed}
	}
	if strings.Contains(upper, "VERDICT: FAIL") {
		return ExecResponse{Verdict: StatusFail, Summary: firstNonEmptyLine(trimmed), Raw: trimmed}
	}
	return ExecResponse{
		Verdict: StatusError,
		Summary: "agent response did not contain a structured PASS/FAIL verdict",
		Raw:     trimmed,
	}
}

func decodeVerdictJSON(data []byte, raw string, judgment Judgment) (ExecResponse, bool) {
	var parsed struct {
		Verdict    string           `json:"verdict"`
		Score      *int             `json:"score"`
		Dimensions []DimensionScore `json:"dimensions"`
		Summary    string           `json:"summary"`
		Evidence   []string         `json:"evidence"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return ExecResponse{}, false
	}

	if judgment.Mode == JudgmentRubric {
		score := computeRubricScore(parsed.Score, parsed.Dimensions, judgment.Criteria)
		if score == nil && parsed.Verdict == "" {
			return ExecResponse{}, false
		}
		verdict := normalizeVerdict(parsed.Verdict)
		if score != nil {
			if *score >= judgment.MinScore {
				verdict = StatusPass
			} else {
				verdict = StatusFail
			}
		}
		if verdict == "" {
			return ExecResponse{}, false
		}
		return ExecResponse{
			Verdict:    verdict,
			Score:      score,
			Dimensions: parsed.Dimensions,
			Summary:    parsed.Summary,
			Evidence:   parsed.Evidence,
			Raw:        raw,
		}, true
	}

	status := normalizeVerdict(parsed.Verdict)
	if status == "" {
		return ExecResponse{}, false
	}
	return ExecResponse{
		Verdict:    status,
		Score:      parsed.Score,
		Dimensions: parsed.Dimensions,
		Summary:    parsed.Summary,
		Evidence:   parsed.Evidence,
		Raw:        raw,
	}, true
}

func computeRubricScore(explicit *int, dims []DimensionScore, criteria []Criterion) *int {
	if len(dims) > 0 && len(criteria) > 0 {
		weights := make(map[string]int, len(criteria))
		for _, c := range criteria {
			weights[c.Name] = c.Weight
		}
		totalWeight := 0
		weightedSum := 0
		for _, d := range dims {
			w := d.Weight
			if w <= 0 {
				w = weights[d.Name]
			}
			if w <= 0 {
				w = 1
			}
			totalWeight += w
			weightedSum += d.Score * w
		}
		if totalWeight > 0 {
			val := weightedSum / totalWeight
			return &val
		}
	}
	return explicit
}

func normalizeVerdict(v string) Status {
	switch strings.ToUpper(strings.TrimSpace(v)) {
	case "PASS", "PASSED", "OK":
		return StatusPass
	case "FAIL", "FAILED":
		return StatusFail
	default:
		return ""
	}
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func extractTextFromOutput(raw string) string {
	var texts []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		if msg, ok := obj["message"].(map[string]any); ok {
			if role, _ := msg["role"].(string); role == "assistant" {
				if t := collectContentText(msg["content"]); t != "" {
					texts = append(texts, t)
				}
			}
		}
		if item, ok := obj["item"].(map[string]any); ok {
			if itemType, _ := item["type"].(string); itemType == "agent_message" {
				if t, ok := item["text"].(string); ok && t != "" {
					texts = append(texts, t)
				}
			}
		}
		if obj["type"] == "result" {
			if t, ok := obj["result"].(string); ok && t != "" {
				texts = append(texts, t)
			}
		}
		if t, ok := obj["text"].(string); ok && t != "" {
			texts = append(texts, t)
		}
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n")
	}
	return ""
}

func extractTextFromContinueJSON(raw string) string {
	var envelope struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(raw), &envelope) == nil && len(envelope.Messages) > 0 {
		for i := len(envelope.Messages) - 1; i >= 0; i-- {
			if envelope.Messages[i].Role == "assistant" {
				if t := collectContentText(envelope.Messages[i].Content); t != "" {
					return t
				}
			}
		}
	}
	return extractTextFromOutput(raw)
}

func collectContentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if block, ok := item.(map[string]any); ok {
				if block["type"] == "text" {
					if t, ok := block["text"].(string); ok && t != "" {
						parts = append(parts, t)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
