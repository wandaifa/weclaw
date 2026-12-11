package terminal

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

const (
	progressID      = "e1611866-c8fd-4f67-a073-8e8d5a996f76"
	progressPrompt  = "整理清单\n[weclaw:" + progressID + "]"
	progressBusy    = "• Working (esc to interrupt)\n\n› Ask Codex to do anything"
	progressReceipt = "已提交到 5 号窗口，完成后会在这里回复。"
)

func newProgressTurn(t *testing.T, path string) (*Manager, *fakeBridge, ResultNotification) {
	t.Helper()
	owner := config.OwnerUserIDs()[0]
	bridge := &fakeBridge{sessions: []SessionInfo{{Index: 5, SessionID: "pane", JobName: "codex"}, {Index: 6, SessionID: "other", JobName: "zsh"}},
		snapText: "› 整理清单\n  [weclaw:" + progressID + "]\n\n" + progressBusy}
	m := NewManager(bridge, path)
	b := &Binding{BotID: "bot", UserID: owner, SessionID: "pane", CodexThread: "thread", LastActivity: m.now()}
	m.bindings[bindingKey("bot", owner)] = b
	if err := m.armCodexReply(b, progressID, progressPrompt, "整理清单"); err != nil {
		t.Fatal(err)
	}
	return m, bridge, ResultNotification{Source: "codex-submit", SessionID: "pane", ThreadID: "thread", TurnID: "turn", RequestID: progressID, PromptHash: promptDigest(progressPrompt)}
}

func TestCodexProgressClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m, bridge, req := newProgressTurn(t, "")
		owner := config.OwnerUserIDs()[0]
		messages := make(chan string, 16)
		send := func(_ context.Context, bot, user, text string) error {
			if bot != "bot" || user != owner {
				t.Error("wrong recipient")
			}
			messages <- text
			return nil
		}
		go m.RunCodexReminders(ctx, send)
		for _, want := range []bool{true, false} {
			if accepted, err := m.HandleCodexInput(ctx, req, send); err != nil || accepted != want {
				t.Fatalf("submit accepted=%v err=%v", accepted, err)
			}
		}
		synctest.Wait()
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if len(messages) != 1 || <-messages != progressReceipt {
			t.Fatal("expected only the receipt before the first minute")
		}
		if _, err := m.UseSession(ctx, "bot", owner, 5); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12 * time.Minute)
		synctest.Wait()
		checkMinutes := func(minutes ...int) {
			t.Helper()
			if len(messages) != len(minutes) {
				t.Fatalf("got %d notices, want %v", len(messages), minutes)
			}
			for _, n := range minutes {
				if got := <-messages; got != fmt.Sprintf("5 号窗口仍在处理，已用时 %d 分钟。发 /snap 可查看进度。", n) {
					t.Fatal(got)
				}
			}
		}
		checkMinutes(1, 6, 11)
		if len(bridge.sentKeys)+len(bridge.sentTexts) != 0 {
			t.Fatal("progress check wrote to the pane")
		}
		time.Sleep(24 * time.Minute)
		synctest.Wait()
		checkMinutes(16, 21, 26, 31, 36)
		req.Source = "codex-cancel"
		if ok, err := m.HandleCodexInput(ctx, req, send); !ok || err != nil {
			t.Fatalf("cancel: %v %v", ok, err)
		}
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		checkMinutes()
	})
}

func TestCodexProgressScopeAndRestart(t *testing.T) {
	for _, scenario := range []string{"restart", "scrolled", "local prompt", "altered prompt", "different job", "finished", "idle", "switch back", "exit", "unclaimed", "failed send"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.json")
			m, bridge, req := newProgressTurn(t, path)
			start := m.now()
			m.now = func() time.Time { return start }
			owner := config.OwnerUserIDs()[0]
			var messages []string
			send := func(_ context.Context, _, _ string, text string) error {
				messages = append(messages, text)
				if scenario == "failed send" {
					return errors.New("unknown delivery")
				}
				return nil
			}
			if scenario == "unclaimed" {
				req.PromptHash = "other"
			}
			if _, err := m.HandleCodexInput(ctx, req, send); err != nil {
				t.Fatal(err)
			}
			m.codexUI.Lock()
			m.codexUI.Unlock() // The receipt is on the wire before the simulated restart.
			switch scenario {
			case "scrolled":
				bridge.snapText = progressBusy
			case "local prompt":
				bridge.snapText = "› 电脑上的任务\n\n" + progressBusy
			case "altered prompt":
				bridge.snapText = "› 不同任务\n  [weclaw:" + progressID + "]\n\n" + progressBusy
			case "different job":
				bridge.sessions[0].JobName = "zsh"
			case "idle":
				bridge.snapText = "› Ask Codex to do anything\n\n ← for agents · ? for shortcuts"
			case "finished":
				req.Source, req.Text = "codex", "正式答案"
				if _, _, sent, err := m.HandleCodexHook(req); !sent || err != nil {
					t.Fatalf("final: %v %v", sent, err)
				}
			case "exit":
				m.Exit("bot", owner)
			case "switch back":
				if _, err := m.UseSession(ctx, "bot", owner, 6); err != nil {
					t.Fatal(err)
				}
				if _, err := m.UseSession(ctx, "bot", owner, 5); err != nil {
					t.Fatal(err)
				}
			}
			// Restart after missing two slots. Only the current interval may send.
			m = NewManager(bridge, path)
			m.now = func() time.Time { return start.Add(13 * time.Minute) }
			m.sendDueCodexReminders(ctx, send)
			m = NewManager(bridge, path)
			m.now = func() time.Time { return start.Add(14 * time.Minute) }
			m.sendDueCodexReminders(ctx, send)
			want := []string{progressReceipt}
			switch scenario {
			case "unclaimed":
				want = nil
			case "restart", "failed send":
				want = append(want, "5 号窗口仍在处理，已用时 13 分钟。发 /snap 可查看进度。")
			case "scrolled":
				want = append(want, "消息提交到 5 号窗口已过 13 分钟，微信仍在等这条消息的回复。发 /snap 可查看进度。")
			}
			if !slices.Equal(messages, want) {
				t.Fatalf("got %v, want %v", messages, want)
			}
		})
	}
}

func TestFastCodexStopWhileReceiptIsSending(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.json")
	m, bridge, req := newProgressTurn(t, path)
	m.bridge = &switchedThreadBridge{fakeBridge: *bridge}
	// The test bridge opens a real-shaped /status panel for this thread.
	const liveThread = "00000000-0000-4000-8000-000000000002"
	b := m.currentBinding("bot", config.OwnerUserIDs()[0])
	b.CodexThread, req.ThreadID = liveThread, liveThread
	r := b.CodexReplies[progressID]
	r.ThreadID = liveThread
	b.CodexReplies[progressID] = r

	receiptStarted, release := make(chan struct{}), make(chan struct{})
	if ok, err := m.HandleCodexInput(ctx, req, func(context.Context, string, string, string) error {
		close(receiptStarted)
		<-release
		return nil
	}); !ok || err != nil {
		t.Fatalf("submit: %v %v", ok, err)
	}
	<-receiptStarted
	final := make(chan struct{}, 1)
	req.Source, req.Text = "codex", "完成"
	if !m.QueueCodexStop(ctx, req, func(context.Context, string, string) error { final <- struct{}{}; return nil }) {
		t.Fatal("Stop not accepted")
	}
	reloaded := NewManager(bridge, path)
	pending := reloaded.currentBinding("bot", b.UserID).CodexReplies[progressID]
	if !pending.NextReminder.IsZero() {
		t.Error("Stop left a persisted reminder")
	}
	select {
	case <-final:
		t.Error("final overtook receipt")
	default:
	}
	close(release)
	select {
	case <-final:
	case <-time.After(3 * time.Second):
		t.Fatal("final not delivered")
	}
}
