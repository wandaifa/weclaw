package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeClaudeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-claude.sh")
	script := "#!/bin/sh\nset -eu\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude script: %v", err)
	}
	return path
}

func TestCLIAgentPersistsAndResumesSessionAcrossRestart(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	argsLog := filepath.Join(t.TempDir(), "args.log")

	cmdPath := writeFakeClaudeScript(t, `
printf '%s\n' "$*" >> "`+argsLog+`"
echo '{"type":"result","session_id":"sess-persist-1","result":"ok-reply"}'
`)

	override := PersonaOverride{FullToolAccess: true}

	a1 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	a1.SetPersonaOverride("owner-1", override)

	reply, err := a1.Chat(context.Background(), "owner-1", "first turn")
	if err != nil {
		t.Fatalf("first Chat: %v", err)
	}
	if reply != "ok-reply" {
		t.Fatalf("first reply = %q, want ok-reply", reply)
	}

	// Simulate restart: new CLIAgent reading the same sessions file.
	a2 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	a2.SetPersonaOverride("owner-1", override)

	if _, err := a2.Chat(context.Background(), "owner-1", "second turn"); err != nil {
		t.Fatalf("second Chat: %v", err)
	}

	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 invocations, got %d: %q", len(lines), string(raw))
	}
	if strings.Contains(lines[0], "--resume") {
		t.Fatalf("first invocation should not pass --resume: %q", lines[0])
	}
	if !strings.Contains(lines[1], "--resume sess-persist-1") {
		t.Fatalf("second invocation should resume persisted session, got: %q", lines[1])
	}
}

func TestCLIAgentResetSessionRemovesPersistedEntry(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	argsLog := filepath.Join(t.TempDir(), "args.log")

	cmdPath := writeFakeClaudeScript(t, `
printf '%s\n' "$*" >> "`+argsLog+`"
echo '{"type":"result","session_id":"sess-reset-1","result":"ok"}'
`)

	a1 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	if _, err := a1.Chat(context.Background(), "user-1", "hi"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if _, err := a1.ResetSession(context.Background(), "user-1"); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}

	a2 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	if _, err := a2.Chat(context.Background(), "user-1", "after reset"); err != nil {
		t.Fatalf("Chat after reset: %v", err)
	}

	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 invocations, got %d", len(lines))
	}
	if strings.Contains(lines[1], "--resume") {
		t.Fatalf("invocation after ResetSession should not pass --resume, got: %q", lines[1])
	}
}

func TestCLIAgentDiscardsPersistedSessionWhenPolicyChanges(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	argsLog := filepath.Join(t.TempDir(), "args.log")

	cmdPath := writeFakeClaudeScript(t, `
printf '%s\n' "$*" >> "`+argsLog+`"
echo '{"type":"result","session_id":"sess-old-persona","result":"ok"}'
`)

	a1 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	a1.SetPersonaOverride("guest-1", PersonaOverride{SafeMode: true, SystemPrompt: "persona-A"})
	if _, err := a1.Chat(context.Background(), "guest-1", "hello"); err != nil {
		t.Fatalf("first Chat: %v", err)
	}

	// Restart and switch persona/policy for the same conversation ID.
	a2 := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	a2.SetPersonaOverride("guest-1", PersonaOverride{SafeMode: true, SystemPrompt: "persona-B"})
	if _, err := a2.Chat(context.Background(), "guest-1", "hello again"); err != nil {
		t.Fatalf("second Chat: %v", err)
	}

	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 invocations, got %d", len(lines))
	}
	if strings.Contains(lines[1], "--resume") {
		t.Fatalf("policy change must discard cached session instead of resuming: %q", lines[1])
	}
}

func TestCLIAgentRetriesFreshSessionWhenPersistedSessionIsMissing(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	argsLog := filepath.Join(t.TempDir(), "args.log")

	// Seed a stale session matching the current policy hash.
	override := PersonaOverride{FullToolAccess: true}
	seed := map[string]map[string]persistedCLISession{
		"claude": {
			"owner-1": {
				SessionID:  "sess-stale",
				PolicyHash: claudePolicyHash("", nil, override),
			},
		},
	}
	seedBytes, err := json.Marshal(seed)
	if err != nil {
		t.Fatalf("marshal seed: %v", err)
	}
	if err := os.WriteFile(sessionsPath, seedBytes, 0o600); err != nil {
		t.Fatalf("write seed: %v", err)
	}

	cmdPath := writeFakeClaudeScript(t, `
printf '%s\n' "$*" >> "`+argsLog+`"
case "$*" in
  *"--resume sess-stale"*)
    echo "No conversation found with session ID: sess-stale" >&2
    exit 1
    ;;
  *)
    echo '{"type":"result","session_id":"sess-fresh","result":"recovered-ok"}'
    ;;
esac
`)

	a := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	a.SetPersonaOverride("owner-1", override)

	reply, err := a.Chat(context.Background(), "owner-1", "recover please")
	if err != nil {
		t.Fatalf("Chat should auto-recover from missing session, got error: %v", err)
	}
	if reply != "recovered-ok" {
		t.Fatalf("reply = %q, want recovered-ok", reply)
	}

	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 invocations (stale resume + fresh retry), got %d: %q", len(lines), string(raw))
	}
	if !strings.Contains(lines[0], "--resume sess-stale") {
		t.Fatalf("first attempt should try stale session, got: %q", lines[0])
	}
	if strings.Contains(lines[1], "--resume") {
		t.Fatalf("retry should start fresh without --resume, got: %q", lines[1])
	}

	// Verify the new session was persisted on disk.
	savedBytes, err := os.ReadFile(sessionsPath)
	if err != nil {
		t.Fatalf("read saved sessions: %v", err)
	}
	var saved map[string]map[string]persistedCLISession
	if err := json.Unmarshal(savedBytes, &saved); err != nil {
		t.Fatalf("unmarshal saved sessions: %v", err)
	}
	if got := saved["claude"]["owner-1"].SessionID; got != "sess-fresh" {
		t.Fatalf("persisted session_id = %q, want sess-fresh", got)
	}
}

func TestCLIAgentPreservesOtherAgentsAndCorruptSessionsFile(t *testing.T) {
	sessionsPath := filepath.Join(t.TempDir(), "sessions.json")
	cmdPath := writeFakeClaudeScript(t, `echo '{"type":"result","session_id":"sess-a","result":"ok"}'`)

	// Pre-populate another agent entry.
	initial := map[string]map[string]persistedCLISession{
		"other-cli": {
			"u1": {SessionID: "sess-other", PolicyHash: "hash-other"},
		},
	}
	data, _ := json.Marshal(initial)
	if err := os.WriteFile(sessionsPath, data, 0o600); err != nil {
		t.Fatalf("write initial sessions: %v", err)
	}

	a := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: sessionsPath,
	})
	if _, err := a.Chat(context.Background(), "u2", "hi"); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	afterBytes, err := os.ReadFile(sessionsPath)
	if err != nil {
		t.Fatalf("read sessions: %v", err)
	}
	var after map[string]map[string]persistedCLISession
	if err := json.Unmarshal(afterBytes, &after); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if after["other-cli"]["u1"].SessionID != "sess-other" {
		t.Fatalf("other agent session was clobbered: %+v", after)
	}
	if after["claude"]["u2"].SessionID != "sess-a" {
		t.Fatalf("claude session not persisted: %+v", after)
	}

	// Corrupt the file and verify save refuses to overwrite it.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	b := NewCLIAgent(CLIAgentConfig{
		Name:         "claude",
		Command:      cmdPath,
		Cwd:          t.TempDir(),
		SessionsPath: corruptPath,
	})
	if _, err := b.Chat(context.Background(), "u3", "hi"); err != nil {
		t.Fatalf("Chat with corrupt sessions file should degrade gracefully: %v", err)
	}
	stillCorrupt, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatalf("read corrupt file: %v", err)
	}
	if string(stillCorrupt) != "{not-json" {
		t.Fatalf("corrupt file should not be overwritten, got %q", string(stillCorrupt))
	}
}
