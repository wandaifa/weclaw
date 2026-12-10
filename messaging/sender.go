package messaging

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/store"
	"github.com/google/uuid"
)

// NewClientID generates a new unique client ID for message correlation.
func NewClientID() string {
	return uuid.New().String()
}

// SendTypingState sends a one-off indicator for terminal sessions.
func SendTypingState(ctx context.Context, client *ilink.Client, userID, contextToken string) error {
	ticket, err := getTypingTicket(ctx, client, userID, contextToken)
	if err != nil {
		return err
	}
	return client.SendTyping(ctx, userID, ticket, ilink.TypingStatusTyping)
}

func getTypingTicket(ctx context.Context, client *ilink.Client, userID, contextToken string) (string, error) {
	response, err := client.GetConfig(ctx, userID, contextToken)
	if err != nil {
		return "", fmt.Errorf("get config for typing: %w", err)
	}
	if response.Ret != 0 || response.TypingTicket == "" {
		return "", fmt.Errorf("no typing ticket available (ret=%d)", response.Ret)
	}
	return response.TypingTicket, nil
}

const (
	typingRefreshInterval = 5 * time.Second
	typingCancelTimeout   = time.Second
	typingPauseDuration   = 2 * time.Second
	processingNoticeDelay = 20 * time.Second
)

type replyFeedbackKey struct{}

type replyFeedback struct {
	receivedAt    time.Time
	ctx           context.Context
	cancel        context.CancelFunc
	noticeStarted atomic.Bool
	typingStarted atomic.Bool
	allowPauses   atomic.Bool
	refresh       chan struct{}
}

// A merged turn keeps the first receipt. A separate context lets the final
// reply cancel the text notice while typing continues through delivery.
func withProcessingReceivedAt(ctx context.Context, receivedAt time.Time) context.Context {
	if _, ok := ctx.Value(replyFeedbackKey{}).(*replyFeedback); ok {
		return ctx
	}
	noticeCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return context.WithValue(ctx, replyFeedbackKey{}, &replyFeedback{receivedAt: receivedAt, ctx: noticeCtx, cancel: cancel, refresh: make(chan struct{}, 1)})
}

func finishProcessingNotice(ctx context.Context) {
	if state, ok := ctx.Value(replyFeedbackKey{}).(*replyFeedback); ok {
		state.cancel()
	}
}

// weChatTextSafetyLimitBytes is below the measured 16,121-byte iLink ceiling
// for a raw bot text item, leaving room for the rest of the message envelope.
const weChatTextSafetyLimitBytes = 16000

const imageGenerationNotice = "已收到生图请求，出图后发你。"

func startReplyFeedback(ctx context.Context, client *ilink.Client, userID, contextToken, nudgeText string) (context.Context, func()) {
	return startReplyFeedbackEvery(ctx, client, userID, contextToken, nudgeText, typingRefreshInterval)
}

func startReplyFeedbackEvery(ctx context.Context, client *ilink.Client, userID, contextToken, nudgeText string, interval time.Duration) (context.Context, func()) {
	ctx = withProcessingReceivedAt(ctx, time.Now())
	state := ctx.Value(replyFeedbackKey{}).(*replyFeedback)
	if nudgeText == "" {
		// Only ordinary agent replies pause. The merge window and image tasks
		// keep the continuous indicator until the turn type is known.
		state.allowPauses.Store(true)
		return startTyping(ctx, client, userID, contextToken, interval)
	}
	if client == nil || ctx.Err() != nil || !state.noticeStarted.CompareAndSwap(false, true) {
		return ctx, func() {}
	}
	ctx, stopTyping := startTyping(ctx, client, userID, contextToken, interval)
	stopParentWatch := context.AfterFunc(ctx, state.cancel)
	timer := time.AfterFunc(time.Until(state.receivedAt.Add(processingNoticeDelay)), func() {
		if ctx.Err() != nil || state.ctx.Err() != nil {
			return
		}
		if err := SendTextReply(state.ctx, client, userID, nudgeText, contextToken, NewClientID()); err != nil {
			if state.ctx.Err() == nil {
				log.Printf("[handler] failed to send processing notice: %v", err)
			}
			return
		}
		// A delivered text can clear WeChat's indicator.
		refreshReplyTyping(ctx)
	})
	return ctx, func() {
		state.cancel()
		timer.Stop()
		stopParentWatch()
		stopTyping()
	}
}

// The merge queue can start typing before dispatch. Only its first caller
// owns the worker, so nested handler cleanup cannot clear an active turn.
func startTyping(ctx context.Context, client *ilink.Client, userID, contextToken string, interval time.Duration) (context.Context, func()) {
	ctx = withProcessingReceivedAt(ctx, time.Now())
	state := ctx.Value(replyFeedbackKey{}).(*replyFeedback)
	if client == nil || ctx.Err() != nil || !state.typingStarted.CompareAndSwap(false, true) {
		return ctx, func() {}
	}
	typingCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		keepTyping(typingCtx, client, userID, contextToken, interval, state)
	}()
	return ctx, func() {
		cancel()
		// The next queued turn begins only after the bounded cancel completes.
		<-done
	}
}

func refreshReplyTyping(ctx context.Context) {
	state, ok := ctx.Value(replyFeedbackKey{}).(*replyFeedback)
	if !ok || !state.typingStarted.Load() {
		return
	}
	select {
	case state.refresh <- struct{}{}:
	default:
	}
}

func cancelTyping(ctx context.Context, client *ilink.Client, userID, ticket string) error {
	ctx, cancel := context.WithTimeout(ctx, typingCancelTimeout)
	defer cancel()
	return client.SendTyping(ctx, userID, ticket, ilink.TypingStatusCancel)
}

// Intervals are measured between pause starts, including the two seconds off.
func nextTypingPauseInterval(completedPauses int) time.Duration {
	switch completedPauses {
	case 0:
		return 5 * time.Second
	case 1, 2:
		return 6*time.Second + rand.N(time.Second)
	default:
		return 15*time.Second + rand.N(5*time.Second)
	}
}

func keepTyping(ctx context.Context, client *ilink.Client, userID, contextToken string, interval time.Duration, state *replyFeedback) {
	var ticket string
	var pauseAt time.Time
	updates := 0
	pauses := 0
	for ctx.Err() == nil {
		var err error
		if ticket == "" {
			ticket, err = getTypingTicket(ctx, client, userID, contextToken)
		}
		if err == nil {
			err = client.SendTyping(ctx, userID, ticket, ilink.TypingStatusTyping)
		}
		if err == nil {
			updates++
			if pauseAt.IsZero() {
				pauseAt = time.Now().Add(nextTypingPauseInterval(pauses))
			}
		} else if ctx.Err() == nil {
			log.Printf("[handler] failed to refresh typing state: %v", err)
			ticket = "" // Re-fetch after a rejected or expired ticket.
			pauseAt = time.Time{}
		}

		delay := interval
		if state.allowPauses.Load() && !pauseAt.IsZero() {
			delay = min(delay, time.Until(pauseAt))
		}
		select {
		case <-ctx.Done():
			continue
		case <-time.After(delay):
		case <-state.refresh:
		}
		if ctx.Err() != nil || !state.allowPauses.Load() || pauseAt.IsZero() || time.Now().Before(pauseAt) {
			continue
		}

		pauseAt = time.Time{}
		if err := cancelTyping(ctx, client, userID, ticket); err != nil {
			if ctx.Err() == nil {
				log.Printf("[handler] failed to pause typing state: %v", err)
				ticket = ""
			}
			continue
		}
		pauses++
		pauseAt = time.Now().Add(nextTypingPauseInterval(pauses))
		// The service acknowledged the pause. A refresh during this gap must
		// not relight the indicator, including when the final reply is sent.
		select {
		case <-ctx.Done():
			log.Printf("[sender] bot=%s typing ended during pause after %d accepted updates (%d pauses)", client.BotID(), updates, pauses)
			return
		case <-time.After(typingPauseDuration):
		}
		// Resuming already covers any refresh requested during the pause.
		select {
		case <-state.refresh:
		default:
		}
	}
	if ticket != "" {
		if err := cancelTyping(context.WithoutCancel(ctx), client, userID, ticket); err != nil {
			log.Printf("[handler] failed to clear typing state: %v", err)
		} else {
			log.Printf("[sender] bot=%s typing cleared after %d accepted updates (%d pauses)", client.BotID(), updates, pauses)
		}
	}
}

// ReplyMeta carries optional persistence context for a reply: which agent
// produced it and how long that took. Zero value means "not an agent reply"
// (a system/utility reply like a busy or quota notice) unless the "push"
// sentinel is used for CLI/API-initiated sends.
type ReplyMeta struct {
	Agent       string
	ElapsedMS   int64
	RawMarkdown bool
}

// SendTextReply sends a text reply to a user through the iLink API.
// If clientID is empty, a new one is generated. Agent and terminal replies
// opt into WeChat Markdown through meta. Other callers default to plain text.
func SendTextReply(ctx context.Context, client *ilink.Client, toUserID, text, contextToken, clientID string, meta ...ReplyMeta) error {
	if clientID == "" {
		clientID = NewClientID()
	}
	// NUL bytes make WeChat drop the whole message as empty (seen with terminal /snap).
	text = strings.ReplaceAll(text, "\x00", "")
	var m ReplyMeta
	if len(meta) > 0 {
		m = meta[0]
	}

	var chunks []string
	if m.RawMarkdown {
		chunks = WeChatMarkdownChunks(text, weChatTextSafetyLimitBytes)
	} else {
		chunks = WeChatTextChunks(text, weChatTextSafetyLimitBytes)
	}
	for index, chunk := range chunks {
		chunkClientID := clientID
		if index > 0 {
			chunkClientID = NewClientID()
		}
		req := &ilink.SendMessageRequest{Msg: ilink.SendMsg{FromUserID: "", ToUserID: toUserID, ClientID: chunkClientID, MessageType: ilink.MessageTypeBot, MessageState: ilink.MessageStateFinish, ItemList: []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: chunk}}}, ContextToken: contextToken}, BaseInfo: ilink.BaseInfo{}}
		resp, err := client.SendMessage(ctx, req)
		if err != nil {
			return fmt.Errorf("send message: %w", err)
		}
		if resp.Ret != 0 {
			return fmt.Errorf("send message failed: ret=%d errmsg=%s", resp.Ret, resp.ErrMsg)
		}
		recordSentChunk(client.BotID(), toUserID, resp.MessageID, chunk)
	}

	log.Printf("[sender] bot=%s sent reply to %s: %q", client.BotID(), toUserID, truncate(text, 50))
	persistMessage(store.MessageRecord{
		Role:      "bot",
		Agent:     m.Agent,
		ElapsedMS: m.ElapsedMS,
		BotID:     client.BotID(),
		UserID:    toUserID,
		Text:      text,
	})
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
