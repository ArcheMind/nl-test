package nltest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveExecutor(t *testing.T) {
	for _, name := range []string{"", "auto", "sdk"} {
		ex, err := ResolveExecutor(name, "pi")
		if err != nil {
			t.Fatalf("ResolveExecutor(%q) error: %v", name, err)
		}
		if _, ok := ex.(SDKExecutor); !ok {
			t.Fatalf("ResolveExecutor(%q) = %T, want SDKExecutor", name, ex)
		}
	}
	ex, err := ResolveExecutor("sm", "pi")
	if err != nil {
		t.Fatalf("ResolveExecutor(sm) error: %v", err)
	}
	if _, ok := ex.(SMExecutor); !ok {
		t.Fatalf("ResolveExecutor(sm) = %T, want SMExecutor", ex)
	}
	if _, err := ResolveExecutor("invalid", "pi"); err == nil {
		t.Fatal("expected error for unknown executor")
	}
}

func TestSDKExecutorAGYACP(t *testing.T) {
	dir := t.TempDir()
	mockBin := filepath.Join(dir, "agy")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"VERDICT: PASS"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// SDK spawns now carry an isolated config dir under HOME.
	t.Setenv("HOME", t.TempDir())

	resp, err := (SDKExecutor{}).Execute(context.Background(), ExecRequest{
		Agent:   "agy",
		Model:   "gemini-flash",
		WorkDir: dir,
		Prompt:  "verify",
	})
	if err != nil {
		t.Fatalf("SDKExecutor.Execute failed: %v", err)
	}
	if resp.Verdict != StatusPass {
		t.Fatalf("got verdict=%s summary=%q, want PASS", resp.Verdict, resp.Summary)
	}
}

func TestExtractTextFromOutputFormats(t *testing.T) {
	codexOut := `{"type":"item.completed","item":{"type":"agent_message","text":"VERDICT: PASS"}}`
	if got := extractTextFromOutput(codexOut); got != "VERDICT: PASS" {
		t.Fatalf("codex extract got %q", got)
	}
	claudeOut := `{"type":"result","result":"VERDICT: PASS"}`
	if got := extractTextFromOutput(claudeOut); got != "VERDICT: PASS" {
		t.Fatalf("claude extract got %q", got)
	}
}

func TestSMTurnRequestUsesIsolatedConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".local", "state", "nl-test", "config")

	req := ExecRequest{WorkDir: home, Model: "deepseek/deepseek-flash", Mode: "yolo", SessionID: "s1"}
	turn, err := smTurnRequest("pi", req)
	if err != nil {
		t.Fatalf("smTurnRequest: %v", err)
	}
	if turn.ConfigDir != want {
		t.Fatalf("ConfigDir = %q, want %q", turn.ConfigDir, want)
	}
	if turn.Agent != "pi" || turn.Model != req.Model || turn.Mode != req.Mode || turn.Session != req.SessionID || turn.Cwd != req.WorkDir {
		t.Fatalf("request fields not carried: %+v", turn)
	}
	entries, err := os.ReadDir(want)
	if err != nil {
		t.Fatalf("config dir not created: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("config dir not empty: %v", entries)
	}
}

func TestSMTurnRequestFailsWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := smTurnRequest("pi", ExecRequest{}); err == nil {
		t.Fatal("expected error when HOME is unresolvable")
	}
}
