package ilink

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// ErrSessionExpired means the bot credential is no longer valid and requires login.
var ErrSessionExpired = errors.New("wechat session expired")

const (
	maxConsecutiveFailures = 5
	initialBackoff         = 3 * time.Second
	maxBackoff             = 60 * time.Second
	errCodeSessionExpired  = -14
)

// MessageHandler is called for each received message.
type MessageHandler func(ctx context.Context, client *Client, msg WeixinMessage)

// Monitor manages the long-poll loop for receiving messages.
type Monitor struct {
	client       *Client
	handler      MessageHandler
	journal      *InboundJournal
	failures     int
	lastActivity time.Time
}

// NewMonitor creates a new long-poll monitor.
func NewMonitor(client *Client, handler MessageHandler) (*Monitor, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	accountID := NormalizeAccountID(client.BotID())
	bufPath := filepath.Join(home, ".weclaw", "accounts", accountID+".sync.json")
	return newMonitorAt(client, handler, bufPath)
}

func newMonitorAt(client *Client, handler MessageHandler, bufPath string) (*Monitor, error) {
	journal, err := NewInboundJournal(bufPath)
	if err != nil {
		return nil, err
	}
	if cursor := journal.Cursor(); cursor != "" {
		log.Printf("[monitor] loaded sync buf from %s", bufPath)
	}
	return &Monitor{
		client:       client,
		handler:      handler,
		journal:      journal,
		lastActivity: time.Now(),
	}, nil
}

// Run starts the long-poll loop. It blocks until ctx is cancelled.
// Automatically recovers from errors with exponential backoff.
func (m *Monitor) Run(ctx context.Context) error {
	botID := m.client.BotID()
	log.Printf("[monitor] bot=%s starting long-poll loop", botID)

	if err := m.client.NotifyStart(ctx); err != nil {
		log.Printf("[monitor] bot=%s notifystart failed: %v", botID, err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := m.client.NotifyStop(stopCtx); err != nil {
			log.Printf("[monitor] bot=%s notifystop failed: %v", botID, err)
		}
	}()

	if n := m.journal.InterruptedCount(); n > 0 {
		log.Printf("[monitor] bot=%s WARNING: %d interrupted inbound message(s) retained without automatic replay", botID, n)
	}
	for _, pending := range m.journal.Pending() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msgCtx := WithMessageLease(ctx, pending.Lease)
		logRefMsgProbe(botID, pending.Message)
		m.handler(msgCtx, m.client, pending.Message)
	}

	nextPollTimeout := longPollTimeout

	for {
		select {
		case <-ctx.Done():
			log.Printf("[monitor] bot=%s shutting down", botID)
			return ctx.Err()
		default:
		}

		resp, err := m.client.GetUpdatesWithTimeout(ctx, m.journal.Cursor(), nextPollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			m.failures++
			backoff := m.calcBackoff()
			log.Printf("[monitor] bot=%s GetUpdates error (%d/%d, backoff=%s): %v",
				botID, m.failures, maxConsecutiveFailures, backoff, err)
			if m.failures == maxConsecutiveFailures {
				log.Printf("[monitor] bot=%s WARNING: %d consecutive failures. If this persists, run `weclaw login` to re-authenticate.", botID, maxConsecutiveFailures)
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}

		// Reset failure counter on any successful response
		m.failures = 0
		m.lastActivity = time.Now()

		if resp.LongPollingTimeoutMs > 0 {
			nextPollTimeout = time.Duration(resp.LongPollingTimeoutMs) * time.Millisecond
		}

		// Session expired / stale token — reset a stale sync buf once, then stop this account.
		if resp.ErrCode == errCodeSessionExpired || resp.Ret == errCodeSessionExpired {
			if m.journal.Cursor() != "" {
				log.Printf("[monitor] bot=%s session expired, resetting sync buf", botID)
				if err := m.journal.ResetCursor(); err != nil {
					log.Printf("[monitor] bot=%s failed to reset sync buf: %v", botID, err)
					return err
				}
				continue
			}
			// Sync buf already empty and the server still returns session expired:
			// the credential itself is invalid. Do not hammer the API in a retry loop.
			log.Printf("[monitor] bot=%s WARNING: WeChat session expired and cannot be auto-recovered; monitoring stopped. Run `weclaw login` to re-authenticate.", botID)
			return fmt.Errorf("%w: bot=%s", ErrSessionExpired, botID)
		}

		// Other server errors
		if resp.Ret != 0 || resp.ErrCode != 0 {
			m.failures++
			backoff := m.calcBackoff()
			log.Printf("[monitor] bot=%s server error (backoff=%s): ret=%d errcode=%d errmsg=%s",
				botID, backoff, resp.Ret, resp.ErrCode, resp.ErrMsg)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}

		// Persist cursor and inbound messages atomically before dispatching.
		var leases []*MessageLease
		if resp.GetUpdatesBuf != "" || len(resp.Msgs) > 0 {
			var recordErr error
			leases, recordErr = m.journal.RecordBatch(resp.GetUpdatesBuf, resp.Msgs)
			if recordErr != nil {
				log.Printf("[monitor] bot=%s failed to persist inbound batch, stopping monitor to prevent message loss: %v", botID, recordErr)
				return recordErr
			}
		}

		// Dispatch messages synchronously in FIFO order; Handler enqueues onto per-chat queues without blocking.
		for i, msg := range resp.Msgs {
			if i >= len(leases) || leases[i] == nil {
				log.Printf("[monitor] bot=%s skipping duplicate inbound message id=%s", botID, msg.MessageID.String())
				continue
			}
			msgCtx := WithMessageLease(ctx, leases[i])
			logRefMsgProbe(botID, msg)
			m.handler(msgCtx, m.client, msg)
		}
	}
}

// calcBackoff returns an exponential backoff duration capped at maxBackoff.
func (m *Monitor) calcBackoff() time.Duration {
	d := initialBackoff
	for i := 1; i < m.failures; i++ {
		d *= 2
		if d > maxBackoff {
			return maxBackoff
		}
	}
	return d
}

// FormatMessageSummary returns a short description of a message for logging.
func FormatMessageSummary(msg WeixinMessage) string {
	text := ""
	for _, item := range msg.ItemList {
		if item.Type == ItemTypeText && item.TextItem != nil {
			text = item.TextItem.Text
			break
		}
	}
	if len(text) > 50 {
		text = text[:50] + "..."
	}
	return fmt.Sprintf("from=%s type=%d state=%d text=%q", msg.FromUserID, msg.MessageType, msg.MessageState, text)
}
