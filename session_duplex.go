package nltest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	smsdk "github.com/ArcheMind/sessionman/sdk"
	smsession "github.com/ArcheMind/sessionman/sdk/session"
)

// ContextUsage reports provider-measured single-turn request-context token usage.
// When Available is false, callers must not treat an estimator as measured context.
type ContextUsage struct {
	Tokens    int    `json:"tokens,omitempty"`
	Available bool   `json:"available"`
	Source    string `json:"source"`
}

// SteerResult reports the outcome of a live mid-turn steer attempt.
type SteerResult struct {
	Delivered   bool   `json:"delivered"`
	Disposition string `json:"disposition"`
	Error       string `json:"error,omitempty"`
}

// SteerableSession represents an active agent turn that can receive live mid-turn steers.
type SteerableSession interface {
	Steer(ctx context.Context, message string) SteerResult
}

// SessionExecutor is an optional Executor extension supporting live mid-turn
// steering via an onStart callback invoked once the prompt is accepted.
type SessionExecutor interface {
	Executor
	ExecuteWithSession(ctx context.Context, req ExecRequest, onStart func(SteerableSession)) (ExecResponse, error)
}

type turnSink struct {
	mu          sync.Mutex
	rawLines    []string
	liveUsage   ContextUsage
	liveSID     string
	onLiveUsage func(ContextUsage)
}

func (s *turnSink) reset(initialSID string, onLiveUsage func(ContextUsage)) {
	s.mu.Lock()
	s.rawLines = nil
	s.liveUsage = ContextUsage{}
	s.liveSID = initialSID
	s.onLiveUsage = onLiveUsage
	s.mu.Unlock()
}

func (s *turnSink) snapshot() (raw string, lines []string, usage ContextUsage, sid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.rawLines, "\n"), append([]string(nil), s.rawLines...), s.liveUsage, s.liveSID
}

type sdkSteerableHandle struct {
	sess *smsession.Handle
	sink *turnSink
}

func (h *sdkSteerableHandle) Close() error {
	return h.sess.Close()
}

func (h *sdkSteerableHandle) Steer(ctx context.Context, message string) SteerResult {
	if strings.TrimSpace(message) == "" {
		return SteerResult{Disposition: "unsupported", Error: "empty steer message"}
	}
	disp, err := h.sess.Steer(ctx, message)
	if err != nil {
		return SteerResult{Delivered: false, Disposition: "error", Error: err.Error()}
	}
	return SteerResult{
		Delivered:   disp == smsdk.Steered,
		Disposition: disp,
	}
}

// ExecuteWithSession runs a turn over a persistent sessionman/sdk/session.Handle,
// supporting live mid-turn Steer, real-time OnUsage/OnLine tracking, and
// same-generation session reuse.
func (e SDKExecutor) ExecuteWithSession(ctx context.Context, req ExecRequest, onStart func(SteerableSession)) (ExecResponse, error) {
	agent := req.Agent
	if agent == "" {
		agent = e.DefaultAgent
	}
	if agent == "" {
		agent = "pi"
	}

	var handle *sdkSteerableHandle
	reused := false
	if existing, ok := req.PersistentSession.(*sdkSteerableHandle); ok && existing != nil {
		handle = existing
		reused = true
		handle.sink.reset(req.SessionID, req.OnLiveUsage)
	} else {
		sink := &turnSink{liveSID: req.SessionID, onLiveUsage: req.OnLiveUsage}
		sess, err := smsession.Open(smsdk.TurnRequest{
			Agent:   agent,
			Cwd:     req.WorkDir,
			Model:   req.Model,
			Mode:    req.Mode,
			Session: req.SessionID,
			OnLine: func(line string) {
				sink.mu.Lock()
				sink.rawLines = append(sink.rawLines, line)
				sink.mu.Unlock()
			},
			OnSession: func(id string) {
				if id == "" {
					return
				}
				sink.mu.Lock()
				sink.liveSID = id
				sink.mu.Unlock()
			},
			OnUsage: func(u json.RawMessage) {
				if parsed, ok := parseProviderUsageJSON(agent, u, agent+".live"); ok {
					sink.mu.Lock()
					sink.liveUsage = parsed
					cb := sink.onLiveUsage
					sink.mu.Unlock()
					if cb != nil {
						cb(parsed)
					}
				}
			},
		})
		if err != nil {
			return ExecResponse{Verdict: StatusError, Summary: err.Error()}, err
		}
		if sid, err := sess.Start(ctx); err != nil {
			_ = sess.Close()
			return ExecResponse{Verdict: StatusError, Summary: err.Error()}, err
		} else if sid != "" {
			sink.mu.Lock()
			sink.liveSID = sid
			sink.mu.Unlock()
		}
		handle = &sdkSteerableHandle{sess: sess, sink: sink}
	}

	res, err := handle.sess.Turn(ctx, req.Prompt, func() {
		if onStart != nil {
			onStart(handle)
		}
	})

	raw, capturedLines, capturedUsage, capturedSID := handle.sink.snapshot()
	procPID := handle.sess.PID()

	if res.SessionID != "" {
		capturedSID = res.SessionID
	}

	if err != nil {
		_ = handle.Close()
		return ExecResponse{Verdict: StatusError, Summary: err.Error(), Raw: raw, SessionID: capturedSID, ProcessPID: procPID}, err
	}
	if res.Cancelled {
		_ = handle.Close()
		return ExecResponse{Verdict: StatusError, Summary: "agent turn cancelled", Raw: raw, SessionID: capturedSID, ProcessPID: procPID}, fmt.Errorf("%s turn cancelled", agent)
	}
	if res.Failure != "" {
		_ = handle.Close()
		return ExecResponse{Verdict: StatusError, Summary: res.Failure, Raw: raw, SessionID: capturedSID, ProcessPID: procPID}, fmt.Errorf("%s turn failed: %s", agent, res.Failure)
	}

	text := strings.TrimSpace(res.Text)
	if text == "" {
		text = extractTextFromOutput(raw)
	}
	_ = reused
	resp := parseVerdict(text, req.Rule.Judgment)
	resp.SessionID = capturedSID
	resp.ProcessPID = procPID
	resp.PersistentSession = handle
	if capturedUsage.Available {
		resp.Usage = capturedUsage
	} else {
		resp.Usage = resolveNativeContextUsage(agent, capturedLines, res.Usage)
	}
	return resp, nil
}

// resolveNativeContextUsage extracts single-turn request-context token usage
// from provider-specific raw usage payloads or live stream lines.
// Never synthesizes an estimate when real usage is absent.
func resolveNativeContextUsage(agent string, rawLines []string, sdkUsage json.RawMessage) ContextUsage {
	if len(sdkUsage) > 0 && string(bytes.TrimSpace(sdkUsage)) != "null" {
		if u, ok := parseProviderUsageJSON(agent, sdkUsage, "sdk.turn_result"); ok {
			return u
		}
	}

	for i := len(rawLines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(rawLines[i])
		if line == "" {
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		if uRaw, ok := obj["usage"]; ok {
			if u, ok := parseProviderUsageJSON(agent, uRaw, agent+".stream.usage"); ok {
				return u
			}
		}
		if msgRaw, ok := obj["message"]; ok {
			var msg struct {
				Role       string          `json:"role"`
				StopReason string          `json:"stopReason"`
				Usage      json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(msgRaw, &msg) == nil && msg.Role == "assistant" && msg.StopReason != "aborted" && msg.StopReason != "error" && len(msg.Usage) > 0 {
				if u, ok := parseProviderUsageJSON(agent, msg.Usage, "pi.stream.assistant.usage"); ok {
					return u
				}
			}
		}
	}

	return ContextUsage{Available: false, Source: "unavailable"}
}

func parseProviderUsageJSON(agent string, raw json.RawMessage, prefix string) (ContextUsage, bool) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || len(m) == 0 {
		return ContextUsage{}, false
	}

	intVal := func(keys ...string) (int, bool) {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if f, ok := v.(float64); ok {
					return int(f), true
				}
			}
		}
		return 0, false
	}

	switch agent {
	case "pi":
		if total, ok := intVal("totalTokens"); ok && total > 0 {
			return ContextUsage{Tokens: total, Available: true, Source: prefix + "(pi.totalTokens)"}, true
		}
		in, okIn := intVal("input")
		cr, _ := intVal("cacheRead")
		cw, _ := intVal("cacheWrite")
		out, _ := intVal("output")
		if okIn && in+cr+cw+out > 0 {
			return ContextUsage{Tokens: in + cr + cw + out, Available: true, Source: prefix + "(pi.input+cache+output)"}, true
		}
	case "claude":
		in, okIn := intVal("input_tokens")
		cr, _ := intVal("cache_read_input_tokens")
		cw, _ := intVal("cache_creation_input_tokens")
		out, _ := intVal("output_tokens")
		if okIn && in+cr+cw+out > 0 {
			return ContextUsage{Tokens: in + cr + cw + out, Available: true, Source: prefix + "(claude.result.usage)"}, true
		}
	case "codex":
		if total, ok := intVal("totalTokens", "total_tokens"); ok && total > 0 {
			return ContextUsage{Tokens: total, Available: true, Source: prefix + "(codex.tokenUsage.last)"}, true
		}
		in, okIn := intVal("inputTokens", "input_tokens")
		out, _ := intVal("outputTokens", "output_tokens")
		// cachedInputTokens is a subset of inputTokens; do not add it again.
		if okIn && in+out > 0 {
			return ContextUsage{Tokens: in + out, Available: true, Source: prefix + "(codex.tokenUsage.last.input+output)"}, true
		}
	}

	if total, ok := intVal("totalTokens", "total_tokens"); ok && total > 0 {
		return ContextUsage{Tokens: total, Available: true, Source: prefix + ".totalTokens"}, true
	}
	if in, ok := intVal("input", "input_tokens", "inputTokens"); ok && in > 0 {
		out, _ := intVal("output", "output_tokens", "outputTokens")
		return ContextUsage{Tokens: in + out, Available: true, Source: prefix + ".input+output"}, true
	}
	return ContextUsage{}, false
}
