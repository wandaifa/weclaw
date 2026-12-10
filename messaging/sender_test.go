package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

type feedbackText struct {
	text string
	at   time.Time
}

type feedbackServer struct {
	client      *ilink.Client
	ticketCalls atomic.Int32
	typing      chan ilink.SendTypingRequest
	texts       chan feedbackText
}

func newFeedbackServer(t *testing.T, rejectFirstTicket bool) *feedbackServer {
	t.Helper()
	f := &feedbackServer{typing: make(chan ilink.SendTypingRequest, 32), texts: make(chan feedbackText, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/getconfig", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ilink.GetConfigResponse{TypingTicket: fmt.Sprintf("tk-%d", f.ticketCalls.Add(1))})
	})
	mux.HandleFunc("/ilink/bot/sendtyping", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendTypingRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.typing <- req
		if rejectFirstTicket && req.TypingTicket == "tk-1" {
			json.NewEncoder(w).Encode(ilink.SendTypingResponse{Ret: -1})
			return
		}
		json.NewEncoder(w).Encode(ilink.SendTypingResponse{})
	})
	mux.HandleFunc("/ilink/bot/sendmessage", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendMessageRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.texts <- feedbackText{text: req.Msg.ItemList[0].TextItem.Text, at: time.Now()}
		json.NewEncoder(w).Encode(ilink.SendMessageResponse{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.client = ilink.NewClient(&ilink.Credentials{ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	return f
}

func feedbackEvent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for feedback")
		var zero T
		return zero
	}
}

func TestReplyFeedbackContinuesTypingThroughDeliveryAndCancelsWithSameTicket(t *testing.T) {
	f := newFeedbackServer(t, false)
	ctx, stop := startReplyFeedbackEvery(context.Background(), f.client, "user", "ctx", "", 30*time.Millisecond)
	defer stop()
	first := feedbackEvent(t, f.typing)
	finishProcessingNotice(ctx) // final media or text is about to be sent
	next := feedbackEvent(t, f.typing)
	stop() // final delivery finished
	last := feedbackEvent(t, f.typing)
	for last.Status == ilink.TypingStatusTyping {
		last = feedbackEvent(t, f.typing)
	}
	if first.Status != ilink.TypingStatusTyping || next.Status != ilink.TypingStatusTyping || last.Status != ilink.TypingStatusCancel {
		t.Fatalf("typing flow = %d, %d, %d", first.Status, next.Status, last.Status)
	}
	if first.TypingTicket != last.TypingTicket || f.ticketCalls.Load() != 1 {
		t.Fatal("the turn failed to reuse its ticket")
	}
	if len(f.texts) != 0 {
		t.Fatal("quick turn sent a text notice")
	}
}

func TestReplyFeedbackDelaysOneNoticeFromFirstReceiptAndResumesTyping(t *testing.T) {
	f := newFeedbackServer(t, false)
	due := time.Now().Add(100 * time.Millisecond)
	ctx := withProcessingReceivedAt(context.Background(), due.Add(-20*time.Second))
	ctx = withProcessingReceivedAt(ctx, time.Now())
	ctx, stop := startReplyFeedbackEvery(ctx, f.client, "user", "ctx", imageGenerationNotice, time.Hour)
	defer stop()
	_, duplicateStop := startReplyFeedback(ctx, f.client, "user", "ctx", imageGenerationNotice)
	defer duplicateStop()
	feedbackEvent(t, f.typing)
	notice := feedbackEvent(t, f.texts)
	if notice.at.Before(due) || notice.text != imageGenerationNotice {
		t.Fatalf("notice %q arrived %v after deadline", notice.text, notice.at.Sub(due))
	}
	if got := feedbackEvent(t, f.typing); got.Status != ilink.TypingStatusTyping {
		t.Fatalf("status after notice = %d", got.Status)
	}
	stop()
	if len(f.texts) != 0 || f.ticketCalls.Load() != 1 {
		t.Fatal("starting two agents for one batch duplicated feedback")
	}
}

func TestReplyFeedbackReusesMergeTypingUntilQueueFinishes(t *testing.T) {
	f := newFeedbackServer(t, false)
	ctx := withProcessingReceivedAt(context.Background(), time.Now().Add(-time.Minute))
	ctx, stopQueue := startTyping(ctx, f.client, "user", "first", time.Hour)
	defer stopQueue()
	first := feedbackEvent(t, f.typing)
	if first.Status != ilink.TypingStatusTyping || len(f.texts) != 0 {
		t.Fatalf("merge window started with status %d, notices %d", first.Status, len(f.texts))
	}
	ctx, stopHandler := startReplyFeedback(ctx, f.client, "user", "latest", imageGenerationNotice)
	defer stopHandler()
	feedbackEvent(t, f.texts)
	feedbackEvent(t, f.typing) // the notice reasserts the original worker's status
	stopHandler()
	refreshReplyTyping(ctx) // ordinary queue receipts and intermediate broadcast replies
	next := feedbackEvent(t, f.typing)
	if next.Status != ilink.TypingStatusTyping || next.TypingTicket != first.TypingTicket {
		t.Fatalf("handler cleared or replaced the queue's typing worker: %+v", next)
	}
	stopQueue()
	last := feedbackEvent(t, f.typing)
	if last.Status != ilink.TypingStatusCancel || last.TypingTicket != first.TypingTicket || f.ticketCalls.Load() != 1 {
		t.Fatalf("final typing status = %+v, tickets = %d", last, f.ticketCalls.Load())
	}
}

func TestOrdinaryReplyPausesAndNeverResumesAfterDelivery(t *testing.T) {
	t.Parallel()
	f := newFeedbackServer(t, false)
	// A long heartbeat interval isolates the transitions from periodic renewals.
	ctx, stop := startReplyFeedbackEvery(context.Background(), f.client, "user", "ctx", "", time.Hour)
	defer stop()
	expect := func(status int, earliest, latest time.Duration) {
		t.Helper()
		started := time.Now()
		select {
		case req := <-f.typing:
			elapsed := time.Since(started)
			if req.Status != status || elapsed+200*time.Millisecond < earliest {
				t.Fatalf("status %d after %s, want %d after at least %s", req.Status, elapsed, status, earliest)
			}
		case <-time.After(latest + 2*time.Second):
			t.Fatalf("timed out waiting for status %d", status)
		}
	}
	expect(ilink.TypingStatusTyping, 0, time.Second)
	started := time.Now()
	expect(ilink.TypingStatusCancel, 5*time.Second, 5*time.Second)
	t.Logf("first typing pause at %.2fs", time.Since(started).Seconds())
	for pause := 2; pause <= 3; pause++ {
		refreshReplyTyping(ctx)
		expect(ilink.TypingStatusTyping, 2*time.Second, 2*time.Second)
		expect(ilink.TypingStatusCancel, 4*time.Second, 5*time.Second)
		t.Logf("typing pause %d at %.2fs", pause, time.Since(started).Seconds())
	}
	if elapsed := time.Since(started); elapsed >= 20*time.Second {
		t.Fatalf("third pause at %s, want within the first 20 seconds", elapsed)
	}

	finishProcessingNotice(ctx)
	if err := SendTextReply(ctx, f.client, "user", "正式回复", "ctx", "test-reply"); err != nil {
		t.Fatal(err)
	}
	stop() // The final reply was accepted during the third pause.
	refreshReplyTyping(ctx)
	if got := feedbackEvent(t, f.texts); got.text != "正式回复" || len(f.texts) != 0 {
		t.Fatalf("unexpected text during ordinary turn: %q", got.text)
	}
	for len(f.typing) > 0 {
		if req := <-f.typing; req.Status == ilink.TypingStatusTyping {
			t.Fatal("typing resumed after delivery")
		}
	}
}

func TestSendTextReplyStripsNULBytes(t *testing.T) {
	f := newFeedbackServer(t, false)
	raw := "\x00\x00• 边界说明\n\x00第二行"
	for _, meta := range []ReplyMeta{{}, {Agent: "terminal", RawMarkdown: true}} {
		if err := SendTextReply(context.Background(), f.client, "user", raw, "ctx", "", meta); err != nil {
			t.Fatal(err)
		}
		got := feedbackEvent(t, f.texts).text
		if strings.Contains(got, "\x00") || !strings.Contains(got, "边界说明") || !strings.Contains(got, "第二行") {
			t.Fatalf("meta %+v sent %q", meta, got)
		}
	}
}

func TestTypingPauseIntervalSlowsAfterThreePauses(t *testing.T) {
	for _, count := range []int{3, 4, 100} {
		if interval := nextTypingPauseInterval(count); interval < 15*time.Second || interval > 20*time.Second {
			t.Fatalf("pause interval after %d pauses = %s, want 15–20 seconds", count, interval)
		}
	}
}

func TestImageGenerationKeepsTypingAcrossOrdinaryPauseDeadline(t *testing.T) {
	t.Parallel()
	f := newFeedbackServer(t, false)
	ctx, stopQueue := startTyping(context.Background(), f.client, "user", "first", typingRefreshInterval)
	defer stopQueue()
	ctx, stop := startReplyFeedback(ctx, f.client, "user", "merged", imageGenerationNotice)
	defer stop()
	select {
	case notice := <-f.texts:
		if notice.text != imageGenerationNotice {
			t.Fatalf("unexpected image notice: %q", notice.text)
		}
	case <-time.After(23 * time.Second):
		t.Fatal("missing 20-second image notice")
	}
	finishProcessingNotice(ctx)
	if len(f.typing) < 3 {
		t.Fatal("missing periodic typing renewals for image generation")
	}
	for len(f.typing) > 0 {
		if req := <-f.typing; req.Status != ilink.TypingStatusTyping {
			t.Fatal("image generation paused the indicator")
		}
	}
}

func TestReplyFeedbackRefetchesRejectedTypingTicket(t *testing.T) {
	f := newFeedbackServer(t, true)
	_, stop := startReplyFeedbackEvery(context.Background(), f.client, "user", "ctx", "", 15*time.Millisecond)
	defer stop()
	first, next := feedbackEvent(t, f.typing), feedbackEvent(t, f.typing)
	if first.TypingTicket != "tk-1" || next.TypingTicket != "tk-2" || next.Status != ilink.TypingStatusTyping {
		t.Fatalf("ticket refresh = %+v then %+v", first, next)
	}
}

func TestReplyFeedbackSkipsNoticeIfFinishedOrCanceled(t *testing.T) {
	f := newFeedbackServer(t, false)
	ctx := withProcessingReceivedAt(context.Background(), time.Now().Add(-20*time.Second+50*time.Millisecond))
	ctx, stop := startReplyFeedback(ctx, f.client, "user", "ctx", imageGenerationNotice)
	defer stop()
	finishProcessingNotice(ctx)
	canceled, cancel := context.WithCancel(withProcessingReceivedAt(context.Background(), time.Now().Add(-time.Minute)))
	cancel()
	_, stopCanceled := startReplyFeedback(canceled, f.client, "user", "ctx", imageGenerationNotice)
	defer stopCanceled()
	select {
	case notice := <-f.texts:
		t.Fatalf("received a stale notice: %+v", notice)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestReplyFeedbackCanceledParentClearsTypingBeforeNextTurn(t *testing.T) {
	f := newFeedbackServer(t, false)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, stop := startReplyFeedback(parent, f.client, "user", "ctx", "")
	defer stop()
	first := feedbackEvent(t, f.typing)
	cancel()
	// An interrupted agent can take time to return. Parent cancellation still clears typing.
	cleared := feedbackEvent(t, f.typing)
	if cleared.Status != ilink.TypingStatusCancel || cleared.TypingTicket != first.TypingTicket {
		t.Fatalf("canceled turn = %+v then %+v", first, cleared)
	}
	stop()
	_, nextStop := startReplyFeedback(context.Background(), f.client, "user", "next", "")
	defer nextStop()
	next := feedbackEvent(t, f.typing)
	if next.Status != ilink.TypingStatusTyping || next.TypingTicket == first.TypingTicket {
		t.Fatalf("next turn inherited the canceled turn: %+v", next)
	}
}

func TestReplyFeedbackFreezesInFlightNoticeBeforeFinalReply(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/ilink/bot/sendmessage", func(w http.ResponseWriter, r *http.Request) {
		var req ilink.SendMessageRequest
		json.NewDecoder(r.Body).Decode(&req)
		close(started)
		<-r.Context().Done()
		close(canceled)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "bot1@im.bot", BaseURL: srv.URL})
	ctx := withProcessingReceivedAt(context.Background(), time.Now().Add(-time.Minute))
	ctx, stop := startReplyFeedback(ctx, client, "user", "ctx", imageGenerationNotice)
	defer stop()
	feedbackEvent(t, started)
	finishProcessingNotice(ctx)
	feedbackEvent(t, canceled)
}
