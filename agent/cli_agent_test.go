package agent

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestBuildClaudeArgsOwnerNoOverride(t *testing.T) {
	got := buildClaudeArgs("hi", "sonnet", "", nil, PersonaOverride{}, "", false)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--model", "sonnet"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeArgsNonOwnerOverrideEnablesSafeMode(t *testing.T) {
	override := PersonaOverride{SafeMode: true, SystemPrompt: "你是通用助手"}
	got := buildClaudeArgs("hi", "", "", nil, override, "", false)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--safe-mode", "--append-system-prompt", "你是通用助手"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeArgsCombinesConfiguredAndOverridePrompt(t *testing.T) {
	override := PersonaOverride{SystemPrompt: "脱敏人格"}
	got := buildClaudeArgs("hi", "", "配置的提示", nil, override, "", false)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--append-system-prompt", "配置的提示\n\n脱敏人格"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeArgsResumesSession(t *testing.T) {
	got := buildClaudeArgs("hi", "", "", []string{"--dangerously-skip-permissions"}, PersonaOverride{}, "sess-123", true)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--resume", "sess-123"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v", got, want)
	}
}

// TestBuildClaudeArgsFullToolAccessSkipsExtraArgs is a regression test for
// the session-watch feature (2026-07-25): the owner needs Bash access on
// the "claude" CLI backend to run scripts/session_confirm.py, so
// PersonaOverride.FullToolAccess must cause the configured
// --disallowedTools/--allowedTools extraArgs to be omitted entirely.
// It must ALSO add --dangerously-skip-permissions: a real invocation
// confirmed that lifting the tool allowlist alone still leaves Bash behind
// Claude Code's own interactive "requires approval" prompt, which is a dead
// end in this non-interactive `-p` subprocess (no TTY to click yes).
func TestBuildClaudeArgsFullToolAccessSkipsExtraArgs(t *testing.T) {
	extraArgs := []string{"--disallowedTools", "Bash Write Edit NotebookEdit Read Glob Grep", "--allowedTools", "WebSearch WebFetch"}
	got := buildClaudeArgs("hi", "", "", extraArgs, PersonaOverride{FullToolAccess: true}, "", false)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v (extraArgs must be omitted, --dangerously-skip-permissions must be present)", got, want)
	}
}

// TestBuildClaudeArgsWithoutFullToolAccessKeepsExtraArgs locks in that the
// default (zero-value) PersonaOverride — what every non-owner conversation
// gets — still includes the configured extraArgs unchanged and never gets
// --dangerously-skip-permissions (the exact `want` slice below has neither
// extra nor missing flags), so the FullToolAccess addition cannot silently
// loosen non-owner restrictions.
func TestBuildClaudeArgsWithoutFullToolAccessKeepsExtraArgs(t *testing.T) {
	extraArgs := []string{"--disallowedTools", "Bash Write Edit NotebookEdit Read Glob Grep", "--allowedTools", "WebSearch WebFetch"}
	got := buildClaudeArgs("hi", "", "", extraArgs, PersonaOverride{}, "", false)
	want := []string{"-p", "hi", "--output-format", "stream-json", "--verbose", "--disallowedTools", "Bash Write Edit NotebookEdit Read Glob Grep", "--allowedTools", "WebSearch WebFetch"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeArgs() = %#v, want %#v", got, want)
	}
}

// TestBuildClaudeImageArgsZeroOverride exercises buildClaudeImageArgs with a
// zero-value PersonaOverride (renamed from ...OwnerNoOverride: at the
// handler level the owner now always gets a non-zero override —
// {FullToolAccess: true} — so "owner" and "no override" are no longer the
// same case; this test is purely about the zero-value behavior).
func TestBuildClaudeImageArgsZeroOverride(t *testing.T) {
	got := buildClaudeImageArgs("sonnet", "", nil, PersonaOverride{}, "", false)
	want := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--model", "sonnet"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeImageArgs() = %#v, want %#v", got, want)
	}
}

// TestBuildClaudeImageArgsFullToolAccess locks in that the owner's
// FullToolAccess grant (skip extraArgs, add --dangerously-skip-permissions)
// applies to the image-turn arg builder too, not just the text-turn one —
// both funnel through appendClaudeCommonArgs, but this pins it explicitly
// rather than leaving it only transitively covered.
func TestBuildClaudeImageArgsFullToolAccess(t *testing.T) {
	extraArgs := []string{"--disallowedTools", "Bash Write Edit NotebookEdit Read Glob Grep", "--allowedTools", "WebSearch WebFetch"}
	got := buildClaudeImageArgs("", "", extraArgs, PersonaOverride{FullToolAccess: true}, "", false)
	want := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeImageArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeImageArgsNonOwnerOverrideEnablesSafeMode(t *testing.T) {
	override := PersonaOverride{SafeMode: true, SystemPrompt: "你是通用助手"}
	got := buildClaudeImageArgs("", "", nil, override, "", false)
	want := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--safe-mode", "--append-system-prompt", "你是通用助手"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeImageArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeImageArgsResumesSession(t *testing.T) {
	got := buildClaudeImageArgs("", "", nil, PersonaOverride{}, "sess-123", true)
	want := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--resume", "sess-123"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildClaudeImageArgs() = %#v, want %#v", got, want)
	}
}

func TestBuildClaudeImageStdinIncludesTextAndBase64Image(t *testing.T) {
	got, err := buildClaudeImageStdin("请识别这张图片", &ImageInput{MimeType: "image/png", Data: []byte("fake-png-bytes")})
	if err != nil {
		t.Fatalf("buildClaudeImageStdin: %v", err)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("stdin payload should end with a newline (one NDJSON line), got %q", got)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(got)), &decoded); err != nil {
		t.Fatalf("stdin payload is not valid JSON: %v (payload=%q)", err, got)
	}
	if decoded["type"] != "user" {
		t.Fatalf("top-level type = %v, want \"user\" (matches the shape empirically verified against a real claude process on 2026-07-24)", decoded["type"])
	}
	message, ok := decoded["message"].(map[string]interface{})
	if !ok || message["role"] != "user" {
		t.Fatalf("message.role = %v, want \"user\"", message["role"])
	}
	content, ok := message["content"].([]interface{})
	if !ok || len(content) != 2 {
		t.Fatalf("message.content = %v, want a 2-element array (text block + image block)", message["content"])
	}
	textBlock := content[0].(map[string]interface{})
	if textBlock["type"] != "text" || textBlock["text"] != "请识别这张图片" {
		t.Fatalf("content[0] = %+v, want text block with the given message", textBlock)
	}
	imageBlock := content[1].(map[string]interface{})
	if imageBlock["type"] != "image" {
		t.Fatalf("content[1].type = %v, want \"image\"", imageBlock["type"])
	}
	source, ok := imageBlock["source"].(map[string]interface{})
	if !ok || source["type"] != "base64" || source["media_type"] != "image/png" {
		t.Fatalf("content[1].source = %+v, want base64/image/png", imageBlock["source"])
	}
	wantData := base64.StdEncoding.EncodeToString([]byte("fake-png-bytes"))
	if source["data"] != wantData {
		t.Fatalf("content[1].source.data = %v, want %v", source["data"], wantData)
	}
}

func TestSetPersonaOverrideIsPerConversation(t *testing.T) {
	a := NewCLIAgent(CLIAgentConfig{Name: "claude", Command: "claude"})
	a.SetPersonaOverride("user-a", PersonaOverride{SystemPrompt: "A"})
	a.SetPersonaOverride("user-b", PersonaOverride{SystemPrompt: "B"})

	a.mu.Lock()
	gotA := a.personas["user-a"]
	gotB := a.personas["user-b"]
	a.mu.Unlock()

	if gotA.SystemPrompt != "A" || gotB.SystemPrompt != "B" {
		t.Fatalf("personas not stored independently: a=%+v b=%+v", gotA, gotB)
	}
}

func TestCLIAgentSetModelConfigUpdatesModelUsedByNextSpawn(t *testing.T) {
	a := NewCLIAgent(CLIAgentConfig{Name: "claude", Command: "claude", Model: "sonnet"})

	// reasoningEffort is accepted (satisfies agent.ModelConfigurableAgent) but
	// claude's CLI has no reasoning-effort concept, so it's just ignored.
	a.SetModelConfig("opus", "high")

	a.mu.Lock()
	got := a.model
	a.mu.Unlock()
	if got != "opus" {
		t.Fatalf("model = %q, want opus", got)
	}
}

func TestBuildClaudeImagesStdinIncludesTextAndAllImagesInOrder(t *testing.T) {
	got, err := buildClaudeImagesStdin("对比这两张图", []*ImageInput{
		{MimeType: "image/png", Data: []byte("img-1")},
		nil,
		{MimeType: "image/jpeg", Data: []byte("img-2")},
	})
	if err != nil {
		t.Fatalf("buildClaudeImagesStdin: %v", err)
	}
	var decoded struct {
		Message struct {
			Content []claudeImageContentBlock `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(got)), &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.Message.Content) != 3 {
		t.Fatalf("content len = %d, want 3 (1 text + 2 images)", len(decoded.Message.Content))
	}
	if decoded.Message.Content[0].Text != "对比这两张图" {
		t.Fatalf("text = %q", decoded.Message.Content[0].Text)
	}
	if decoded.Message.Content[1].Source.MediaType != "image/png" ||
		decoded.Message.Content[1].Source.Data != base64.StdEncoding.EncodeToString([]byte("img-1")) {
		t.Fatalf("first image = %+v", decoded.Message.Content[1])
	}
	if decoded.Message.Content[2].Source.MediaType != "image/jpeg" ||
		decoded.Message.Content[2].Source.Data != base64.StdEncoding.EncodeToString([]byte("img-2")) {
		t.Fatalf("second image = %+v", decoded.Message.Content[2])
	}
}
