package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

func TestWeChatCodexReplyScope(t *testing.T) {
	for _, scenario := range []string{"delivered", "mixed draft", "local steer", "rebound", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			owner := config.OwnerUserIDs()[0]
			path := filepath.Join(t.TempDir(), "terminal_state.json")
			bridge := &fakeBridge{sessions: []SessionInfo{{Index: 1, SessionID: "iterm"}}}
			mgr := NewManager(bridge, path)
			if _, err := mgr.UseSession(ctx, "bot", owner, 1); err != nil {
				t.Fatal(err)
			}
			const request = "fixture"
			const prompt = "[Image #1] 同一个问题\n[weclaw:fixture]"
			b := mgr.currentBinding("bot", owner)
			b.CodexThread = "thread"
			if err := mgr.armCodexReply(b, request, prompt); err != nil {
				t.Fatal(err)
			}
			hook := func(name, thread, turn, text string) *ResultNotification {
				event := map[string]string{"hook_event_name": name, "session_id": thread, "turn_id": turn}
				if name == "Stop" {
					event["last_assistant_message"] = text
				} else {
					event["prompt"] = text
				}
				body, _ := json.Marshal(event)
				req, err := CodexHookNotification(path, bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				return req
			}
			if hook("Stop", "thread", "other", "本机回答") != nil || hook("UserPromptSubmit", "thread", "other", "同一个问题") != nil || hook("UserPromptSubmit", "other-thread", "turn", prompt) != nil {
				t.Fatal("unrelated text left the hook")
			}
			if scenario == "mixed draft" {
				if hook("UserPromptSubmit", "thread", "turn", "本地草稿"+prompt) != nil {
					t.Fatal("mixed prompt claimed a grant")
				}
				return
			}
			claim := hook("UserPromptSubmit", "thread", "turn", prompt)
			if claim == nil || claim.Text != "" || claim.Source != "codex-submit" {
				t.Fatalf("bad claim: %+v", claim)
			}
			if _, _, send, err := mgr.HandleCodexHook(*claim); send || err != nil {
				t.Fatalf("claim sent=%v err=%v", send, err)
			}
			if hook("Stop", "other", "turn", "其他线程") != nil || hook("Stop", "thread", "other", "其他轮次") != nil {
				t.Fatal("wrong turn reached transport")
			}
			result := hook("Stop", "thread", "turn", "微信结果")
			if result == nil || result.Text != "微信结果" {
				t.Fatal("matching answer missing")
			}
			switch scenario {
			case "local steer":
				cancel := hook("UserPromptSubmit", "thread", "turn", "本机新指令")
				if cancel == nil || cancel.Source != "codex-cancel" || cancel.Text != "" {
					t.Fatalf("cancel=%+v", cancel)
				}
				_, _, _, err := mgr.HandleCodexHook(*cancel)
				if err != nil {
					t.Fatal(err)
				}
			case "rebound":
				if _, err := mgr.UseSession(ctx, "bot", owner, 1); err != nil {
					t.Fatal(err)
				}
			case "expired":
				mgr.now = func() time.Time { return time.Now().Add(time.Hour) }
			}
			for i := 0; i < 2; i++ {
				bot, user, sent, err := mgr.HandleCodexHook(*result)
				want := scenario == "delivered" && i == 0
				if err != nil || sent != want || (sent && (bot != "bot" || user != owner)) {
					t.Fatalf("attempt %d send=%v err=%v", i, sent, err)
				}
				// A consumed grant must also be gone after a daemon restart.
				mgr = NewManager(bridge, path)
			}
		})
	}
}

func TestCodexPaneWithDraftOrBusyDoesNotReceiveKeys(t *testing.T) {
	for _, screen := range []string{
		"\n› unfinished draft\n\n  status line\n ← for agents · ? for shortcuts",
		"\n› Ask Codex to do anything\n\n  status line\n ⚠ 2 warnings · f2 to view", // identical text typed by hand
		"Working (esc to interrupt)\n\n› Ask Codex to do anything\n\n ← for agents · ? for shortcuts",
		">_ Session status\n Overview Configuration Session\n Session: old\n esc close",
		"Approaching rate limits\n› 1. Switch model\n  2. Keep current model\n  enter select · esc back",
	} {
		bridge := &fakeBridge{snapText: screen, sessions: []SessionInfo{{Index: 1, SessionID: "pane", JobName: "codex"}}}
		m := NewManager(bridge, "")
		owner := config.OwnerUserIDs()[0]
		if _, err := m.UseSession(context.Background(), "bot", owner, 1); err != nil {
			t.Fatal(err)
		}
		if err := m.SendCodexTurn(context.Background(), "bot", owner, "pane", "test", nil); err == nil {
			t.Fatal("sent despite occupied pane")
		}
		if len(bridge.sentKeys)+len(bridge.sentTexts) != 0 {
			t.Fatal("modified local draft or panel")
		}
	}
}

type redrawingComposer struct {
	fakeBridge
	frames []string
}

func (b *redrawingComposer) Snap(context.Context, string) (string, error) {
	if len(b.frames) == 0 {
		return b.snapText, nil
	}
	frame := b.frames[0]
	b.frames = b.frames[1:]
	return frame, nil
}
func TestComposerRedrawAndFeedback(t *testing.T) {
	const ready = "› Ask Codex to do anything\n\n GPT-6 · project\n ← for agents · ? for shortcuts"
	panel := ">_ Session status\n Overview Configuration Session\n Session: old\n esc close"
	b := &redrawingComposer{fakeBridge: fakeBridge{snapText: ready}, frames: []string{panel, " "}}
	m := NewManager(b, "")
	if err := m.requireIdleComposer(context.Background(), "pane"); err != nil || len(b.frames) != 0 || len(b.sentKeys)+len(b.sentTexts) != 0 {
		t.Fatalf("redraw: %v", err)
	}
	for _, tc := range []struct {
		frame string
		want  error
	}{
		{ready, nil}, {panel, codexPanelOpen}, {"Working (esc to interrupt)\n\n" + ready, codexWorking},
		{"› 本机草稿\n\n ⚠ 2 warnings · f2 to view", codexHasDraft},
		{"› Ask Codex to do anything\n\n ⚠ 2 warnings · f2 to view", codexUnrecognized},
		{"› 1. Switch model\n  2. Keep current model\n enter select · esc back", codexSelection},
	} {
		if got := composerState(tc.frame); got != tc.want {
			t.Errorf("frame %q: %v, want %v", tc.frame, got, tc.want)
		}
	}
}

type switchedThreadBridge struct {
	fakeBridge
	panel       bool
	statusDraft bool
}

func (b *switchedThreadBridge) Snap(context.Context, string) (string, error) {
	if b.panel {
		return ">_ Session status\n Overview Configuration Session\n Session: 00000000-0000-4000-8000-000000000002\n ←/→ tabs · esc close", nil
	}
	if b.statusDraft {
		return " /statusline  configure\n\n› /status\n\n status", nil
	}
	return "\n› Ask Codex to do anything\n\n status line\n ← for agents · ? for shortcuts", nil
}

func (b *switchedThreadBridge) SendText(ctx context.Context, id, text string, submit bool) (SendResult, error) {
	b.statusDraft = text == "/status"
	return b.fakeBridge.SendText(ctx, id, text, submit)
}

func (b *switchedThreadBridge) SendKey(ctx context.Context, id, key string) error {
	b.statusDraft = false
	b.panel = key == "enter"
	return b.fakeBridge.SendKey(ctx, id, key)
}

func TestCodexStopChecksLiveThreadBeforeDelivery(t *testing.T) {
	b := &switchedThreadBridge{fakeBridge: fakeBridge{sessions: []SessionInfo{{Index: 1, SessionID: "pane", JobName: "codex"}}}}
	m := NewManager(b, filepath.Join(t.TempDir(), "state.json"))
	owner := config.OwnerUserIDs()[0]
	const original = "00000000-0000-4000-8000-000000000001"
	binding := &Binding{BotID: "bot", UserID: owner, SessionID: "pane", CodexThread: original, LastActivity: time.Now()}
	m.bindings[bindingKey("bot", owner)] = binding
	if err := m.armCodexReply(binding, "sample", "test\n[weclaw:sample]"); err != nil {
		t.Fatal(err)
	}
	req := ResultNotification{Source: "codex-submit", SessionID: "pane", ThreadID: original, TurnID: "turn", RequestID: "sample", PromptHash: binding.CodexReplies["sample"].PromptHash}
	if _, _, sent, err := m.HandleCodexHook(req); sent || err != nil {
		t.Fatal(sent, err)
	}
	req.Source, req.Text = "codex", "old answer"
	_, _, send, err := m.verifyCodexStop(context.Background(), req)
	if send || err == nil || !strings.Contains(err.Error(), "切换 Codex 聊天") || m.claimedCodexBinding(req) != nil || b.panel {
		t.Fatalf("send=%v err=%v panel=%v", send, err, b.panel)
	}
}
