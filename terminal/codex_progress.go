package terminal

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

type CodexNoticeSender func(ctx context.Context, botID, userID, text string) error

// HandleCodexInput acknowledges a native submit once. Sending the receipt is
// best effort: a transport failure must not undo or retry the actual input.
func (m *Manager) HandleCodexInput(ctx context.Context, req ResultNotification, send CodexNoticeSender) (bool, error) {
	if req.Source != "codex-submit" && req.Source != "codex-cancel" {
		return false, nil
	}
	m.codexUI.Lock()
	bot, user, _, err := m.HandleCodexHook(req)
	if bot == "" || err != nil || req.Source == "codex-cancel" {
		m.codexUI.Unlock()
		return bot != "" && err == nil, err
	}
	// Return to Codex immediately. The worker keeps the pane lock until the
	// receipt finishes so even a fast final answer cannot overtake it.
	go func() {
		defer m.codexUI.Unlock()
		noticeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		text := "已提交到当前 Codex 窗口，完成后会在这里回复。"
		lookup, stop := context.WithTimeout(noticeCtx, time.Second)
		if session, err := m.boundSession(lookup, bot, user, req.SessionID); err == nil && session.Index > 0 {
			text = fmt.Sprintf("已提交到 %d 号窗口，完成后会在这里回复。", session.Index)
		}
		stop()
		if err := send(noticeCtx, bot, user, text); err != nil {
			log.Printf("[terminal] Codex receipt request=%.8s failed: %v", req.RequestID, err)
		}
	}()
	return true, nil
}

// Only persisted, natively claimed turns have a schedule. Checking the clock
// does not read a pane or contact WeChat until that turn has a reminder due.
func (m *Manager) RunCodexReminders(ctx context.Context, send CodexNoticeSender) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.sendDueCodexReminders(ctx, send)
		}
	}
}

func (m *Manager) sendDueCodexReminders(ctx context.Context, send CodexNoticeSender) {
	m.mu.Lock()
	now := m.now()
	var due []ResultNotification
	for _, b := range m.bindings {
		for id, r := range b.CodexReplies {
			if !r.NextReminder.IsZero() && !now.Before(r.NextReminder) && now.Before(r.ExpiresAt) && !m.checkingStops[id] {
				due = append(due, ResultNotification{SessionID: b.SessionID, ThreadID: r.ThreadID, TurnID: r.TurnID, RequestID: id})
			}
		}
	}
	m.mu.Unlock()
	for _, req := range due {
		m.sendCodexReminder(ctx, req, send)
	}
}

func (m *Manager) sendCodexReminder(ctx context.Context, req ResultNotification, send CodexNoticeSender) {
	m.codexUI.Lock()
	defer m.codexUI.Unlock()
	b := m.claimedCodexBinding(req)
	if b == nil || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	m.mu.Lock()
	r := b.CodexReplies[req.RequestID]
	now := m.now()
	stopping := m.checkingStops[req.RequestID]
	m.mu.Unlock()
	if r.SubmittedAt.IsZero() || r.NextReminder.IsZero() || now.Before(r.NextReminder) || stopping {
		return
	}
	elapsed := now.Sub(r.SubmittedAt)
	text, verified := m.codexReminderText(ctx, b, req.RequestID, r, int(elapsed/time.Minute))

	// A Stop can arrive while the read-only pane check is in flight.
	m.mu.Lock()
	r, ok := b.CodexReplies[req.RequestID]
	now = m.now()
	if !ok || m.bindings[bindingKey(b.BotID, b.UserID)] != b || r.NextReminder.IsZero() ||
		m.checkingStops[req.RequestID] || !now.Before(r.ExpiresAt) || m.expireStaleLocked(bindingKey(b.BotID, b.UserID)) {
		m.mu.Unlock()
		return
	}
	if verified {
		// A confirmed active turn is not idle, even when its owner has been
		// waiting more than 30 minutes. An ambiguous screen cannot renew it.
		b.LastActivity = now
		r.ExpiresAt = now.Add(DefaultIdleTimeout)
	}
	// Reserve this interval before network I/O; an ambiguous send or restart
	// must never replay it. Skip intervals missed while the service was down.
	const every = 5 * time.Minute
	r.NextReminder = r.SubmittedAt.Add(time.Minute + ((elapsed-time.Minute)/every+1)*every)
	b.CodexReplies[req.RequestID] = r
	err := m.saveLocked()
	m.mu.Unlock()
	if err != nil || text == "" {
		return
	}
	if err := send(ctx, b.BotID, b.UserID, text+"发 /snap 可查看进度。"); err != nil {
		log.Printf("[terminal] Codex reminder request=%.8s failed: %v", req.RequestID, err)
	}
}

func (m *Manager) codexReminderText(ctx context.Context, b *Binding, request string, r CodexReply, minutes int) (string, bool) {
	session, err := m.boundSession(ctx, b.BotID, b.UserID, b.SessionID)
	if err != nil || session.Index < 1 || !strings.EqualFold(session.JobName, "codex") {
		return "", false
	}
	screen, err := m.codexScreen(ctx, b.SessionID)
	if err != nil || composerState(screen) != codexWorking {
		return "", false
	}
	frame := visibleWorkingPane(screen)
	if !frame.hasPrompt {
		return fmt.Sprintf("消息提交到 %d 号窗口已过 %d 分钟，微信仍在等这条消息的回复。", session.Index, minutes), false
	}
	if frame.request != request || frame.screenHash != r.ScreenHash {
		return "", false
	}
	return fmt.Sprintf("%d 号窗口仍在处理，已用时 %d 分钟。", session.Index, minutes), true
}
