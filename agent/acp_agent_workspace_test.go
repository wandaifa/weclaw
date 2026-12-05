package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func newSharedTestAgent(t *testing.T) *ACPAgent {
	t.Helper()
	return NewACPAgent(ACPAgentConfig{
		Command: "codex", Args: []string{"app-server", "--listen", "stdio://"},
		Cwd: t.TempDir(), Env: map[string]string{"CODEX_HOME": t.TempDir()},
		RestrictToWorkspace: true,
	})
}

// Echo the fields reported by the app-server after it applies the requested profile.
func sharedThreadReply(params map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"thread":                  map[string]string{"id": "thread-1"},
		"activePermissionProfile": map[string]interface{}{"id": params["permissions"]},
		"approvalPolicy":          params["approvalPolicy"],
		"cwd":                     params["cwd"],
		"runtimeWorkspaceRoots":   params["runtimeWorkspaceRoots"],
	}
}

func TestSharedCodexWorkspaceRequests(t *testing.T) {
	for _, tc := range []struct {
		level SandboxLevel
		want  string
	}{
		{SandboxReadOnly, "weclaw-read-only"},
		{SandboxWorkspaceWrite, "weclaw-workspace-write"},
	} {
		t.Run(string(tc.level), func(t *testing.T) {
			a := newSharedTestAgent(t)
			a.started = true
			dir := t.TempDir()
			canonicalDir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			a.SetConversationPolicy("user", ConversationPolicy{Level: tc.level, Cwd: dir})
			a.rpcCall = func(_ context.Context, method string, raw interface{}) (json.RawMessage, error) {
				params := raw.(map[string]interface{})
				if params["permissions"] != tc.want || params["approvalPolicy"] != "never" || params["cwd"] != canonicalDir ||
					!reflect.DeepEqual(params["runtimeWorkspaceRoots"], []string{canonicalDir}) {
					return nil, fmt.Errorf("%s sent incorrect workspace permissions: %v", method, params)
				}
				for _, forbidden := range []string{"sandbox", "sandboxPolicy"} {
					if _, ok := params[forbidden]; ok {
						return nil, fmt.Errorf("%s unexpectedly sent %s", method, forbidden)
					}
				}
				switch method {
				case "thread/start":
					return json.Marshal(sharedThreadReply(params))
				case "turn/start":
					if params["threadId"] != "thread-1" {
						return nil, errors.New("unexpected thread")
					}
					a.dispatchToTurnCh("thread-1", &codexTurnEvent{Kind: "completed", Text: "ok"})
					return json.RawMessage("{}"), nil
				default:
					return nil, fmt.Errorf("unexpected method %s", method)
				}
			}
			ctx := context.Background()
			if _, err := a.ResetSession(ctx, "user"); err != nil {
				t.Fatal(err)
			}
			if got, err := a.Chat(ctx, "user", "test"); got != "ok" || err != nil {
				t.Fatalf("text turn: %q, %v", got, err)
			}
			if got, err := a.ChatWithImage(ctx, "user", "test", &ImageInput{MimeType: "image/png", Data: []byte{0}}); got != "ok" || err != nil {
				t.Fatalf("image turn: %q, %v", got, err)
			}
		})
	}
}

func TestSharedCodexRejectsLinkedWorkspace(t *testing.T) {
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	if err := os.MkdirAll(filepath.Join(actual, "user"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{link, filepath.Join(link, "user")} {
		if _, err := sharedCodexWorkspace(workspace); err == nil {
			t.Errorf("accepted linked workspace %q", workspace)
		}
	}
}

func TestCodexAppServerStartupEnvironment(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "synthetic")
	t.Setenv("SSH_AUTH_SOCK", "synthetic")
	t.Setenv("CODEX_TEST_PARENT_ONLY", "synthetic")
	t.Setenv("HTTPS_PROXY", "http://parent.invalid:80")
	t.Setenv("HTTP_PROXY", "http://parent.invalid:80")
	command := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
IFS= read -r init
printf '%s\n' "$init" "${OPENAI_API_KEY+x}${SSH_AUTH_SOCK+x}${CODEX_TEST_PARENT_ONLY+x}" "$HTTPS_PROXY" "$HTTP_PROXY" > "$WECLAW_TEST_CAPTURE"
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{}}'
while IFS= read -r line; do :; done
`
	if err := os.WriteFile(command, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			dir := t.TempDir()
			capture := filepath.Join(dir, "capture")
			a := NewACPAgent(ACPAgentConfig{
				Command: command, Args: []string{"app-server"}, Cwd: dir, RestrictToWorkspace: shared,
				Env: map[string]string{"HOME": dir, "CODEX_HOME": dir, "WECLAW_TEST_CAPTURE": capture, "HTTP_PROXY": "http://configured.invalid:80"},
			})
			if err := a.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Stop)
			b, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
			if len(lines) != 4 {
				t.Fatalf("expected four captured fields, got %d", len(lines))
			}
			var handshake struct {
				Params struct {
					Capabilities map[string]bool `json:"capabilities"`
				} `json:"params"`
			}
			if err := json.Unmarshal([]byte(lines[0]), &handshake); err != nil {
				t.Fatal(err)
			}
			wantParent := "xxx"
			if shared {
				wantParent = ""
			}
			if handshake.Params.Capabilities["experimentalApi"] != shared || lines[1] != wantParent ||
				lines[2] != "http://parent.invalid:80" || lines[3] != "http://configured.invalid:80" {
				t.Fatal("initialize capabilities or inherited process environment differ from expected")
			}
		})
	}
}

func TestSharedCodexRejectsInvalidWorkspacePolicy(t *testing.T) {
	a := newSharedTestAgent(t)
	a.started = true
	a.rpcCall = func(context.Context, string, interface{}) (json.RawMessage, error) {
		t.Fatal("invalid workspace reached app-server")
		return nil, nil
	}
	if _, err := a.ResetSession(context.Background(), "unknown"); err == nil {
		t.Fatal("missing policy used agent cwd")
	}
	for _, tc := range []ConversationPolicy{
		{Level: SandboxReadOnly}, {Level: SandboxWorkspaceWrite, Cwd: "relative"},
		{Level: SandboxReadOnly, Cwd: "/"}, {Level: SandboxReadOnly, Cwd: "/workspace/../other"},
		{Level: SandboxFullAccess, Cwd: t.TempDir()}, {Level: SandboxLevel("unknown"), Cwd: t.TempDir()},
	} {
		a.SetConversationPolicy("user", tc)
		if _, err := a.Chat(context.Background(), "user", "test"); err == nil {
			t.Fatalf("accepted invalid policy %+v", tc)
		}
	}
}

func TestSharedCodexRejectsUnconfirmedThread(t *testing.T) {
	a := newSharedTestAgent(t)
	a.started = true
	dir := t.TempDir()
	a.SetConversationPolicy("user", ConversationPolicy{Level: SandboxReadOnly, Cwd: dir})
	for field, unexpected := range map[string]interface{}{
		"activePermissionProfile": map[string]string{"id": ":workspace"},
		"runtimeWorkspaceRoots":   []string{dir, a.cwd}, "cwd": a.cwd, "approvalPolicy": "on-request",
	} {
		for _, value := range []interface{}{nil, unexpected} {
			a.rpcCall = func(_ context.Context, method string, raw interface{}) (json.RawMessage, error) {
				if method != "thread/start" {
					t.Errorf("unconfirmed thread reached %s", method)
					return nil, errors.New("unexpected method")
				}
				reply := sharedThreadReply(raw.(map[string]interface{}))
				reply[field] = value
				return json.Marshal(reply)
			}
			if _, err := a.Chat(context.Background(), "user", "test"); err == nil || len(a.threads) != 0 {
				t.Fatalf("accepted thread with %s=%v", field, value)
			}
		}
	}
}

func TestSharedCodexGeneratedImagesDir(t *testing.T) {
	a := newSharedTestAgent(t)
	for _, id := range []string{"", ".", "..", "../other", "nested/other", "/root", `nested\other`} {
		a.threads["user"] = id
		if dir := a.GeneratedImagesDir("user"); dir != "" {
			t.Errorf("unsafe directory %q for thread %q", dir, id)
		}
	}
	a.threads["user"] = "thread-1"
	want := filepath.Join(a.env["CODEX_HOME"], "generated_images", "thread-1")
	if dir := a.GeneratedImagesDir("user"); dir != want {
		t.Errorf("got %q, want %q", dir, want)
	}
	if dir := a.GeneratedImagesDir("unknown"); dir != "" {
		t.Errorf("unknown user's images dir = %q", dir)
	}
}

func TestSharedCodexRoutesEventsOnlyToTheirThread(t *testing.T) {
	a := newSharedTestAgent(t)
	userTurn := make(chan *codexTurnEvent, 4)
	a.turnCh["user-thread"] = userTurn
	a.handleCodexDelta(json.RawMessage(`{"msg":{"delta":"unexpected"},"conversationId":"other-thread"}`))
	a.handleCodexTurnEvent("turn/completed", json.RawMessage(`{"threadId":""}`))
	a.handleCodexItemDelta(json.RawMessage(`{"threadId":"user-thread","delta":"expected"}`))
	if len(userTurn) != 1 || (<-userTurn).Delta != "expected" {
		t.Fatal("shared Codex misrouted a thread event")
	}
}
