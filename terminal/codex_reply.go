package terminal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

const requestPrefix = "[weclaw:"

type CodexReply struct {
	ExpiresAt  time.Time `json:"expires_at"`
	PromptHash string    `json:"prompt_hash"`
	ThreadID   string    `json:"thread_id,omitempty"`
	TurnID     string    `json:"turn_id,omitempty"`
}

func promptDigest(text string) string {
	hash := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(hash[:])
}

func (m *Manager) armCodexReply(b *Binding, request, prompt string) error {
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
	b.CodexReplies[request] = CodexReply{ExpiresAt: now.Add(DefaultIdleTimeout), PromptHash: promptDigest(prompt), ThreadID: b.CodexThread}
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
