package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/persona"
	"github.com/fastclaw-ai/weclaw/store"
)

func newTestHandler() *Handler {
	return &Handler{
		agents:       make(map[string]agent.Agent),
		userAgents:   make(map[string]string),
		permissions:  make(map[string]config.UserPermission),
		userPersonas: make(map[string]string),
		usage:        make(map[string]*dailyUsage),
	}
}

func TestAgentReplySendsWeChatMarkdown(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "test@im.bot", BaseURL: srv.URL})
	msg := ilink.WeixinMessage{FromUserID: "user@im.wechat", ContextToken: "ctx"}
	reply := "# 商品检查\n## 入库\n| 商品 | 数量 | 单价 |\n| --- | ---: | ---: |\n| 试香纸 \\| 单张 | 50 | 0.20 |"
	newTestHandler().sendReplyWithMedia(context.Background(), client, msg, "codex", reply, "test-format", 0)
	want := "# 商品检查\n\n## 1. 入库\n\n| 商品 | 数量 | 单价 |\n| --- | ---: | ---: |\n| 试香纸 ｜ 单张 | 50 | 0.20 |"
	if got := sent.snapshot(); len(got) != 1 || got[0] != want {
		t.Fatalf("sent reply = %q, want %q", got, want)
	}
}

// recordingAgent is a minimal agent.Agent test double that records every
// message it receives without doing any real work.
type recordingAgent struct {
	mu               sync.Mutex
	calls            []string
	personaOverrides map[string]agent.PersonaOverride
	model            string
	reasoningEffort  string
}

func (a *recordingAgent) Chat(_ context.Context, _ string, message string) (string, error) {
	a.mu.Lock()
	a.calls = append(a.calls, message)
	a.mu.Unlock()
	return "ok", nil
}
func (a *recordingAgent) ResetSession(_ context.Context, _ string) (string, error) { return "", nil }
func (a *recordingAgent) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "fake", Type: "fake", Model: "fake-model"}
}
func (a *recordingAgent) SetCwd(string) {}

func (a *recordingAgent) SetPersonaOverride(conversationID string, override agent.PersonaOverride) {
	a.mu.Lock()
	if a.personaOverrides == nil {
		a.personaOverrides = make(map[string]agent.PersonaOverride)
	}
	a.personaOverrides[conversationID] = override
	a.mu.Unlock()
}

func (a *recordingAgent) personaOverrideFor(conversationID string) (agent.PersonaOverride, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	override, ok := a.personaOverrides[conversationID]
	return override, ok
}

func (a *recordingAgent) SetModelConfig(model, reasoningEffort string) {
	a.mu.Lock()
	a.model = model
	a.reasoningEffort = reasoningEffort
	a.mu.Unlock()
}

func (a *recordingAgent) modelConfigSnapshot() (string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model, a.reasoningEffort
}

// ChatWithImage satisfies agent.ImageChatAgent so recordingAgent can be used
// to test handleImageMessage's dispatch — in particular, that a persona
// override is recorded (via SetPersonaOverride) BEFORE this is called, not
// just for ordinary text turns via chatWithAgent.
func (a *recordingAgent) ChatWithImage(_ context.Context, conversationID string, message string, _ *agent.ImageInput) (string, error) {
	a.mu.Lock()
	a.calls = append(a.calls, "image:"+conversationID+":"+message)
	a.mu.Unlock()
	return "ok", nil
}

func (a *recordingAgent) callsSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

// newFakeIlinkServer stubs the three iLink endpoints a normal chat turn
// touches (getconfig for the typing ticket, sendtyping, sendmessage for the
// reply) so tests can exercise HandleMessage end-to-end without hitting the
// real WeChat bot API. It records every reply text sent via sendmessage.
func newFakeIlinkServer(t *testing.T) (*httptest.Server, *sentReplies) {
	t.Helper()
	sent := &sentReplies{}
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/getconfig", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"ret": 0, "typing_ticket": "tk"})
	})
	mux.HandleFunc("/ilink/bot/sendtyping", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"ret": 0})
	})
	mux.HandleFunc("/ilink/bot/sendmessage", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendMessageRequest
		json.NewDecoder(r.Body).Decode(&req)
		text := ""
		if len(req.Msg.ItemList) > 0 && req.Msg.ItemList[0].TextItem != nil {
			text = req.Msg.ItemList[0].TextItem.Text
		}
		sent.add(text)
		json.NewEncoder(w).Encode(map[string]interface{}{"ret": 0})
	})
	return httptest.NewServer(mux), sent
}

type sentReplies struct {
	mu    sync.Mutex
	texts []string
}

func (s *sentReplies) add(text string) {
	s.mu.Lock()
	s.texts = append(s.texts, text)
	s.mu.Unlock()
}

func (s *sentReplies) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("condition not met before timeout")
	}
}

func TestParseCommand_NoPrefix(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("hello world")
	if len(names) != 0 {
		t.Errorf("expected nil names, got %v", names)
	}
	if msg != "hello world" {
		t.Errorf("expected full text, got %q", msg)
	}
}

func TestParseCommand_SlashWithAgent(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("/claude explain this code")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude], got %v", names)
	}
	if msg != "explain this code" {
		t.Errorf("expected 'explain this code', got %q", msg)
	}
}

func TestParseCommand_AtPrefix(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("@claude explain this code")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude], got %v", names)
	}
	if msg != "explain this code" {
		t.Errorf("expected 'explain this code', got %q", msg)
	}
}

func TestParseCommand_MultiAgent(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("@cc @cx hello")
	if len(names) != 2 || names[0] != "claude" || names[1] != "codex" {
		t.Errorf("expected [claude codex], got %v", names)
	}
	if msg != "hello" {
		t.Errorf("expected 'hello', got %q", msg)
	}
}

func TestParseCommand_MultiAgentDedup(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("@cc @cc hello")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude] (deduped), got %v", names)
	}
	if msg != "hello" {
		t.Errorf("expected 'hello', got %q", msg)
	}
}

func TestParseCommand_SwitchOnly(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("/claude")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude], got %v", names)
	}
	if msg != "" {
		t.Errorf("expected empty message, got %q", msg)
	}
}

func TestParseCommand_Alias(t *testing.T) {
	h := newTestHandler()
	names, msg := h.parseCommand("/cc write a function")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude] from /cc alias, got %v", names)
	}
	if msg != "write a function" {
		t.Errorf("expected 'write a function', got %q", msg)
	}
}

func TestParseCommand_CustomAlias(t *testing.T) {
	h := newTestHandler()
	h.customAliases = map[string]string{"ai": "claude", "c": "claude"}
	names, msg := h.parseCommand("/ai hello")
	if len(names) != 1 || names[0] != "claude" {
		t.Errorf("expected [claude] from custom alias, got %v", names)
	}
	if msg != "hello" {
		t.Errorf("expected 'hello', got %q", msg)
	}
}

func TestMixedCaseChatCommands(t *testing.T) {
	srv, replies := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "case@im.bot", BaseURL: srv.URL})
	h := newTestHandler()
	personal, shared := &recordingAgent{}, newSharedTestAgent(t)
	h.SetDefaultAgent("codex", personal)
	h.agents["codex-shared"] = shared
	h.SetAllowNonOwnerAgentSwitch(true)
	owner, other := config.OwnerUserIDs()[0], "other@im.wechat"
	for i, msg := range []struct{ user, text string }{
		{other, "/HELP"}, {other, "/InFo"}, {other, "/CoDeX KeepCase"}, {other, "@CODEX UserText"},
		{other, "/CX Private"}, {owner, "/Cx @CoDeX MixedCase"}, {owner, "/Unknown Text"},
	} {
		h.HandleMessage(context.Background(), client, newTestMessage(msg.user, msg.text, int64(i+1)))
		h.waitForIdle()
	}
	if out := replies.snapshot(); len(out) < 2 || !strings.Contains(out[0], "/help") || strings.Contains(out[0], "/ls") || !strings.Contains(out[1], "权限") {
		t.Fatalf("unexpected shared help or status: %q", out)
	}
	if got := shared.callsSnapshot(); !slices.Equal(got, []string{"KeepCase", "UserText", "/CX Private"}) {
		t.Fatalf("wrong shared route: %q", got)
	}
	if got := personal.callsSnapshot(); !slices.Equal(got, []string{"MixedCase", "/Unknown Text"}) {
		t.Fatalf("wrong owner route: %q", got)
	}
}

func TestResolveAlias(t *testing.T) {
	h := newTestHandler()
	tests := map[string]string{
		"cc":  "claude",
		"cx":  "codex",
		"oc":  "openclaw",
		"cs":  "cursor",
		"km":  "kimi",
		"gm":  "gemini",
		"ocd": "opencode",
	}
	for alias, want := range tests {
		got := h.resolveAlias(alias)
		if got != want {
			t.Errorf("resolveAlias(%q) = %q, want %q", alias, got, want)
		}
	}
	if got := h.resolveAlias("unknown"); got != "unknown" {
		t.Errorf("resolveAlias(unknown) = %q, want %q", got, "unknown")
	}
	h.customAliases = map[string]string{"cc": "custom-claude"}
	if got := h.resolveAlias("cc"); got != "custom-claude" {
		t.Errorf("resolveAlias(cc) with custom = %q, want custom-claude", got)
	}
}

func TestBuildHelpText(t *testing.T) {
	text := buildHelpText(true)
	if text == "" {
		t.Error("help text is empty")
	}
	if !strings.Contains(text, "/info") {
		t.Error("help text should mention /info")
	}
	if !strings.Contains(text, "/help") {
		t.Error("help text should mention /help")
	}
}

func TestBuildHelpTextHidesAgentSwitchForNonOwner(t *testing.T) {
	text := buildHelpText(false)
	for _, hidden := range []string{"@agent", "/cwd", "Aliases:"} {
		if strings.Contains(text, hidden) {
			t.Errorf("non-owner help text should not mention %q, got: %s", hidden, text)
		}
	}
	if !strings.Contains(text, "/info") || !strings.Contains(text, "/help") {
		t.Error("non-owner help text should still mention /info and /help")
	}
}

func TestAgentRecoveringReplyDoesNotEchoUserText(t *testing.T) {
	reply := agentRecoveringReply()
	if reply == "" {
		t.Fatal("recovery reply is empty")
	}
	if strings.Contains(reply, "[echo]") {
		t.Fatalf("recovery reply should not use echo mode: %q", reply)
	}
	if strings.Contains(reply, "帮我生成图片") {
		t.Fatalf("recovery reply should not include user text: %q", reply)
	}
}

func TestTryBeginChatBlocksSameUser(t *testing.T) {
	h := newTestHandler()
	wait, ok := h.tryBeginChat("user-1")
	if !ok {
		t.Fatalf("first chat should start, wait=%s", wait)
	}

	wait, ok = h.tryBeginChat("user-1")
	if ok {
		t.Fatal("second chat for same user should be blocked")
	}
	if wait < 0 {
		t.Fatalf("wait should not be negative: %s", wait)
	}

	h.endChat("user-1")
	if _, ok = h.tryBeginChat("user-1"); !ok {
		t.Fatal("chat should start after previous chat ends")
	}
}

func TestChatQueueProcessesOneConversationInOrder(t *testing.T) {
	h := newTestHandler()
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	var order []string

	if queued, _ := h.enqueueChat("bot\x00user", chatJob{run: func() {
		order = append(order, "first")
		close(started)
		<-release
	}}); !queued {
		t.Fatal("first message was not queued")
	}
	<-started
	if queued, _ := h.enqueueChat("bot\x00user", chatJob{run: func() {
		order = append(order, "second")
		close(done)
	}}); !queued {
		t.Fatal("second message was not queued")
	}
	close(release)
	<-done
	if got := strings.Join(order, ","); got != "first,second" {
		t.Fatalf("order = %q, want first,second", got)
	}
}

func TestMergeQueuedTextCombinesConsecutiveMessages(t *testing.T) {
	h := newTestHandler()
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: time.Second, MaxWait: 2 * time.Second, MaxMessages: 10, MaxChars: 4000}); err != nil {
		t.Fatal(err)
	}
	first := chatJob{msg: ilink.WeixinMessage{FromUserID: "user", ContextToken: "first", ItemList: []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: "第一句"}}}}, text: "第一句", mergeable: true}
	second := chatJob{msg: ilink.WeixinMessage{FromUserID: "user", ContextToken: "second", ItemList: []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: "第二句"}}}}, text: "第二句", mergeable: true}
	queue := &chatQueue{jobs: []chatJob{second}, wake: make(chan struct{}, 1)}
	queue.wake <- struct{}{}

	merged := h.mergeQueuedText(queue, first)
	if got := extractText(merged.msg); got != "第一句\n第二句" {
		t.Fatalf("merged text = %q", got)
	}
	if merged.msg.ContextToken != "second" {
		t.Fatalf("context token = %q, want second", merged.msg.ContextToken)
	}
}

func TestTryBeginChatAllowsDifferentUsers(t *testing.T) {
	h := newTestHandler()
	if _, ok := h.tryBeginChat("user-1"); !ok {
		t.Fatal("first user should start")
	}
	if _, ok := h.tryBeginChat("user-2"); !ok {
		t.Fatal("different user should start independently")
	}
}

func TestAgentFailureReplyClassifiesClaudeErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "session limit", err: fmt.Errorf("You've hit your session limit"), want: "额度"},
		{name: "login", err: fmt.Errorf("OAuth login expired"), want: "登录状态"},
		{name: "startup", err: fmt.Errorf("start claude: executable file not found"), want: "启动失败"},
		{name: "generic", err: fmt.Errorf("unexpected EOF"), want: "处理失败"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reply := agentFailureReply("claude", tt.err)
			if !strings.Contains(reply, tt.want) {
				t.Fatalf("reply %q does not contain %q", reply, tt.want)
			}
			if strings.Contains(reply, tt.err.Error()) {
				t.Fatalf("reply should not expose raw error: %q", reply)
			}
		})
	}
}

func TestSelectedAgentIgnoresUserAgentsOverrideForNonOwner(t *testing.T) {
	h := newTestHandler()
	h.defaultName = "codex"
	h.SetUserAgents(map[string]string{
		"user-1": "claude",
		"user-2": "codex",
	})

	// Non-owner users are always routed to defaultNonOwnerAgentName — see
	// selectedAgent's comment — regardless of any userAgents override or
	// the configured default agent.
	if name, _, selected := h.selectedAgent("user-1"); name != "codex-shared" || !selected {
		t.Fatalf("user-1 selection = %q, selected=%v; want codex-shared, true", name, selected)
	}
	if name, _, selected := h.selectedAgent("user-2"); name != "codex-shared" || !selected {
		t.Fatalf("user-2 selection = %q, selected=%v; want codex-shared, true (override ignored for non-owner)", name, selected)
	}
	if name, _, selected := h.selectedAgent("user-3"); name != "codex-shared" || !selected {
		t.Fatalf("user-3 selection = %q, selected=%v; want codex-shared fallback, true", name, selected)
	}
}

func TestSelectedAgentHonorsOwnerUserAgentsOverride(t *testing.T) {
	h := newTestHandler()
	h.defaultName = "codex"
	ownerID := config.OwnerUserIDs()[0]
	h.SetUserAgents(map[string]string{ownerID: "claude"})

	if name, _, selected := h.selectedAgent(ownerID); name != "claude" || !selected {
		t.Fatalf("owner selection = %q, selected=%v; want claude, true", name, selected)
	}
}

func TestSelectedAgentDefaultsNonOwnerToCodexSharedWhenUnconfigured(t *testing.T) {
	h := newTestHandler()
	h.defaultName = "codex"
	if name, _, selected := h.selectedAgent("user-x"); name != "codex-shared" || !selected {
		t.Fatalf("selectedAgent(non-owner) = (%q, selected=%v), want (\"codex-shared\", true) when NonOwnerDefaultAgent is unset", name, selected)
	}
}

func TestSelectedAgentHonorsConfiguredNonOwnerDefaultAgent(t *testing.T) {
	h := newTestHandler()
	h.SetNonOwnerDefaultAgent("claude")
	if name, _, selected := h.selectedAgent("user-x"); name != "claude" || !selected {
		t.Fatalf("selectedAgent(non-owner) = (%q, selected=%v), want (\"claude\", true) after SetNonOwnerDefaultAgent(\"claude\")", name, selected)
	}
}

// nonConfigurableAgent implements agent.Agent but not
// agent.ModelConfigurableAgent, like claude's CLIAgent (which reads its
// model fresh on every spawn and has no live-reconfiguration method).
type nonConfigurableAgent struct{}

func (a *nonConfigurableAgent) Chat(_ context.Context, _ string, _ string) (string, error) {
	return "ok", nil
}
func (a *nonConfigurableAgent) ResetSession(_ context.Context, _ string) (string, error) {
	return "", nil
}
func (a *nonConfigurableAgent) Info() agent.AgentInfo {
	return agent.AgentInfo{Name: "fake-claude", Type: "fake"}
}
func (a *nonConfigurableAgent) SetCwd(string) {}

func TestSetAgentModelConfigUpdatesRunningAgent(t *testing.T) {
	h := newTestHandler()
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)

	if err := h.SetAgentModelConfig("codex-shared", "gpt-5.1-mini", "low"); err != nil {
		t.Fatalf("SetAgentModelConfig: %v", err)
	}

	model, effort := fake.modelConfigSnapshot()
	if model != "gpt-5.1-mini" || effort != "low" {
		t.Fatalf("model/effort = %q/%q, want gpt-5.1-mini/low", model, effort)
	}
}

func TestOwnerModelConfigDoesNotChangeSharedAgent(t *testing.T) {
	h := newTestHandler()
	owner, shared := &recordingAgent{}, &recordingAgent{}
	h.SetDefaultAgent("codex", owner)
	h.SetDefaultAgent("codex-shared", shared)
	if err := h.SetAgentModelConfig("codex", "gpt-6.1-sol", "high"); err != nil {
		t.Fatal(err)
	}
	if model, effort := owner.modelConfigSnapshot(); model != "gpt-6.1-sol" || effort != "high" {
		t.Fatalf("owner model/effort = %q/%q", model, effort)
	}
	if model, effort := shared.modelConfigSnapshot(); model != "" || effort != "" {
		t.Fatalf("shared model unexpectedly changed: %q/%q", model, effort)
	}
}

func TestSetAgentModelConfigIsNoOpWhenAgentNotRunning(t *testing.T) {
	h := newTestHandler()
	if err := h.SetAgentModelConfig("codex-shared", "gpt-5.1-mini", "low"); err != nil {
		t.Fatalf("SetAgentModelConfig should not error when the agent isn't running yet (config.json alone applies on next start): %v", err)
	}
}

func TestSetAgentModelConfigErrorsForUnsupportedAgentType(t *testing.T) {
	h := newTestHandler()
	h.SetDefaultAgent("claude", &nonConfigurableAgent{})

	if err := h.SetAgentModelConfig("claude", "sonnet", ""); err == nil {
		t.Fatal("SetAgentModelConfig should error for an agent that doesn't implement ModelConfigurableAgent")
	}
}

func TestClaudeImageGenerationRedirect(t *testing.T) {
	requests := []string{
		"帮我生成一只银渐层小猫的图片",
		"生成一个儿童饰品海报",
		"帮我画一只猫",
		"generate an image of a cat",
		"帮我设计一张美女在天安门跳舞的图片", // real production miss: "设计" wasn't in the verb list
		"帮我设计一个logo",
		"画一下产品在货架上的场景",
		"帮我做一张海报",
		"做个表情包",
	}
	for _, request := range requests {
		if !shouldRedirectClaudeImageGeneration("claude", request) {
			t.Fatalf("Claude request should redirect: %q", request)
		}
	}

	if shouldRedirectClaudeImageGeneration("codex", requests[0]) {
		t.Fatal("Codex image request should not redirect")
	}
	if shouldRedirectClaudeImageGeneration("claude", "分析图片里的商品") {
		t.Fatal("image analysis request should not redirect")
	}

	reply := claudeImageGenerationReply()
	if !strings.Contains(reply, "/codex") || !strings.Contains(reply, "重新发送") {
		t.Fatalf("redirect reply should include switch command and next step: %q", reply)
	}
}

func TestDelayedNoticeForImageGeneration(t *testing.T) {
	requests := []string{
		"帮我生成一只银渐层小猫的图片",
		"帮我设计一张美女在天安门跳舞的图片", // real production miss: "设计" wasn't in the verb list
	}
	for _, request := range requests {
		text := processingNoticeFor(request)
		if text != imageGenerationNotice {
			t.Fatalf("processingNoticeFor(%q) = %q, want the image-generation notice", request, text)
		}
	}
}

func TestNoTextNoticeForNonGenerationRequests(t *testing.T) {
	for _, request := range []string{
		"今天天气怎么样", "帮我生成一份报告", "帮我联网搜索一下最新的行业政策",
		"分析图片里的商品", "识别图片中的文字", "如何生成图片",
	} {
		if got := processingNoticeFor(request); got != "" {
			t.Errorf("processingNoticeFor(%q) = %q, want no text notice", request, got)
		}
	}
}

func TestSaveInboundImage(t *testing.T) {
	dir := t.TempDir()
	data := []byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3}

	path, err := saveInboundImage(dir, "abc@im.wechat", data)
	if err != nil {
		t.Fatalf("saveInboundImage returned error: %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("saved path dir = %q, want %q", filepath.Dir(path), dir)
	}
	if filepath.Ext(path) != ".png" {
		t.Fatalf("saved path ext = %q, want .png", filepath.Ext(path))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved image: %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("saved data = %v, want %v", got, data)
	}
}

func TestSaveInboundMedia(t *testing.T) {
	dir := t.TempDir()
	data := []byte("hello")

	path, err := saveInboundMedia(dir, "abc@im.wechat", "file", "../report final.pdf", data, "application/pdf")
	if err != nil {
		t.Fatalf("saveInboundMedia returned error: %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("saved path dir = %q, want %q", filepath.Dir(path), dir)
	}
	if filepath.Ext(path) != ".pdf" {
		t.Fatalf("saved path ext = %q, want .pdf", filepath.Ext(path))
	}
	if !strings.Contains(filepath.Base(path), "report_final.pdf") {
		t.Fatalf("saved path base = %q, want sanitized filename", filepath.Base(path))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved media: %v", err)
	}
	if string(got) != string(data) {
		t.Fatalf("saved data = %v, want %v", got, data)
	}
}

func TestDefaultInboundMediaDirByKind(t *testing.T) {
	fileDir := defaultInboundMediaDir("file")
	if filepath.Base(fileDir) != "inbound-files" {
		t.Fatalf("file media dir = %q, want inbound-files", fileDir)
	}

	videoDir := defaultInboundMediaDir("video")
	if filepath.Base(videoDir) != "inbound-videos" {
		t.Fatalf("video media dir = %q, want inbound-videos", videoDir)
	}
}

func TestWithPendingMediaContextConsumesOnce(t *testing.T) {
	h := newTestHandler()
	userID := "abc@im.wechat"
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "bot1@im.bot"})
	h.addPendingMedia(client, userID, pendingMedia{
		Kind: "file",
		Name: "report.pdf",
		Path: "/tmp/report.pdf",
	})

	first := h.withPendingMediaContext(client, userID, "总结这个文件", false)
	if !strings.Contains(first, "总结这个文件") {
		t.Fatalf("context lost original text: %q", first)
	}
	if !strings.Contains(first, "/tmp/report.pdf") {
		t.Fatalf("context missing media path: %q", first)
	}

	second := h.withPendingMediaContext(client, userID, "下一条", false)
	if second != "下一条" {
		t.Fatalf("pending media should be consumed once, got %q", second)
	}
}

func TestMessageMetaHelpers(t *testing.T) {
	if got := messageStateName(2); got != "finish" {
		t.Fatalf("messageStateName(2) = %q, want finish", got)
	}
	if got := itemTypeName(4); got != "file" {
		t.Fatalf("itemTypeName(4) = %q, want file", got)
	}
	if got := shortToken("1234567890abcdef"); got != "123456...abcdef" {
		t.Fatalf("shortToken() = %q, want masked token", got)
	}
}

func TestSafeInboundMediaNameAddsVideoExt(t *testing.T) {
	got := safeInboundMediaName("", "video", "video/mp4")
	if got != "video.mp4" {
		t.Fatalf("safeInboundMediaName() = %q, want video.mp4", got)
	}
}

func newTestMessage(userID, text string, messageID int64) ilink.WeixinMessage {
	return ilink.WeixinMessage{
		FromUserID:   userID,
		MessageID:    ilink.MessageID(messageID),
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ItemList: []ilink.MessageItem{
			{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: text}},
		},
	}
}

func TestNonOwnerAgentSwitchPrefixIsPlainText(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "/codex hello", 1)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(fake.callsSnapshot()) > 0 })
	h.waitForIdle()
	calls := fake.callsSnapshot()
	if len(calls) != 1 || calls[0] != "/codex hello" {
		t.Fatalf("non-owner /codex text should reach the default agent verbatim, got %v", calls)
	}
}

func TestNonOwnerCwdIsPlainText(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)
	h.SetAgentWorkDirs(map[string]string{"codex": "/original/cwd"})

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "/cwd /tmp/should-not-apply", 2)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(fake.callsSnapshot()) > 0 })
	h.waitForIdle()
	calls := fake.callsSnapshot()
	if len(calls) != 1 || calls[0] != "/cwd /tmp/should-not-apply" {
		t.Fatalf("non-owner /cwd should be forwarded as plain text, got %v", calls)
	}
}

func TestOwnerCwdStillWorks(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := &recordingAgent{}
	h.SetDefaultAgent("codex", fake)
	h.agents["codex-shared"] = &recordingAgent{}
	sharedDir := t.TempDir()
	h.SetAgentWorkDirs(map[string]string{"codex-shared": sharedDir})
	dir := t.TempDir()

	ownerID := config.OwnerUserIDs()[0]
	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage(ownerID, "/cwd "+dir, 3)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool {
		h.mu.RLock()
		defer h.mu.RUnlock()
		return h.agentWorkDirs["codex"] == dir
	})
	h.waitForIdle()
	if got := h.agentWorkDirs["codex-shared"]; got != sharedDir {
		t.Fatalf("owner /cwd changed the shared startup directory to %q", got)
	}
	if len(fake.callsSnapshot()) != 0 {
		t.Fatalf("owner /cwd should not be forwarded to the agent, got %v", fake.callsSnapshot())
	}
}

func TestQuotaExceededBlocksNonOwnerBeforeAgentCall(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)
	h.SetUserPermission("quota-test@im.wechat", config.UserPermission{Level: config.PermissionReadOnly, DailyLimit: 1})
	// Plain text without a "/" or "@" prefix is subject to the consecutive-message
	// merge wait; use the minimum allowed idle delay so the test doesn't sit
	// through the 3s default before each turn dispatches.
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: time.Second, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}); err != nil {
		t.Fatalf("SetMergeSettings: %v", err)
	}

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})

	h.HandleMessage(context.Background(), client, newTestMessage("quota-test@im.wechat", "first", 10))
	waitFor(t, 4*time.Second, func() bool { return len(fake.callsSnapshot()) == 1 })

	h.HandleMessage(context.Background(), client, newTestMessage("quota-test@im.wechat", "second", 11))
	waitFor(t, 4*time.Second, func() bool { return len(sent.snapshot()) >= 2 })
	h.waitForIdle()

	if calls := fake.callsSnapshot(); len(calls) != 1 {
		t.Fatalf("second message should not reach the agent once quota is exhausted, got calls=%v", calls)
	}
	found := false
	for _, text := range sent.snapshot() {
		if text == quotaExceededReply() {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected quota exceeded reply to be sent, got %v", sent.snapshot())
	}
}

func TestQuotaDoesNotLimitOwner(t *testing.T) {
	h := newTestHandler()
	ownerID := config.OwnerUserIDs()[0]
	for i := 0; i < 500; i++ {
		if !h.consumeQuota(ownerID) {
			t.Fatalf("owner should never be quota-limited, blocked at attempt %d", i)
		}
	}
}

func TestContinuationAcknowledgementDoesNotReachAgent(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	messageStore := withTestStore(t)
	ownerID := config.OwnerUserIDs()[0]
	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	if err := messageStore.InsertMessage(context.Background(), store.MessageRecord{
		Time: time.Now().Add(-24 * time.Hour), Role: "bot", BotID: client.BotID(), UserID: ownerID,
		Text: "【wanqiu.ai 每小时监测】\n\n会话额度提醒：当前会话还剩 2 条主动消息额度。请回复数字 1 来续期。",
	}); err != nil {
		t.Fatalf("InsertMessage: %v", err)
	}

	h := NewHandler(nil, nil)
	fake := &recordingAgent{}
	h.SetDefaultAgent("codex", fake)
	h.HandleMessage(context.Background(), client, newTestMessage(ownerID, "1", 1))
	h.waitForIdle()

	if calls := fake.callsSnapshot(); len(calls) != 0 {
		t.Fatalf("continuation acknowledgement should not reach the agent, got %v", calls)
	}
	if replies := sent.snapshot(); len(replies) != 1 || replies[0] != continuationAcknowledgement {
		t.Fatalf("replies = %v, want only %q", replies, continuationAcknowledgement)
	}
}

func TestOnlyOneIsContinuationAcknowledgement(t *testing.T) {
	for _, text := range []string{"继续", "好", "收到", "11", "/new", "1 继续"} {
		if isContinuationAcknowledgement(text) {
			t.Fatalf("%q must remain a normal agent message", text)
		}
	}
	if !isContinuationAcknowledgement(" 1 ") {
		t.Fatal("trimmed literal 1 must acknowledge continuation")
	}
}

func TestProjectProgressReplyRecognizesFixedShortQuestions(t *testing.T) {
	h := newTestHandler()
	path := filepath.Join(t.TempDir(), "project_progress.json")
	snapshot := fmt.Sprintf(`{"generated_at":%q,"text":"商标项目进度\n当前阻塞：无"}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(path, []byte(snapshot), 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	h.SetProjectProgress(ProjectProgressSettings{
		SnapshotPath:   path,
		AllowedUserIDs: map[string]struct{}{"zhang": {}},
		MaxAge:         36 * time.Hour,
	})

	for _, text := range []string{"商标进度", "今天干到哪了", "当前阻塞", "商标今天干到哪了"} {
		reply, handled := h.projectProgressReply("zhang", text)
		if !handled || reply != "商标项目进度\n当前阻塞：无" {
			t.Fatalf("text %q reply=%q handled=%v", text, reply, handled)
		}
	}
	if _, handled := h.projectProgressReply("zhang", "/tm"); handled {
		t.Fatal("/tm must remain normal chat text")
	}
	if _, handled := h.projectProgressReply("stranger", "商标进度"); handled {
		t.Fatal("unlisted user must not read the snapshot")
	}
}

func TestUsageSnapshotTracksOwnerAsUnlimited(t *testing.T) {
	h := newTestHandler()
	ownerID := config.OwnerUserIDs()[0]
	for i := 0; i < 3; i++ {
		h.consumeQuota(ownerID)
	}

	var entry *UsageEntry
	for _, e := range h.UsageSnapshot() {
		if e.UserID == ownerID {
			e := e
			entry = &e
		}
	}
	if entry == nil {
		t.Fatal("owner should appear in the usage snapshot once they've sent messages")
	}
	if entry.Count != 3 {
		t.Fatalf("owner usage count = %d, want 3", entry.Count)
	}
	if entry.Limit != 0 {
		t.Fatalf("owner limit = %d, want 0 (unlimited)", entry.Limit)
	}
}

func TestConversationPolicyOwnerVsNonOwner(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestHandler()
	ownerID := config.OwnerUserIDs()[0]

	ownerPolicy := h.conversationPolicy(ownerID, "codex")
	if ownerPolicy.Level != agent.SandboxFullAccess {
		t.Fatalf("owner policy level = %v, want full_access", ownerPolicy.Level)
	}

	readOnly := h.conversationPolicy("stranger@im.wechat", "codex-shared")
	if readOnly.Level != agent.SandboxReadOnly {
		t.Fatalf("default non-owner policy level = %v, want read_only", readOnly.Level)
	}
	if readOnly.Cwd == "" || len(readOnly.WritableRoots) != 1 || readOnly.WritableRoots[0] != readOnly.Cwd {
		t.Fatalf("non-owner policy should have a private cwd/writable root, got %+v", readOnly)
	}

	h.SetUserPermission("upgraded@im.wechat", config.UserPermission{Level: config.PermissionWorkspaceWrite})
	upgraded := h.conversationPolicy("upgraded@im.wechat", "codex-shared")
	if upgraded.Level != agent.SandboxWorkspaceWrite {
		t.Fatalf("upgraded policy level = %v, want workspace_write", upgraded.Level)
	}
	if upgraded.Cwd == readOnly.Cwd {
		t.Fatalf("different non-owner users must not share a sandbox directory")
	}
}

func TestPermissionSnapshotAfterOwnerRotation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const former = "former-owner@im.wechat"
	owner := config.OwnerUserIDs()[0]
	h := NewHandler(nil, nil)
	h.SetUserPermissions(map[string]config.UserPermission{
		owner:  {Level: config.PermissionReadOnly},
		former: {Level: config.PermissionReadOnly},
	})
	permissions := h.PermissionsSnapshot()
	if len(permissions) != 1 || permissions[0].UserID != former {
		t.Fatalf("unexpected non-owner entries: %d", len(permissions))
	}
	if h.conversationPolicy(owner, "codex").Level != agent.SandboxFullAccess || h.conversationPolicy(former, "codex-shared").Level != agent.SandboxReadOnly {
		t.Fatal("unexpected permissions after rotation")
	}
}

func TestSanitizeUserIDForPathIsSafeAndStable(t *testing.T) {
	id := "o9cq80ykt-8P0b7crARaJZtX1T9g@im.wechat"
	got := sanitizeUserIDForPath(id)
	for _, r := range got {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			t.Fatalf("sanitized path %q contains unsafe character %q", got, r)
		}
	}
	if got2 := sanitizeUserIDForPath(id); got2 != got {
		t.Fatalf("sanitizeUserIDForPath should be deterministic: %q vs %q", got, got2)
	}
	if other := sanitizeUserIDForPath("different-user@im.wechat"); other == got {
		t.Fatalf("different user IDs should not collide: %q", got)
	}
}

func TestDailyQuotaResetsOnNewDay(t *testing.T) {
	h := newTestHandler()
	userID := "reset-test@im.wechat"
	h.SetUserPermission(userID, config.UserPermission{Level: config.PermissionReadOnly, DailyLimit: 1})

	if !h.consumeQuota(userID) {
		t.Fatal("first message today should be allowed")
	}
	if h.consumeQuota(userID) {
		t.Fatal("second message today should be blocked by DailyLimit=1")
	}

	// Simulate the next day by backdating the recorded usage date.
	h.usageMu.Lock()
	h.usage[userID].date = "2000-01-01"
	h.usageMu.Unlock()

	if !h.consumeQuota(userID) {
		t.Fatal("quota should reset once the local date changes")
	}
}

func TestAccessModeDefaultsToPublic(t *testing.T) {
	h := newTestHandler()
	if got := h.AccessMode(); got != config.AccessPublic {
		t.Fatalf("default AccessMode() = %q, want %q", got, config.AccessPublic)
	}
	if !h.checkAccess("anyone@im.wechat") {
		t.Fatal("public mode should allow any non-owner user")
	}
}

func TestAccessModeOwnerOnlyBlocksEveryNonOwner(t *testing.T) {
	h := newTestHandler()
	h.SetAccessMode(config.AccessOwnerOnly)
	if h.checkAccess("stranger@im.wechat") {
		t.Fatal("owner_only mode should refuse every non-owner user")
	}
	// Even a user with an explicit permission entry is still refused: owner_only
	// means owner_only, not "owner + allowlist".
	h.SetUserPermission("configured@im.wechat", config.UserPermission{Level: config.PermissionWorkspaceWrite})
	if h.checkAccess("configured@im.wechat") {
		t.Fatal("owner_only mode should refuse non-owner users regardless of permission entries")
	}
}

func TestAccessModeAllowlistOnlyAllowsConfiguredUsers(t *testing.T) {
	h := newTestHandler()
	h.SetAccessMode(config.AccessAllowlist)
	if h.checkAccess("stranger@im.wechat") {
		t.Fatal("allowlist mode should refuse a user with no permission entry")
	}
	h.SetUserPermission("configured@im.wechat", config.UserPermission{Level: config.PermissionReadOnly})
	if !h.checkAccess("configured@im.wechat") {
		t.Fatal("allowlist mode should allow a user with an existing permission entry")
	}
}

func TestAccessGateRefusesBeforeAgentCallInOwnerOnlyMode(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := &recordingAgent{}
	h.SetDefaultAgent("codex", fake)
	h.SetAccessMode(config.AccessOwnerOnly)
	// Plain text without a "/" or "@" prefix waits out the consecutive-message
	// merge idle delay before dispatching; use the minimum allowed so this
	// test doesn't sit through the 3s default.
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: time.Second, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}); err != nil {
		t.Fatalf("SetMergeSettings: %v", err)
	}

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	h.HandleMessage(context.Background(), client, newTestMessage("stranger@im.wechat", "hello", 20))

	waitFor(t, 4*time.Second, func() bool { return len(sent.snapshot()) >= 1 })
	h.waitForIdle()
	if calls := fake.callsSnapshot(); len(calls) != 0 {
		t.Fatalf("owner_only mode should never let a stranger's message reach the agent, got calls=%v", calls)
	}
	found := false
	for _, text := range sent.snapshot() {
		if text == accessDeniedReply() {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected access-denied reply to be sent, got %v", sent.snapshot())
	}
}

func TestCheckAccessBlockedUserRefusedRegardlessOfMode(t *testing.T) {
	for _, mode := range []config.AccessMode{config.AccessPublic, config.AccessAllowlist, config.AccessOwnerOnly} {
		h := newTestHandler()
		h.SetAccessMode(mode)
		h.SetUserPermission("blocked@im.wechat", config.UserPermission{Level: config.PermissionWorkspaceWrite, Blocked: true})
		if h.checkAccess("blocked@im.wechat") {
			t.Fatalf("mode=%q: a blocked user must be refused even with an otherwise-permissive level", mode)
		}
	}
}

func TestCheckAccessLevelSaveDoesNotImplicitlyUnblock(t *testing.T) {
	h := newTestHandler()
	h.SetAccessMode(config.AccessPublic)
	h.SetUserPermission("blocked@im.wechat", config.UserPermission{Level: config.PermissionReadOnly, Blocked: true})
	if h.checkAccess("blocked@im.wechat") {
		t.Fatal("expected user to be blocked after SetUserPermission with Blocked=true")
	}
	// Unblocking (Blocked: false) is what should restore access — this just
	// pins down that checkAccess reads the current Blocked flag each call,
	// not a cached decision.
	h.SetUserPermission("blocked@im.wechat", config.UserPermission{Level: config.PermissionReadOnly, Blocked: false})
	if !h.checkAccess("blocked@im.wechat") {
		t.Fatal("expected user to regain access once Blocked is cleared")
	}
}

func TestAccessGateDoesNotBlockOwnerRegardlessOfMode(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	fake := &recordingAgent{}
	h.SetDefaultAgent("codex", fake)
	h.SetAccessMode(config.AccessOwnerOnly)
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: time.Second, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}); err != nil {
		t.Fatalf("SetMergeSettings: %v", err)
	}

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	ownerID := config.OwnerUserIDs()[0]
	h.HandleMessage(context.Background(), client, newTestMessage(ownerID, "hello", 21))

	waitFor(t, 4*time.Second, func() bool { return len(fake.callsSnapshot()) == 1 })
	h.waitForIdle()
}

func TestPersonaOverrideResolutionPriority(t *testing.T) {
	dir := t.TempDir()
	if err := persona.Save(dir, persona.DefaultName, "默认人格"); err != nil {
		t.Fatalf("persona.Save default: %v", err)
	}
	if err := persona.Save(dir, "vip", "VIP人格"); err != nil {
		t.Fatalf("persona.Save vip: %v", err)
	}

	h := newTestHandler()
	h.SetPersonaDir(dir)

	// No binding -> default persona.
	name, override := h.personaOverride("user-a")
	if name != persona.DefaultName || override.SystemPrompt != "默认人格" {
		t.Fatalf("unbound user got (%q, %q), want (%q, \"默认人格\")", name, override.SystemPrompt, persona.DefaultName)
	}

	// Explicit binding -> that persona.
	h.SetUserPersona("user-b", "vip")
	name, override = h.personaOverride("user-b")
	if name != "vip" || override.SystemPrompt != "VIP人格" {
		t.Fatalf("bound user got (%q, %q), want (\"vip\", \"VIP人格\")", name, override.SystemPrompt)
	}

	if !override.SafeMode {
		t.Fatalf("override.SafeMode = %v, want true", override.SafeMode)
	}

	// Configured default persona tier: SetDefaultPersona -> unbound user picks up configured default.
	h.SetDefaultPersona("vip")
	name, override = h.personaOverride("user-c")
	if name != "vip" || override.SystemPrompt != "VIP人格" {
		t.Fatalf("unbound user with configured default got (%q, %q), want (\"vip\", \"VIP人格\")", name, override.SystemPrompt)
	}
}

func TestChatWithAgentInjectsPersonaOverrideForNonOwner(t *testing.T) {
	dir := t.TempDir()
	if err := persona.Save(dir, persona.DefaultName, "脱敏人格文本"); err != nil {
		t.Fatalf("persona.Save: %v", err)
	}

	h := newTestHandler()
	h.SetPersonaDir(dir)
	fake := &recordingAgent{}

	if _, _, err := h.chatWithAgent(context.Background(), nil, fake, "claude", "non-owner-test@im.wechat", "hi"); err != nil {
		t.Fatalf("chatWithAgent: %v", err)
	}

	override, ok := fake.personaOverrideFor("non-owner-test@im.wechat")
	if !ok {
		t.Fatal("expected a persona override to be recorded")
	}
	if override.SystemPrompt != "脱敏人格文本" {
		t.Fatalf("override.SystemPrompt = %q, want %q", override.SystemPrompt, "脱敏人格文本")
	}
	if override.FullToolAccess {
		t.Fatal("non-owner conversations must never get FullToolAccess")
	}
}

// TestChatWithAgentGrantsFullToolAccessOnlyForOwner is a regression test for
// the session-watch feature (2026-07-25): the owner needs to run
// scripts/session_confirm.py via the "claude" CLI backend, which requires
// Bash — but agents.claude.args in config.json hardcodes
// --disallowedTools Bash ... for every conversation. Rather than weakening
// that restriction globally, the owner now gets an explicit
// PersonaOverride{FullToolAccess: true} (previously owner got no override
// at all, per TestChatWithAgentSkipsPersonaOverrideForOwner's old name —
// renamed because "skips" is no longer true). SafeMode/SystemPrompt must
// stay zero-valued for the owner: only tool access changes, not the
// persona/CLAUDE.md behavior.
func TestChatWithAgentGrantsFullToolAccessOnlyForOwner(t *testing.T) {
	dir := t.TempDir()
	h := newTestHandler()
	h.SetPersonaDir(dir)
	fake := &recordingAgent{}

	ownerID := config.OwnerUserIDs()[0]
	if _, _, err := h.chatWithAgent(context.Background(), nil, fake, "claude", ownerID, "hi"); err != nil {
		t.Fatalf("chatWithAgent: %v", err)
	}

	override, ok := fake.personaOverrideFor(ownerID)
	if !ok {
		t.Fatal("expected a persona override to be recorded for the owner (FullToolAccess grant)")
	}
	if !override.FullToolAccess {
		t.Fatal("owner conversations must get FullToolAccess: true")
	}
	if override.SafeMode {
		t.Fatal("owner conversations must not get SafeMode")
	}
	if override.SystemPrompt != "" {
		t.Fatalf("owner conversations must not get a SystemPrompt override, got %q", override.SystemPrompt)
	}
}

type policyRecordingAgent struct {
	recordingAgent
	policy agent.ConversationPolicy
}

func (a *policyRecordingAgent) SetConversationPolicy(_ string, p agent.ConversationPolicy) {
	a.mu.Lock()
	a.policy = p
	a.mu.Unlock()
}

func newSharedTestAgent(t *testing.T) *policyRecordingAgent {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return &policyRecordingAgent{}
}

func TestSharedConversationRejectsUnavailablePolicyOrWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	h := newTestHandler()
	if err := h.prepareConversation(&recordingAgent{}, "codex-shared", "user"); err == nil {
		t.Fatal("shared agent was allowed to run without a policy interface")
	}
	peer := userSandboxDir("peer")
	if err := os.Symlink(peer, filepath.Join(filepath.Dir(peer), sanitizeUserIDForPath("user"))); err != nil {
		t.Fatal(err)
	}
	fake := &policyRecordingAgent{}
	if _, _, err := h.chatWithAgent(context.Background(), nil, fake, "codex-shared", "user", "test"); err == nil || len(fake.callsSnapshot()) != 0 {
		t.Fatalf("shared turn dispatched with redirected workspace: %v", err)
	}
}

func TestOwnerNamedAndResetSharedUsePrivateReadOnlyWorkspace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	id := config.OwnerUserIDs()[0]
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "test@im.bot", BaseURL: srv.URL})
	shared := &policyRecordingAgent{}
	owner := &policyRecordingAgent{}
	h := NewHandler(nil, nil)
	h.SetDefaultAgent("codex", owner)
	h.agents["codex-shared"] = shared
	h.SetUserPermission(id, config.UserPermission{Level: config.PermissionWorkspaceWrite})
	h.HandleMessage(context.Background(), client, newTestMessage(id, "/codex-shared test", 123))
	h.waitForIdle()
	wantDir := userSandboxDir(id)
	if len(shared.callsSnapshot()) != 1 || shared.policy.Level != agent.SandboxReadOnly || shared.policy.Cwd != wantDir {
		t.Fatalf("owner explicitly selected shared: %+v", shared.policy)
	}
	if override, ok := shared.personaOverrideFor(id); !ok || override.FullToolAccess || !override.SafeMode {
		t.Fatalf("shared persona: %+v", override)
	}
	h.userAgents[id] = "codex-shared"
	imgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte{0x89, 0x50, 0x4e, 0x47})
	}))
	defer imgServer.Close()
	shared.policy = agent.ConversationPolicy{}
	h.handleImageMessage(context.Background(), client, newTestMessage(id, "", 124), &ilink.ImageItem{URL: imgServer.URL})
	calls := shared.callsSnapshot()
	if len(calls) != 2 || !strings.HasPrefix(calls[1], "image:"+id+":") || shared.policy.Level != agent.SandboxReadOnly || shared.policy.Cwd != wantDir {
		t.Fatalf("owner image on selected shared agent: %+v, %v", shared.policy, calls)
	}
	shared.policy = agent.ConversationPolicy{}
	h.resetDefaultSession(context.Background(), id)
	if shared.policy.Level != agent.SandboxReadOnly || shared.policy.Cwd != wantDir {
		t.Fatalf("reset shared: %+v", shared.policy)
	}
	h.userAgents[id] = "codex"
	h.resetDefaultSession(context.Background(), id)
	if owner.policy.Level != agent.SandboxFullAccess {
		t.Fatalf("reset owner codex: %+v", owner.policy)
	}
}

// TestHandleImageMessageSetsPersonaOverrideBeforeChatWithImage is a
// regression test for a real gap found while adding claude image support
// (2026-07-24): handleImageMessage's ChatWithImage dispatch branch never
// called SetPersonaOverride/SetConversationPolicy, unlike chatWithAgent's
// text-turn path. For codex-shared this was masked by CODEX_HOME structural
// isolation, but it would have been a full repeat of the original
// production privacy incident for claude (no safe-mode, no sanitized
// prompt) the moment a non-owner's first-ever message happened to be an
// image.
func TestHandleImageMessageSetsPersonaOverrideBeforeChatWithImage(t *testing.T) {
	dir := t.TempDir()
	if err := persona.Save(dir, persona.DefaultName, "脱敏人格文本"); err != nil {
		t.Fatalf("persona.Save: %v", err)
	}

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3}) // minimal PNG-signature bytes
	}))
	defer imgSrv.Close()

	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetPersonaDir(dir)
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "", 1)
	h.handleImageMessage(context.Background(), client, msg, &ilink.ImageItem{URL: imgSrv.URL})

	override, ok := fake.personaOverrideFor("non-owner-test@im.wechat")
	if !ok {
		t.Fatal("expected a persona override to be recorded before ChatWithImage was called")
	}
	if override.SystemPrompt != "脱敏人格文本" {
		t.Fatalf("override.SystemPrompt = %q, want %q", override.SystemPrompt, "脱敏人格文本")
	}
	if override.FullToolAccess {
		t.Fatal("non-owner image turns must never get FullToolAccess")
	}
	calls := fake.callsSnapshot()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "image:non-owner-test@im.wechat:") {
		t.Fatalf("expected ChatWithImage to be called once for this conversation, got %v", calls)
	}
}

// TestHandleImageMessageGrantsFullToolAccessOnlyForOwner mirrors
// TestChatWithAgentGrantsFullToolAccessOnlyForOwner for the image-turn
// dispatch path (renamed from TestHandleImageMessageSkipsPersonaOverrideForOwner
// for the same reason — see that test's doc comment).
func TestHandleImageMessageGrantsFullToolAccessOnlyForOwner(t *testing.T) {
	dir := t.TempDir()
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3})
	}))
	defer imgSrv.Close()

	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetPersonaDir(dir)
	fake := &recordingAgent{}
	h.SetDefaultAgent("codex", fake)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	ownerID := config.OwnerUserIDs()[0]
	msg := newTestMessage(ownerID, "", 1)
	h.handleImageMessage(context.Background(), client, msg, &ilink.ImageItem{URL: imgSrv.URL})

	override, ok := fake.personaOverrideFor(ownerID)
	if !ok {
		t.Fatal("expected a persona override to be recorded for the owner on image turns (FullToolAccess grant)")
	}
	if !override.FullToolAccess {
		t.Fatal("owner image turns must get FullToolAccess: true")
	}
	if override.SafeMode {
		t.Fatal("owner image turns must not get SafeMode")
	}
	if override.SystemPrompt != "" {
		t.Fatalf("owner image turns must not get a SystemPrompt override, got %q", override.SystemPrompt)
	}
}

func TestNonOwnerCodexCommandResolvesToCodexSharedNotRealCodex(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetAllowNonOwnerAgentSwitch(true)
	fakeShared := newSharedTestAgent(t)
	fakeReal := &recordingAgent{}
	h.SetDefaultAgent("codex-shared", fakeShared) // registers under h.agents["codex-shared"]
	h.agents["codex"] = fakeReal                  // simulate the real owner-only codex agent also being registered

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "/codex 你好", 1)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(fakeShared.callsSnapshot()) > 0 || len(fakeReal.callsSnapshot()) > 0 })
	h.waitForIdle()
	if calls := fakeReal.callsSnapshot(); len(calls) != 0 {
		t.Fatalf("non-owner /codex must never reach the real codex agent, got calls=%v", calls)
	}
	if calls := fakeShared.callsSnapshot(); len(calls) != 1 || calls[0] != "你好" {
		t.Fatalf("non-owner /codex should reach codex-shared with the message, got %v", calls)
	}
}

func TestNonOwnerBareCodexSwitchReplyDoesNotLeakInternalName(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetAllowNonOwnerAgentSwitch(true)
	fakeShared := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fakeShared) // registers under h.agents["codex-shared"]

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "/codex", 1)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(sent.snapshot()) > 0 })
	h.waitForIdle()
	texts := sent.snapshot()
	if len(texts) != 1 {
		t.Fatalf("expected exactly one reply, got %v", texts)
	}
	reply := texts[0]
	if strings.Contains(reply, "codex-shared") {
		t.Fatalf("non-owner switch reply must never leak the internal agent name, got %q", reply)
	}
	if strings.Contains(reply, "当前微信用户") {
		t.Fatalf("non-owner switch reply must not overstate persistence like the owner's reply does, got %q", reply)
	}
}

func TestNonOwnerAgentSwitchDisabledByDefaultTreatsSlashCodexAsPlainText(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	// AllowNonOwnerAgentSwitch left at its default (false).
	fake := newSharedTestAgent(t)
	h.SetDefaultAgent("codex-shared", fake)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("non-owner-test@im.wechat", "/codex 你好", 1)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(fake.callsSnapshot()) > 0 })
	h.waitForIdle()
	calls := fake.callsSnapshot()
	if len(calls) != 1 || calls[0] != "/codex 你好" {
		t.Fatalf("with switching disabled, /codex should reach the default agent verbatim as plain text, got %v", calls)
	}
}

func TestOwnerCodexCommandStillResolvesToRealCodex(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetAllowNonOwnerAgentSwitch(true)
	fakeReal := &recordingAgent{}
	h.SetDefaultAgent("codex", fakeReal)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	ownerID := config.OwnerUserIDs()[0]
	msg := newTestMessage(ownerID, "/codex 你好", 1)
	h.HandleMessage(context.Background(), client, msg)

	waitFor(t, 2*time.Second, func() bool { return len(fakeReal.callsSnapshot()) > 0 })
	h.waitForIdle()
	if calls := fakeReal.callsSnapshot(); len(calls) != 1 || calls[0] != "你好" {
		t.Fatalf("owner /codex should still reach the real codex agent, got %v", calls)
	}
}

type threadImagesAgent struct {
	recordingAgent
	dirs map[string]string
}

func (a *threadImagesAgent) GeneratedImagesDir(user string) string { return a.dirs[user] }

func TestSharedAttachmentRootsFollowUserAndThread(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	h := NewHandler(nil, nil)
	sharedHome := filepath.Join(home, ".weclaw", "codex-shared-home")
	h.SetAgentCodexHomes(map[string]string{"codex-shared": sharedHome})
	ownDir := filepath.Join(sharedHome, "generated_images", "thread-one")
	peerDir := filepath.Join(sharedHome, "generated_images", "thread-two")
	ag := &threadImagesAgent{dirs: map[string]string{"user": ownDir, "peer": peerDir}}
	h.SetDefaultAgent("codex-shared", ag)
	allowedRoots := h.allowedAttachmentRoots("codex-shared", "user")
	dirs := []string{userSandboxDir("user"), ownDir, userSandboxDir("peer"), peerDir, defaultAttachmentWorkspace(), defaultCodexGeneratedImagesRoot()}
	for i, dir := range dirs {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "test.png")
		if err := os.WriteFile(path, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := readSharedAttachment(path, allowedRoots)
		if (err == nil) != (i < 2) {
			t.Errorf("attachment in %s: %v", dir, err)
		}
	}
	linked := filepath.Join(dirs[0], "link.png")
	if err := os.Symlink(filepath.Join(peerDir, "test.png"), linked); err != nil {
		t.Fatal(err)
	}
	if _, err := readSharedAttachment(linked, allowedRoots); err == nil {
		t.Fatal("followed a symlink to a peer's image")
	}
	h.SetDefaultAgent("codex-shared", &recordingAgent{})
	if got := h.allowedAttachmentRoots("codex-shared", "user"); len(got) != 1 || got[0] != dirs[0] {
		t.Fatalf("unbound thread roots: %v", got)
	}
}

func TestAllowedAttachmentRootsOmitsCodexHomeForAgentsWithoutOverride(t *testing.T) {
	h := NewHandler(nil, nil)
	h.SetAgentCodexHomes(map[string]string{"codex-shared": t.TempDir()})

	roots := h.allowedAttachmentRoots("codex", "user") // the real, owner-only agent has no override
	for _, root := range roots {
		if strings.Contains(root, "codex-shared") {
			t.Fatalf("real codex agent's allowed roots must not include codex-shared's home, got %v", roots)
		}
	}
}

func TestSharedReplyDoesNotFetchRemoteImageFromBridge(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fetched := make(chan struct{}, 1)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetched <- struct{}{}
		http.Error(w, "no image", http.StatusNotFound)
	}))
	defer remote.Close()
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	h := newTestHandler()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "one@im.bot", BaseURL: srv.URL})
	msg := newTestMessage("user", "", 1)
	h.sendReplyWithMedia(context.Background(), client, msg, "codex-shared", "![preview]("+remote.URL+")", "test", 0)
	if replies := sent.snapshot(); len(replies) != 1 || !strings.Contains(replies[0], remote.URL) {
		t.Fatalf("missing remote link: %q", replies)
	}
	select {
	case <-fetched:
		t.Fatal("bridge fetched an image on behalf of a restricted user")
	default:
	}
}

type gatedReplyAgent struct {
	recordingAgent
	release <-chan struct{}
}

func (a *gatedReplyAgent) Chat(ctx context.Context, userID, message string) (string, error) {
	select {
	case <-a.release:
		return a.recordingAgent.Chat(ctx, userID, message)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestHandleMessageRefreshesTypingUntilFinalDeliveryReturns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	events := make(chan string, 16)
	releaseAgent := make(chan struct{})
	releaseDelivery := make(chan struct{})
	delivered := make(chan struct{})
	markDelivered := sync.OnceFunc(func() { close(delivered) })
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/getconfig", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(ilink.GetConfigResponse{TypingTicket: "test-ticket"})
	})
	mux.HandleFunc("/ilink/bot/sendtyping", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendTypingRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		event := fmt.Sprintf("typing:%d", req.Status)
		if req.Status == ilink.TypingStatusCancel {
			select {
			case <-delivered:
			default:
				event = "typing:pause"
			}
		}
		events <- event
		json.NewEncoder(w).Encode(ilink.SendTypingResponse{})
	})
	mux.HandleFunc("/ilink/bot/sendmessage", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if len(req.Msg.ItemList) != 1 || req.Msg.ItemList[0].TextItem == nil {
			t.Error("expected one text item")
			return
		}
		events <- "text:" + req.Msg.ItemList[0].TextItem.Text
		select {
		case <-releaseDelivery:
			if err := json.NewEncoder(w).Encode(ilink.SendMessageResponse{}); err != nil {
				t.Error(err)
				return
			}
			markDelivered()
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "local-bot", BaseURL: srv.URL})
	h := newTestHandler()
	h.SetDefaultAgent("codex", &gatedReplyAgent{release: releaseAgent})
	ctx, cancel := context.WithTimeout(context.Background(), 3*typingRefreshInterval)
	defer func() {
		cancel()
		h.waitForIdle()
	}()
	// Even a turn already past the image notice deadline stays text-free until the answer.
	ctx = withProcessingReceivedAt(ctx, time.Now().Add(-time.Minute))
	msg := newTestMessage(config.OwnerUserIDs()[0], "/codex ping", 1)
	msg.ContextToken = "local-context"
	h.HandleMessage(ctx, client, msg)

	expect := func(want string) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	expect("typing:1")
	close(releaseAgent)
	expect("text:ok")
	expect("typing:pause")
	expect("typing:1") // resume while still waiting for the delivery confirmation
	close(releaseDelivery)
	expect("typing:2")
	h.waitForIdle()
	if len(events) != 0 {
		t.Fatalf("unexpected event after delivery: %s", <-events)
	}
}

func TestHandleMessageSlowImageGenerationSendsOneNoticeFromOriginalReceipt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := newFeedbackServer(t, false)
	release := make(chan struct{})
	h := newTestHandler()
	h.SetDefaultAgent("codex", &gatedReplyAgent{release: release})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer func() {
		cancel()
		h.waitForIdle()
	}()
	ctx = withProcessingReceivedAt(ctx, time.Now().Add(-processingNoticeDelay))
	msg := newTestMessage(config.OwnerUserIDs()[0], "/codex 帮我生成一张香水海报", 1)
	msg.ContextToken = "local-context"
	h.HandleMessage(ctx, server.client, msg)
	if notice := feedbackEvent(t, server.texts); notice.text != imageGenerationNotice {
		t.Fatalf("got %q, want one processing notice", notice.text)
	}
	close(release)
	h.waitForIdle()
	if reply := feedbackEvent(t, server.texts); reply.text != "ok" || len(server.texts) != 0 {
		t.Fatalf("unexpected final reply or extra processing notice: %q", reply.text)
	}
}

func TestHandleMessageStartsTypingWhileOrdinaryTextAwaitsMerge(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := newFeedbackServer(t, false)
	h := newTestHandler()
	model := &recordingAgent{}
	h.SetDefaultAgent("codex", model)
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: 5 * time.Second, MaxWait: 5 * time.Second, MaxMessages: 2, MaxChars: 200}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		h.waitForIdle()
	}()
	owner := config.OwnerUserIDs()[0]
	first := newTestMessage(owner, "第一行", 1)
	first.ContextToken = "test-context"
	h.HandleMessage(ctx, server.client, first)
	if request := feedbackEvent(t, server.typing); request.Status != ilink.TypingStatusTyping {
		t.Fatalf("first typing status = %d", request.Status)
	}
	if len(model.callsSnapshot()) != 0 {
		t.Fatal("typing only started after the model received the merged message")
	}
	second := newTestMessage(owner, "第二行", 2)
	second.ContextToken = "test-context"
	h.HandleMessage(ctx, server.client, second) // reaching MaxMessages releases the merge
	h.waitForIdle()
	if replies := model.callsSnapshot(); len(replies) != 1 || replies[0] != "第一行\n第二行" {
		t.Fatalf("model received %q, want one merged message", replies)
	}
}

type multiImageRecordingAgent struct {
	policyRecordingAgent
	multiCalls []multiImageCall
}

type multiImageCall struct {
	conversationID string
	message        string
	images         [][]byte
}

func (a *multiImageRecordingAgent) ChatWithImages(_ context.Context, conversationID string, message string, images []*agent.ImageInput) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	copied := make([][]byte, 0, len(images))
	for _, img := range images {
		copied = append(copied, append([]byte(nil), img.Data...))
	}
	a.multiCalls = append(a.multiCalls, multiImageCall{
		conversationID: conversationID,
		message:        message,
		images:         copied,
	})
	a.calls = append(a.calls, fmt.Sprintf("images:%d:%s:%s", len(images), conversationID, message))
	return "ok", nil
}

func (a *multiImageRecordingAgent) multiCallsSnapshot() []multiImageCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]multiImageCall(nil), a.multiCalls...)
}

func TestHandleMessageMergesMultipleImagesAndTrailingTextIntoChatWithImages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.png":
			w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 1})
		case "/2.png":
			w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 2})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer imgSrv.Close()

	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := newTestHandler()
	model := &multiImageRecordingAgent{}
	h.SetDefaultAgent("codex", model)
	if err := h.SetMergeSettings(MergeSettings{IdleDelay: time.Second, MaxWait: 2 * time.Second, MaxMessages: 3, MaxChars: 4000}); err != nil {
		t.Fatal(err)
	}

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	owner := config.OwnerUserIDs()[0]

	img1 := ilink.WeixinMessage{
		MessageID:    1001,
		FromUserID:   owner,
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ContextToken: "c1",
		ItemList:     []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{URL: imgSrv.URL + "/1.png"}}},
	}
	img2 := ilink.WeixinMessage{
		MessageID:    1002,
		FromUserID:   owner,
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ContextToken: "c2",
		ItemList:     []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{URL: imgSrv.URL + "/2.png"}}},
	}
	txt := ilink.WeixinMessage{
		MessageID:    1003,
		FromUserID:   owner,
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ContextToken: "c3",
		ItemList:     []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: "逐项核对"}}},
	}

	h.HandleMessage(context.Background(), client, img1)
	h.HandleMessage(context.Background(), client, img2)
	h.HandleMessage(context.Background(), client, txt)
	h.waitForIdle()

	calls := model.multiCallsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("ChatWithImages calls = %d, want 1", len(calls))
	}
	if calls[0].message != "逐项核对" || len(calls[0].images) != 2 {
		t.Fatalf("call = %+v", calls[0])
	}
	if calls[0].images[0][4] != 1 || calls[0].images[1][4] != 2 {
		t.Fatalf("image order mismatch: %v", calls[0].images)
	}
}

func TestHandleImagesMessageIsolatesPartialDownloadFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail.png" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 9})
	}))
	defer imgSrv.Close()

	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := newTestHandler()
	model := &multiImageRecordingAgent{}
	h.SetDefaultAgent("codex", model)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	owner := config.OwnerUserIDs()[0]
	msg := ilink.WeixinMessage{
		MessageID:    2001,
		FromUserID:   owner,
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ContextToken: "ctx",
	}

	_, handled := h.handleImagesMessage(context.Background(), client, msg, []*ilink.ImageItem{
		{URL: imgSrv.URL + "/fail.png"},
		{URL: imgSrv.URL + "/ok.png"},
	}, "只看第二张", nil)
	if !handled {
		t.Fatal("expected partial image batch to still handle remaining image")
	}
	calls := model.callsSnapshot()
	if len(calls) != 1 || !strings.Contains(calls[0], "只看第二张") || !strings.Contains(calls[0], "1 张图片下载失败") {
		t.Fatalf("calls = %v", calls)
	}
}

func TestHandleImagesMessageNonOwnerMultiImageEnforcesIsolation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	if err := persona.Save(dir, persona.DefaultName, "脱敏人格文本"); err != nil {
		t.Fatalf("persona.Save: %v", err)
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3})
	}))
	defer imgSrv.Close()

	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()

	h := NewHandler(nil, nil)
	h.SetPersonaDir(dir)
	model := &multiImageRecordingAgent{}
	h.SetDefaultAgent("codex-shared", model)

	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	nonOwner := "non-owner-multi@im.wechat"
	msg := newTestMessage(nonOwner, "", 1)

	h.handleImagesMessage(context.Background(), client, msg, []*ilink.ImageItem{
		{URL: imgSrv.URL + "/a.png"},
		{URL: imgSrv.URL + "/b.png"},
	}, "帮我看图", nil)

	override, ok := model.personaOverrideFor(nonOwner)
	if !ok || override.SystemPrompt != "脱敏人格文本" || override.FullToolAccess {
		t.Fatalf("unexpected non-owner override: ok=%v override=%+v", ok, override)
	}
	if calls := model.multiCallsSnapshot(); len(calls) != 1 || len(calls[0].images) != 2 {
		t.Fatalf("expected ChatWithImages call with 2 images, got %+v", calls)
	}
}

func TestProcessQueuedMessageJournalLeaseTransitions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	owner := config.OwnerUserIDs()[0]

	t.Run("finished removes entry from journal", func(t *testing.T) {
		syncPath := filepath.Join(t.TempDir(), "sync.json")
		j, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		msg := newTestMessage(owner, "/info", 77)
		leases, err := j.RecordBatch("c1", []ilink.WeixinMessage{msg})
		if err != nil {
			t.Fatal(err)
		}

		h := newTestHandler()
		h.HandleMessage(ilink.WithMessageLease(context.Background(), leases[0]), client, msg)
		h.waitForIdle()

		reopened, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(reopened.Pending()) != 0 || reopened.InterruptedCount() != 0 {
			t.Fatalf("expected clean journal after completion, got pending=%d interrupted=%d", len(reopened.Pending()), reopened.InterruptedCount())
		}
	})

	t.Run("canceled during merge window remains pending for restart", func(t *testing.T) {
		syncPath := filepath.Join(t.TempDir(), "sync.json")
		j, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		msg := newTestMessage(owner, "等一下再发", 88)
		leases, err := j.RecordBatch("c1", []ilink.WeixinMessage{msg})
		if err != nil {
			t.Fatal(err)
		}

		h := newTestHandler()
		h.SetDefaultAgent("codex", &recordingAgent{})
		if err := h.SetMergeSettings(MergeSettings{IdleDelay: 3 * time.Second, MaxWait: 5 * time.Second, MaxMessages: 5, MaxChars: 1000}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(ilink.WithMessageLease(context.Background(), leases[0]))
		h.HandleMessage(ctx, client, msg)
		time.Sleep(40 * time.Millisecond)
		cancel()
		h.WaitForDrain(2 * time.Second)

		reopened, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		if pending := reopened.Pending(); len(pending) != 1 || pending[0].Message.MessageID != 88 {
			t.Fatalf("expected pending message 88 after pre-exec cancel, got %+v", pending)
		}
	})
}

type blockingChatAgent struct {
	recordingAgent
	startedOnce sync.Once
	started     chan struct{}
}

func (a *blockingChatAgent) Chat(ctx context.Context, _ string, message string) (string, error) {
	a.mu.Lock()
	a.calls = append(a.calls, message)
	a.mu.Unlock()
	a.startedOnce.Do(func() { close(a.started) })
	<-ctx.Done()
	return "", ctx.Err()
}

func TestDuplicateDeliveryWithMonitorAndRestart(t *testing.T) {
	owner := config.OwnerUserIDs()[0]
	wantHelp := MarkdownToPlainText(buildHelpText(true))

	t.Run("duplicate while queued does not drop pending message across restart", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())

		blocker := &blockingChatAgent{started: make(chan struct{})}
		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithCancel(context.Background())

		var (
			phase        atomic.Int32
			polls        atomic.Int32
			mu           sync.Mutex
			helpRequests int
			delivered2   = make(chan struct{}, 1)
		)
		phase.Store(1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop", "/ilink/bot/sendtyping":
				_, _ = w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getconfig":
				_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"tk"}`))
			case "/ilink/bot/sendmessage":
				var req ilink.SendMessageRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				text := ""
				if len(req.Msg.ItemList) > 0 && req.Msg.ItemList[0].TextItem != nil {
					text = req.Msg.ItemList[0].TextItem.Text
				}
				if text == wantHelp {
					mu.Lock()
					helpRequests++
					mu.Unlock()
					_, _ = w.Write([]byte(`{"ret":0}`))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					if phase.Load() == 2 {
						select {
						case delivered2 <- struct{}{}:
						default:
						}
					}
					return
				}
				_, _ = w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getupdates":
				if phase.Load() == 1 {
					n := polls.Add(1)
					switch n {
					case 1:
						_ = json.NewEncoder(w).Encode(ilink.GetUpdatesResponse{
							Ret:           0,
							GetUpdatesBuf: "c1",
							Msgs:          []ilink.WeixinMessage{newTestMessage(owner, "@codex block", 7001)},
						})
					case 2:
						// Wait until blockingChatAgent is actively running so /help stays queued (pending).
						select {
						case <-blocker.started:
						case <-r.Context().Done():
							return
						}
						_ = json.NewEncoder(w).Encode(ilink.GetUpdatesResponse{
							Ret:           0,
							GetUpdatesBuf: "c2",
							Msgs:          []ilink.WeixinMessage{newTestMessage(owner, "/help", 7002)},
						})
					case 3:
						// Re-deliver same /help message ID while 7002 is still pending behind 7001.
						_ = json.NewEncoder(w).Encode(ilink.GetUpdatesResponse{
							Ret:           0,
							GetUpdatesBuf: "c3",
							Msgs:          []ilink.WeixinMessage{newTestMessage(owner, "/help", 7002)},
						})
						go func() {
							time.Sleep(30 * time.Millisecond)
							cancel1()
						}()
					default:
						_, _ = w.Write([]byte(`{"ret":0}`))
					}
					return
				}
				// Phase 2: no new messages.
				select {
				case <-r.Context().Done():
				case <-time.After(100 * time.Millisecond):
					_, _ = w.Write([]byte(`{"ret":0}`))
				}
			}
		}))
		defer srv.Close()
		defer cancel1()
		defer cancel2()

		client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot-dup-pending@im.bot", BaseURL: srv.URL})

		h1 := newTestHandler()
		h1.SetDefaultAgent("codex", blocker)
		m1, err := ilink.NewMonitor(client, h1.HandleMessage)
		if err != nil {
			t.Fatal(err)
		}
		_ = m1.Run(ctx1)
		h1.WaitForDrain(2 * time.Second)

		mu.Lock()
		beforeRestart := helpRequests
		mu.Unlock()
		if beforeRestart != 0 {
			t.Fatalf("helpRequests before restart = %d, want 0", beforeRestart)
		}

		// Restart with a fresh handler and monitor reading the same sync journal.
		phase.Store(2)
		h2 := newTestHandler()
		h2.SetDefaultAgent("codex", &recordingAgent{})
		m2, err := ilink.NewMonitor(client, h2.HandleMessage)
		if err != nil {
			t.Fatal(err)
		}

		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			_ = m2.Run(ctx2)
		}()
		defer func() {
			cancel2()
			<-done2
			h2.WaitForDrain(2 * time.Second)
		}()

		select {
		case <-delivered2:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for recovered /help reply after restart")
		}
		h2.WaitForDrain(2 * time.Second)
		cancel2()
		<-done2

		mu.Lock()
		total := helpRequests
		mu.Unlock()
		if total != 1 {
			t.Fatalf("helpRequests across restart = %d, want 1", total)
		}
	})

	t.Run("duplicate after restart does not resend reply for interrupted message", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())

		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithCancel(context.Background())

		var (
			phase        atomic.Int32
			polls1       atomic.Int32
			polls2       atomic.Int32
			mu           sync.Mutex
			helpRequests int
			ackBlocked   = make(chan struct{}, 1)
		)
		phase.Store(1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop", "/ilink/bot/sendtyping":
				_, _ = w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getconfig":
				_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"tk"}`))
			case "/ilink/bot/sendmessage":
				var req ilink.SendMessageRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				text := ""
				if len(req.Msg.ItemList) > 0 && req.Msg.ItemList[0].TextItem != nil {
					text = req.Msg.ItemList[0].TextItem.Text
				}
				if text == wantHelp {
					mu.Lock()
					helpRequests++
					mu.Unlock()
					if phase.Load() == 1 {
						// Simulate reply reaching WeChat while process 1 shuts down before ACK arrives.
						select {
						case ackBlocked <- struct{}{}:
						default:
						}
						<-r.Context().Done()
						return
					}
				}
				_, _ = w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getupdates":
				if phase.Load() == 1 {
					if polls1.Add(1) == 1 {
						_ = json.NewEncoder(w).Encode(ilink.GetUpdatesResponse{
							Ret:           0,
							GetUpdatesBuf: "c1",
							Msgs:          []ilink.WeixinMessage{newTestMessage(owner, "/help", 8001)},
						})
						return
					}
					select {
					case <-r.Context().Done():
					case <-time.After(100 * time.Millisecond):
						_, _ = w.Write([]byte(`{"ret":0}`))
					}
					return
				}
				if polls2.Add(1) == 1 {
					_ = json.NewEncoder(w).Encode(ilink.GetUpdatesResponse{
						Ret:           0,
						GetUpdatesBuf: "c2",
						Msgs:          []ilink.WeixinMessage{newTestMessage(owner, "/help", 8001)},
					})
					go func() {
						time.Sleep(30 * time.Millisecond)
						cancel2()
					}()
					return
				}
				select {
				case <-r.Context().Done():
				case <-time.After(100 * time.Millisecond):
					_, _ = w.Write([]byte(`{"ret":0}`))
				}
			}
		}))
		defer srv.Close()
		defer cancel1()
		defer cancel2()

		client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot-dup-interrupted@im.bot", BaseURL: srv.URL})

		h1 := newTestHandler()
		m1, err := ilink.NewMonitor(client, h1.HandleMessage)
		if err != nil {
			t.Fatal(err)
		}
		done1 := make(chan error, 1)
		go func() { done1 <- m1.Run(ctx1) }()

		select {
		case <-ackBlocked:
		case <-time.After(3 * time.Second):
			cancel1()
			<-done1
			t.Fatal("timed out waiting for first /help sendmessage")
		}
		cancel1()
		<-done1
		h1.WaitForDrain(2 * time.Second)

		phase.Store(2)
		h2 := newTestHandler()
		m2, err := ilink.NewMonitor(client, h2.HandleMessage)
		if err != nil {
			t.Fatal(err)
		}
		_ = m2.Run(ctx2)
		h2.WaitForDrain(2 * time.Second)

		mu.Lock()
		total := helpRequests
		mu.Unlock()
		if total != 1 {
			t.Fatalf("helpRequests across restart = %d, want 1", total)
		}
	})

	t.Run("ignored non-finish message does not block later finish state", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv, sent := newFakeIlinkServer(t)
		defer srv.Close()
		client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot-gen-fin@im.bot", BaseURL: srv.URL})

		syncPath := filepath.Join(t.TempDir(), "sync.json")
		j, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}

		gen := newTestMessage(owner, "/help", 9001)
		gen.MessageState = ilink.MessageStateGenerating
		l1, err := j.RecordBatch("c1", []ilink.WeixinMessage{gen})
		if err != nil || l1[0] == nil {
			t.Fatalf("RecordBatch gen: leases=%+v err=%v", l1, err)
		}

		h := newTestHandler()
		h.HandleMessage(ilink.WithMessageLease(context.Background(), l1[0]), client, gen)
		h.waitForIdle()
		if got := len(sent.snapshot()); got != 0 {
			t.Fatalf("expected 0 replies for generating state, got %d", got)
		}

		fin := newTestMessage(owner, "/help", 9001)
		l2, err := j.RecordBatch("c2", []ilink.WeixinMessage{fin})
		if err != nil || l2[0] == nil {
			t.Fatalf("RecordBatch fin after generating: leases=%+v err=%v", l2, err)
		}
		h.HandleMessage(ilink.WithMessageLease(context.Background(), l2[0]), client, fin)
		h.waitForIdle()

		got := sent.snapshot()
		if len(got) != 1 || got[0] != wantHelp {
			t.Fatalf("sent after finish = %q, want [%q]", got, wantHelp)
		}
	})

	t.Run("direct duplicate HandleMessage call keeps pending lease intact", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		srv, _ := newFakeIlinkServer(t)
		defer srv.Close()
		client := ilink.NewClient(&ilink.Credentials{BotToken: "tok", ILinkBotID: "bot-direct-dup@im.bot", BaseURL: srv.URL})

		syncPath := filepath.Join(t.TempDir(), "sync.json")
		j, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}

		blocker := &blockingChatAgent{started: make(chan struct{})}
		h := newTestHandler()
		h.SetDefaultAgent("codex", blocker)

		m1 := newTestMessage(owner, "@codex block", 9101)
		m2 := newTestMessage(owner, "/help", 9102)
		leases, err := j.RecordBatch("c1", []ilink.WeixinMessage{m1, m2})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		h.HandleMessage(ilink.WithMessageLease(ctx, leases[0]), client, m1)
		<-blocker.started

		// Queue m2 behind the running m1, then invoke HandleMessage again with a duplicate m2.
		h.HandleMessage(ilink.WithMessageLease(ctx, leases[1]), client, m2)
		h.HandleMessage(ilink.WithMessageLease(ctx, leases[1]), client, m2)

		cancel()
		h.WaitForDrain(2 * time.Second)

		reopened, err := ilink.NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		pending := reopened.Pending()
		if len(pending) != 1 || pending[0].Message.MessageID != 9102 {
			t.Fatalf("pending after duplicate HandleMessage = %+v, want message 9102", pending)
		}
	})
}
