package terminal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// BoundJob checks the live foreground job. A saved binding survives a CLI
// exit and by itself cannot distinguish the Codex composer from a shell.
func (m *Manager) BoundJob(ctx context.Context, botID, userID, id string) (string, error) {
	s, err := m.boundSession(ctx, botID, userID, id)
	return strings.ToLower(strings.TrimSpace(s.JobName)), err
}

func (m *Manager) boundSession(ctx context.Context, botID, userID, id string) (SessionInfo, error) {
	current, ok := m.CurrentSessionID(botID, userID)
	if !ok || current != id {
		return SessionInfo{}, errors.New("终端绑定已改变，本轮未提交。")
	}
	sessions, err := m.bridge.ListSessions(ctx)
	if err != nil {
		return SessionInfo{}, fmt.Errorf("无法确认终端前台程序，本轮未提交：%w", err)
	}
	for _, session := range sessions {
		if session.SessionID == id {
			return session, nil
		}
	}
	return SessionInfo{}, errors.New("目标终端已关闭，本轮未提交。")
}

func weChatExcerpt(text string, images int) string {
	if images > 0 {
		return fmt.Sprintf("%d 张图片", images)
	}
	return truncateAudit(strings.Join(strings.Fields(RedactSecrets(text)), " "), 32)
}

func (m *Manager) explainBusy(ctx context.Context, b *Binding, cause error, current string) error {
	var busy workingPane
	if !errors.As(cause, &busy) {
		return cause
	}
	window := "当前窗口"
	lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	s, err := m.boundSession(lookup, b.BotID, b.UserID, b.SessionID)
	if err == nil && s.Index > 0 {
		window = fmt.Sprintf("%d 号窗口", s.Index)
	}
	task := "其他任务"
	m.mu.Lock()
	r, ok := b.CodexReplies[busy.request]
	if err == nil && strings.EqualFold(s.JobName, "codex") && m.bindings[bindingKey(b.BotID, b.UserID)] == b &&
		ok && r.preview != "" && r.ScreenHash == busy.screenHash && r.ThreadID == b.CodexThread && r.TurnID != "" && m.now().Before(r.ExpiresAt) && !m.checkingStops[busy.request] {
		task = "你之前发的「" + r.preview + "」"
	}
	m.mu.Unlock()
	return composerError(fmt.Sprintf("%s正在处理%s。\n刚发的「%s」未提交。发 /snap 可查看进度，等窗口空闲后再发。", window, task, current))
}

// codexDraft returns the last visible composer, excluding earlier user turns
// and the status bar. Wrapped attachment labels can span several screen rows.
func codexDraft(screen string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(screen, "\x00", " "), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "›" && !strings.HasPrefix(line, "› ") {
			continue
		}
		draft := []string{strings.TrimSpace(strings.TrimPrefix(line, "›"))}
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) == "" {
				break
			}
			draft = append(draft, strings.TrimSpace(next))
		}
		return strings.Join(strings.Fields(strings.Join(draft, " ")), " "), true
	}
	return "", false
}

func (m *Manager) waitCodexDraft(ctx context.Context, id string, matches func(string) bool) error {
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		screen, err := m.bridge.Snap(wait, id)
		if err == nil {
			if draft, ok := codexDraft(screen); ok && matches(draft) {
				return nil
			}
		}
		select {
		case <-wait.Done():
			return errors.New("未能在 Codex 输入框确认图文草稿，本轮未提交。请检查原窗口。")
		case <-time.After(60 * time.Millisecond):
		}
	}
}

// SendCodexTurn stages local images in the pinned TUI. Only the final Enter
// submits. The calling chat queue serializes input and cancels pending turns.
func (m *Manager) SendCodexTurn(ctx context.Context, botID, userID, id, text string, paths []string) error {
	return m.SendCodexTurnAt(ctx, botID, userID, id, text, paths, time.Now())
}

func (m *Manager) SendCodexTurnAt(ctx context.Context, botID, userID, id, text string, paths []string, received time.Time) error {
	requestID := uuid.NewString()
	log.Printf("[terminal] Codex input received_ms=%d request=%.8s", received.UnixMilli(), requestID)
	m.codexUI.Lock()
	defer m.codexUI.Unlock()
	b := m.currentBinding(botID, userID)
	if b == nil || b.SessionID != id {
		return errCodexBinding
	}
	check := func() error {
		return m.checkCodexPane(ctx, b)
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
		return errors.New("文字含终端控制字符，本轮未提交。")
	}
	preview := weChatExcerpt(text, len(paths))
	_, err := m.pairCodexThread(ctx, b)
	if err != nil {
		log.Printf("[terminal] Codex input blocked step=pair time_ms=%d request=%.8s reason=%v", m.now().UnixMilli(), requestID, err)
		return m.explainBusy(ctx, b, err, preview)
	}
	if err := m.requireIdleComposer(ctx, id); err != nil {
		log.Printf("[terminal] Codex input blocked step=composer time_ms=%d request=%.8s reason=%v", m.now().UnixMilli(), requestID, err)
		return m.explainBusy(ctx, b, err, preview)
	}
	draft := "Ask Codex to do anything"
	var labels []string
	for i, path := range paths {
		if !filepath.IsAbs(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return errors.New("图片路径无效，本轮未提交。")
		}
		if err := check(); err != nil {
			return err
		}
		if _, err := m.bridge.SendText(ctx, id, "\x1b[200~"+path+"\x1b[201~", false); err != nil {
			return m.writeError(ctx, b, err)
		}
		labels = append(labels, fmt.Sprintf("[Image #%d]", i+1))
		draft = strings.Join(labels, " ")
		if err := m.waitCodexDraft(ctx, id, func(s string) bool { return s == draft }); err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	// The bridge brackets multiline input. The submit hook receives this
	// one-time suffix together with the native Codex thread and turn IDs.
	text += "\n" + requestPrefix + requestID + "]"
	if _, err := m.bridge.SendText(ctx, id, text, false); err != nil {
		return m.writeError(ctx, b, err)
	}
	if err := m.waitCodexDraft(ctx, id, func(s string) bool {
		return s != "" && s != draft && (len(labels) == 0 || strings.HasPrefix(s, draft+" "))
	}); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := m.armCodexReply(b, requestID, strings.Join(labels, " ")+" "+text, preview); err != nil {
		return err
	}
	if err := m.bridge.SendKey(ctx, id, "enter"); err != nil {
		m.discardCodexReply(botID, userID, requestID)
		return m.writeError(ctx, b, fmt.Errorf("无法确认本轮是否已提交，请先检查原窗口：%w", err))
	}
	m.touch(botID, userID)
	log.Printf("[terminal] Codex input submitted time_ms=%d request=%.8s", time.Now().UnixMilli(), requestID)
	return nil
}
