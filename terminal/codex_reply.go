package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

const requestPrefix = "[weclaw:"

type CodexReply struct {
	preview      string    // Owner's WeChat excerpt, kept in memory only for busy feedback.
	ScreenHash   string    `json:"screen_hash,omitempty"` // Matches the submitted prompt after TUI line wrapping.
	SubmittedAt  time.Time `json:"submitted_at,omitzero"`
	NextReminder time.Time `json:"next_reminder,omitzero"`
	ExpiresAt    time.Time `json:"expires_at"`
	PromptHash   string    `json:"prompt_hash"`
	ThreadID     string    `json:"thread_id,omitempty"`
	TurnID       string    `json:"turn_id,omitempty"`
}

func promptDigest(text string) string {
	hash := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(hash[:])
}

func (m *Manager) armCodexReply(b *Binding, request, prompt, preview string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bindingKey(b.BotID, b.UserID)
	if !config.IsOwner(b.UserID) || m.expireStaleLocked(key) || m.bindings[key] != b || b.CodexThread == "" || b.PendingConfirm != nil {
		return errors.New("微信终端绑定已失效，本轮未提交。")
	}
	if b.CodexReplies == nil {
		b.CodexReplies = make(map[string]CodexReply)
	}
	now := m.now()
	for id, reply := range b.CodexReplies {
		if !now.Before(reply.ExpiresAt) {
			delete(b.CodexReplies, id)
		}
	}
	b.LastActivity = now
	b.CodexReplies[request] = CodexReply{
		ExpiresAt: now.Add(DefaultIdleTimeout), PromptHash: promptDigest(prompt), ThreadID: b.CodexThread,
		preview: preview, ScreenHash: promptDigest(strings.Join(strings.Fields(prompt), "")),
	}
	if err := m.saveLocked(); err != nil {
		delete(b.CodexReplies, request)
		return err
	}
	return nil
}

func (m *Manager) discardCodexReply(bot, user, request string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b := m.bindings[bindingKey(bot, user)]; b != nil {
		delete(b.CodexReplies, request)
		m.saveLocked()
	}
}

// Stop runs before the TUI becomes idle. Acknowledge the hook first; verify its
// exact pane again before consuming the grant and sending the final answer.
func (m *Manager) claimedCodexBinding(req ResultNotification) *Binding {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, b := range m.bindings {
		reply, ok := b.CodexReplies[req.RequestID]
		if ok && config.IsOwner(b.UserID) && b.SessionID == req.SessionID && req.ThreadID != "" && req.TurnID != "" &&
			b.CodexThread == req.ThreadID && reply.ThreadID == req.ThreadID && reply.TurnID == req.TurnID &&
			m.now().Before(reply.ExpiresAt) && !m.expireStaleLocked(key) {
			return b
		}
	}
	return nil
}

func (m *Manager) QueueCodexStop(ctx context.Context, req ResultNotification, send func(context.Context, string, string) error) bool {
	if req.Source != "codex" {
		return false
	}
	b := m.claimedCodexBinding(req)
	if b == nil {
		return false
	}
	m.mu.Lock()
	r, ok := b.CodexReplies[req.RequestID]
	if !ok || m.bindings[bindingKey(b.BotID, b.UserID)] != b || m.checkingStops[req.RequestID] {
		m.mu.Unlock()
		return false
	}
	if m.checkingStops == nil {
		m.checkingStops = make(map[string]bool)
	}
	m.checkingStops[req.RequestID] = true
	if !r.NextReminder.IsZero() {
		r.NextReminder = time.Time{}
		b.CodexReplies[req.RequestID] = r
		m.saveLocked()
	}
	m.mu.Unlock()
	log.Printf("[terminal] Codex Stop received time_ms=%d request=%.8s", m.now().UnixMilli(), req.RequestID)
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.checkingStops, req.RequestID)
			m.mu.Unlock()
		}()
		err := m.deliverCodexStop(ctx, req, send)
		if err != nil {
			log.Printf("[terminal] Codex completion request=%.8s failed: %v", req.RequestID, err)
		}
	}()
	return true
}

func (m *Manager) deliverCodexStop(ctx context.Context, req ResultNotification, send func(context.Context, string, string) error) error {
	var lastReason string
	for {
		b := m.claimedCodexBinding(req)
		if b == nil {
			return nil
		}
		m.codexUI.Lock()
		if m.claimedCodexBinding(req) != b {
			m.codexUI.Unlock()
			return nil
		}
		_, err := m.pairCodexThread(ctx, b)
		if err == nil {
			bot, user, ok, err := m.HandleCodexHook(req)
			// A switch or exit takes the same lock. Once acknowledged it is
			// too late for a previous pane to begin a new outbound request.
			if ok && err == nil {
				err = send(ctx, bot, user)
			}
			m.codexUI.Unlock()
			return err
		}
		m.codexUI.Unlock()
		if !errors.Is(err, errCodexBusy) {
			m.discardCodexReply(b.BotID, b.UserID, req.RequestID)
			return err
		}
		if err.Error() != lastReason {
			lastReason = err.Error()
			log.Printf("[terminal] Codex completion waiting time_ms=%d request=%.8s reason=%s", m.now().UnixMilli(), req.RequestID, lastReason)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Consume the exact grant before any external send. A repeated Stop or an
// ambiguous network failure must never send an additional copy.
func (m *Manager) HandleCodexHook(req ResultNotification) (bot, user string, send bool, err error) {
	if req.RequestID == "" || req.TurnID == "" || req.ThreadID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, b := range m.bindings {
		reply, ok := b.CodexReplies[req.RequestID]
		if !ok || b.SessionID != req.SessionID || b.CodexThread != req.ThreadID || reply.ThreadID != req.ThreadID || !config.IsOwner(b.UserID) || m.expireStaleLocked(key) || !m.now().Before(reply.ExpiresAt) {
			continue
		}
		previous := maps.Clone(b.CodexReplies)
		switch req.Source {
		case "codex-submit":
			if reply.TurnID != "" || reply.PromptHash != req.PromptHash {
				return
			}
			for id, other := range b.CodexReplies {
				if other.ThreadID == req.ThreadID && other.TurnID == req.TurnID {
					delete(b.CodexReplies, id)
				} else if other.ThreadID == req.ThreadID && !other.NextReminder.IsZero() {
					other.NextReminder = time.Time{}
					b.CodexReplies[id] = other
				}
			}
			reply.TurnID = req.TurnID
			reply.SubmittedAt = m.now()
			reply.NextReminder = reply.SubmittedAt.Add(time.Minute)
			b.CodexReplies[req.RequestID] = reply
		case "codex", "codex-cancel":
			if reply.ThreadID != req.ThreadID || reply.TurnID != req.TurnID {
				return
			}
			delete(b.CodexReplies, req.RequestID)
		default:
			return
		}
		if err = m.saveLocked(); err != nil {
			b.CodexReplies = previous
			return
		}
		log.Printf("[terminal] matched WeChat Codex callback event=%s time_ms=%d request=%.8s turn=%s", req.Source, m.now().UnixMilli(), req.RequestID, req.TurnID)
		return b.BotID, b.UserID, req.Source == "codex" && strings.TrimSpace(req.Text) != "", nil
	}
	return
}

// CodexHookNotification is the client-side privacy check. Unrelated text
// never leaves the hook process. The daemon independently checks the grant.
func CodexHookNotification(statePath string, input io.Reader) (*ResultNotification, error) {
	raw, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var bindings map[string]*Binding
	if err := json.Unmarshal(raw, &bindings); err != nil {
		return nil, err
	}
	var event struct {
		Name   string `json:"hook_event_name"`
		Thread string `json:"session_id"`
		Turn   string `json:"turn_id"`
		Prompt string `json:"prompt"`
		Answer string `json:"last_assistant_message"`
		Agent  string `json:"agent_id"`
	}
	if err := json.NewDecoder(input).Decode(&event); err != nil {
		return nil, err
	}
	if event.Thread == "" || event.Turn == "" || event.Agent != "" {
		return nil, nil
	}
	digest := promptDigest(event.Prompt)
	var cancellation *ResultNotification
	now := time.Now()
	for _, b := range bindings {
		if b == nil || !config.IsOwner(b.UserID) || b.CodexThread != event.Thread || b.SessionID == "" || now.Sub(b.LastActivity) > DefaultIdleTimeout {
			continue
		}
		for id, reply := range b.CodexReplies {
			if !now.Before(reply.ExpiresAt) || reply.ThreadID != event.Thread {
				continue
			}
			req := ResultNotification{SessionID: b.SessionID, RequestID: id, ThreadID: event.Thread, TurnID: event.Turn}
			sameTurn := reply.ThreadID == event.Thread && reply.TurnID == event.Turn
			switch {
			case event.Name == "UserPromptSubmit" && reply.TurnID == "" && digest == reply.PromptHash && strings.HasSuffix(strings.TrimSpace(event.Prompt), requestPrefix+id+"]"):
				req.Source = "codex-submit"
				req.PromptHash = reply.PromptHash
			case event.Name == "UserPromptSubmit" && sameTurn && digest != reply.PromptHash:
				req.Source = "codex-cancel"
				cancellation = &req
				continue
			case event.Name == "Stop" && sameTurn:
				req.Source = "codex"
				req.Text = event.Answer
			default:
				continue
			}
			return &req, nil
		}
	}
	return cancellation, nil
}
