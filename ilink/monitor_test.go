package ilink

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionExpiredErrorIsDistinct(t *testing.T) {
	if ErrSessionExpired == nil {
		t.Fatal("ErrSessionExpired must identify an unrecoverable session")
	}
}

func TestMonitorNotifyLifecycleReplaysPendingAndHandlesStaleRet(t *testing.T) {
	dir := t.TempDir()
	syncPath := filepath.Join(dir, "bot.sync.json")
	j, err := NewInboundJournal(syncPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.RecordBatch("stale-cursor", []WeixinMessage{{
		MessageID:    9001,
		FromUserID:   "u1",
		MessageType:  MessageTypeUser,
		MessageState: MessageStateFinish,
	}}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []string
	var getUpdatesCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		events = append(events, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop":
			w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getupdates":
			var req GetUpdatesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := getUpdatesCalls.Add(1)
			if n == 1 {
				if req.GetUpdatesBuf != "stale-cursor" {
					t.Errorf("first poll cursor = %q, want stale-cursor", req.GetUpdatesBuf)
				}
				// Server returns ret=-14 (not just errcode=-14) to verify both are checked.
				w.Write([]byte(`{"ret":-14,"errmsg":"stale token"}`))
				return
			}
			if req.GetUpdatesBuf != "" {
				t.Errorf("second poll cursor = %q, want empty after reset", req.GetUpdatesBuf)
			}
			w.Write([]byte(`{"ret":-14,"errmsg":"still invalid"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var handled []MessageID
	client := NewClient(&Credentials{BotToken: "tok", ILinkBotID: "bot@im.bot", BaseURL: srv.URL})
	m, err := newMonitorAt(client, func(ctx context.Context, _ *Client, msg WeixinMessage) {
		handled = append(handled, msg.MessageID)
		LeaseFromContext(ctx).MarkStarted()
		LeaseFromContext(ctx).MarkFinished()
	}, syncPath)
	if err != nil {
		t.Fatal(err)
	}

	err = m.Run(context.Background())
	if !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("Run err = %v, want ErrSessionExpired", err)
	}
	if len(handled) != 1 || handled[0] != 9001 {
		t.Fatalf("handled = %v, want [9001]", handled)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) < 3 || events[0] != "/ilink/bot/msg/notifystart" || events[len(events)-1] != "/ilink/bot/msg/notifystop" {
		t.Fatalf("events = %v, want notifystart first and notifystop last", events)
	}
}

func TestMonitorServerErrorWithZeroErrcodeDoesNotAdvanceCursor(t *testing.T) {
	syncPath := filepath.Join(t.TempDir(), "bot.sync.json")
	j, err := NewInboundJournal(syncPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.RecordBatch("good-cursor", nil); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop":
			w.Write([]byte(`{"ret":0}`))
		case "/ilink/bot/getupdates":
			if polls.Add(1) == 1 {
				// Non-zero ret with zero errcode must still be treated as an error
				// and must NOT overwrite good-cursor with bad-cursor.
				w.Write([]byte(`{"ret":-500,"errcode":0,"get_updates_buf":"bad-cursor"}`))
				go func() {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
				return
			}
			w.Write([]byte(`{"ret":0}`))
		}
	}))
	defer srv.Close()

	client := NewClient(&Credentials{BotToken: "tok", ILinkBotID: "bot@im.bot", BaseURL: srv.URL})
	m, err := newMonitorAt(client, func(context.Context, *Client, WeixinMessage) {}, syncPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Run(ctx)

	if got := m.journal.Cursor(); got != "good-cursor" {
		t.Fatalf("cursor = %q, want good-cursor", got)
	}
}

func TestMonitorSkipsDuplicatePendingAndInterruptedMessages(t *testing.T) {
	t.Run("duplicate delivery while pending preserves entry across restart", func(t *testing.T) {
		syncPath := filepath.Join(t.TempDir(), "bot.sync.json")
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()

		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop":
				w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getupdates":
				n := polls.Add(1)
				switch n {
				case 1:
					_ = json.NewEncoder(w).Encode(GetUpdatesResponse{
						Ret:           0,
						GetUpdatesBuf: "c1",
						Msgs: []WeixinMessage{{
							MessageID:    5001,
							FromUserID:   "u1",
							MessageType:  MessageTypeUser,
							MessageState: MessageStateFinish,
						}},
					})
				case 2:
					_ = json.NewEncoder(w).Encode(GetUpdatesResponse{
						Ret:           0,
						GetUpdatesBuf: "c2",
						Msgs: []WeixinMessage{{
							MessageID:    5001,
							FromUserID:   "u1",
							MessageType:  MessageTypeUser,
							MessageState: MessageStateFinish,
						}},
					})
					go func() {
						time.Sleep(20 * time.Millisecond)
						cancel1()
					}()
				default:
					w.Write([]byte(`{"ret":0}`))
				}
			}
		}))
		defer srv.Close()

		client := NewClient(&Credentials{BotToken: "tok", ILinkBotID: "bot@im.bot", BaseURL: srv.URL})
		var handled1 []MessageID
		m1, err := newMonitorAt(client, func(_ context.Context, _ *Client, msg WeixinMessage) {
			// Leave lease pending (neither started nor finished) to simulate queued work before restart.
			handled1 = append(handled1, msg.MessageID)
		}, syncPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = m1.Run(ctx1)
		if len(handled1) != 1 || handled1[0] != 5001 {
			t.Fatalf("handled1 = %v, want [5001]", handled1)
		}

		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		var handled2 []MessageID
		m2, err := newMonitorAt(client, func(ctx context.Context, _ *Client, msg WeixinMessage) {
			handled2 = append(handled2, msg.MessageID)
			LeaseFromContext(ctx).MarkStarted()
			LeaseFromContext(ctx).MarkFinished()
			cancel2()
		}, syncPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = m2.Run(ctx2)
		if len(handled2) != 1 || handled2[0] != 5001 {
			t.Fatalf("handled2 = %v, want [5001]", handled2)
		}
	})

	t.Run("duplicate delivery after restart skips interrupted message and advances cursor", func(t *testing.T) {
		syncPath := filepath.Join(t.TempDir(), "bot.sync.json")
		j, err := NewInboundJournal(syncPath)
		if err != nil {
			t.Fatal(err)
		}
		leases, err := j.RecordBatch("c1", []WeixinMessage{{
			MessageID:    5002,
			FromUserID:   "u1",
			MessageType:  MessageTypeUser,
			MessageState: MessageStateFinish,
		}})
		if err != nil {
			t.Fatal(err)
		}
		leases[0].MarkStarted()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ilink/bot/msg/notifystart", "/ilink/bot/msg/notifystop":
				w.Write([]byte(`{"ret":0}`))
			case "/ilink/bot/getupdates":
				if polls.Add(1) == 1 {
					_ = json.NewEncoder(w).Encode(GetUpdatesResponse{
						Ret:           0,
						GetUpdatesBuf: "c2",
						Msgs: []WeixinMessage{{
							MessageID:    5002,
							FromUserID:   "u1",
							MessageType:  MessageTypeUser,
							MessageState: MessageStateFinish,
						}},
					})
					go func() {
						time.Sleep(20 * time.Millisecond)
						cancel()
					}()
					return
				}
				w.Write([]byte(`{"ret":0}`))
			}
		}))
		defer srv.Close()

		client := NewClient(&Credentials{BotToken: "tok", ILinkBotID: "bot@im.bot", BaseURL: srv.URL})
		var handled []MessageID
		m, err := newMonitorAt(client, func(_ context.Context, _ *Client, msg WeixinMessage) {
			handled = append(handled, msg.MessageID)
		}, syncPath)
		if err != nil {
			t.Fatal(err)
		}
		_ = m.Run(ctx)

		if len(handled) != 0 {
			t.Fatalf("handled = %v, want empty (interrupted duplicate must be skipped)", handled)
		}
		if got := m.journal.Cursor(); got != "c2" {
			t.Fatalf("cursor = %q, want c2", got)
		}
	})
}
