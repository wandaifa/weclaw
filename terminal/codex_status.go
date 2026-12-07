package terminal

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

var errCodexBusy = errors.New("Codex 正忙、留有草稿或未显示空输入框，请在终端空闲后再试。")
var errCodexBinding = errors.New("终端绑定已改变，请重新选择会话。")

func idleCodex(screen string) bool {
	draft, ok := codexDraft(screen)
	// The idle animation in a fresh TUI draws Braille particles around the placeholder.
	trimArt := func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x2800 && r <= 0x28ff) }
	i := strings.LastIndex(screen, "\n›")
	trimmed := strings.TrimSpace(screen)
	footer := trimmed[strings.LastIndex(trimmed, "\n")+1:]
	if !ok || i < 0 || !strings.Contains(footer, "? for shortcuts") {
		return false
	}
	line := strings.SplitN(screen[i+len("\n›"):], "\n", 2)[0]
	return strings.TrimFunc(line, trimArt) == "Ask Codex to do anything" &&
		strings.HasPrefix(draft, "Ask Codex to do anything") &&
		!strings.Contains(strings.ToLower(screen[max(0, i-280):]), "esc to interrupt")
}

func statusPanel(screen string) string {
	const header = ">_ Session status"
	i := strings.LastIndex(screen, header)
	if i < 0 {
		return ""
	}
	panel := screen[i+len(header):]
	if !strings.Contains(strings.Join(strings.Fields(panel), " "), "Overview Configuration Session") ||
		!strings.HasSuffix(strings.TrimSpace(panel), "esc close") {
		return ""
	}
	return panel
}

func statusThread(panel string) string {
	for _, line := range strings.Split(panel, "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "Session:"); ok {
			id = strings.TrimSpace(id)
			if u, err := uuid.Parse(id); err == nil && u.String() == id {
				return id
			}
		}
	}
	return ""
}

func (m *Manager) codexScreen(ctx context.Context, id string) (string, error) {
	s, err := m.bridge.Snap(ctx, id)
	return strings.ReplaceAll(s, "\x00", " "), err
}

func (m *Manager) awaitCodexScreen(ctx context.Context, id string, matches func(string) bool) (string, error) {
	for {
		s, err := m.codexScreen(ctx, id)
		if err != nil || matches(s) {
			return s, err
		}
		select {
		case <-ctx.Done():
			return "", errors.New("未能在指定窗格确认 Codex 界面。")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m *Manager) currentBinding(bot, user string) *Binding {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bindingKey(bot, user)
	m.expireStaleLocked(key)
	return m.bindings[key]
}

func (m *Manager) checkCodexPane(ctx context.Context, b *Binding) error {
	if b == nil || m.currentBinding(b.BotID, b.UserID) != b {
		return errCodexBinding
	}
	job, err := m.BoundJob(ctx, b.BotID, b.UserID, b.SessionID)
	if err != nil {
		return err
	}
	if job != "codex" || m.HasPendingConfirm(b.BotID, b.UserID) {
		return errors.New("终端已退出 Codex 或正在等待确认。")
	}
	return ctx.Err()
}

// Caller serializes access to the composer. Never press Enter on unverified text.
func (m *Manager) readCodexThread(ctx context.Context, b *Binding) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	id := b.SessionID
	if err := m.checkCodexPane(ctx, b); err != nil {
		return "", err
	}
	screen, err := m.codexScreen(ctx, id)
	if err != nil {
		return "", err
	}
	if !idleCodex(screen) {
		return "", errCodexBusy
	}
	if _, err := m.bridge.SendText(ctx, id, "/status", false); err != nil {
		return "", err
	}
	_, err = m.awaitCodexScreen(ctx, id, func(s string) bool {
		draft, ok := codexDraft(s)
		return ok && draft == "/status" && strings.Contains(s, "/statusline ")
	})
	if err != nil {
		return "", err
	}
	if err := m.checkCodexPane(ctx, b); err != nil {
		return "", err
	}
	if err := m.bridge.SendKey(ctx, id, "enter"); err != nil {
		return "", err
	}
	screen, err = m.awaitCodexScreen(ctx, id, func(s string) bool { return statusPanel(s) != "" })
	if err != nil {
		return "", err
	}
	// Restore only the status panel opened here, including on cancellation.
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if s, err := m.codexScreen(cleanup, id); err == nil && statusPanel(s) != "" {
			_ = m.bridge.SendKey(cleanup, id, "esc")
			_, _ = m.awaitCodexScreen(cleanup, id, func(s string) bool { return statusPanel(s) == "" })
		}
	}()
	for tab := 0; tab < 3; tab++ {
		panel := statusPanel(screen)
		if thread := statusThread(panel); thread != "" {
			return thread, nil
		}
		if panel == "" || tab == 2 {
			break
		}
		if err := m.checkCodexPane(ctx, b); err != nil {
			return "", err
		}
		if _, err := m.bridge.SendText(ctx, id, "\x1b[C", false); err != nil {
			return "", err
		}
		screen, err = m.awaitCodexScreen(ctx, id, func(s string) bool { return statusPanel(s) != panel })
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("无法确认当前 Codex 聊天编号。")
}

func (m *Manager) pairCodexThread(ctx context.Context, b *Binding) (string, error) {
	thread, err := m.readCodexThread(ctx, b)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindings[bindingKey(b.BotID, b.UserID)] != b {
		return "", errCodexBinding
	}
	if b.CodexThread == "" {
		b.CodexReplies = nil // Older states have no independently verified pane/thread pair.
		b.CodexThread = thread
		err = m.saveLocked()
		if err != nil {
			b.CodexThread = ""
		}
	} else if b.CodexThread != thread {
		b.CodexReplies = nil
		if err := m.saveLocked(); err != nil {
			return "", err
		}
		return "", errors.New("窗格已切换 Codex 聊天，请用 /use 重新绑定。")
	}
	return thread, err
}
