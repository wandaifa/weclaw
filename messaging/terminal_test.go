package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/terminal"
)

type fakeTermBridge struct {
	sessions  []terminal.SessionInfo
	newSess   terminal.SessionInfo
	sentTexts []string
	sentKeys  []string
	snapText  string
	closedIDs []string
}

type imageTermBridge struct {
	fakeTermBridge
	paths    []string
	draft    string
	payloads []string
	onPaste  func()
	status   int
	timeout  string
}

func (b *imageTermBridge) SendText(_ context.Context, id, text string, submit bool) (terminal.SendResult, error) {
	switch text {
	case "/status":
		b.status = 1
		return terminal.SendResult{}, nil
	case "\x1b[C":
		b.status++
		return terminal.SendResult{}, nil
	}
	b.sentTexts = append(b.sentTexts, id)
	if submit {
		return terminal.SendResult{}, fmt.Errorf("unexpected submit with text")
	}
	text = strings.TrimSuffix(strings.TrimPrefix(text, "\x1b[200~"), "\x1b[201~")
	if filepath.IsAbs(text) {
		b.paths = append(b.paths, text)
		b.draft = strings.TrimSpace(fmt.Sprintf("%s [Image #%d]", b.draft, len(b.paths)))
	} else {
		prompt, _, marked := strings.Cut(text, "\n[weclaw:")
		if !marked {
			return terminal.SendResult{}, fmt.Errorf("missing WeChat turn marker")
		}
		b.payloads = append(b.payloads, prompt)
		b.draft += " " + text
	}
	if b.onPaste != nil {
		b.onPaste()
	}
	if b.timeout == "paste" {
		return terminal.SendResult{}, context.DeadlineExceeded
	}
	return terminal.SendResult{OK: true, SessionID: id, JobName: "codex"}, nil
}

func (b *imageTermBridge) SendKey(ctx context.Context, id, key string) error {
	if b.status != 0 {
		switch key {
		case "enter":
			b.status = 2
		case "esc":
			b.status = 0
		default:
			return fmt.Errorf("unexpected status key %q", key)
		}
		return nil
	}
	err := b.fakeTermBridge.SendKey(ctx, id, key)
	if b.timeout == "enter" && key == "enter" {
		return context.DeadlineExceeded
	}
	return err
}

func (b *imageTermBridge) Snap(context.Context, string) (string, error) {
	if b.status == 1 {
		return " /statusline  configure status line\n\n› /status\n\n  status", nil
	}
	if b.status >= 2 {
		rows := []string{"Server: local", "Directory: here", "Session: 00000000-0000-4000-8000-000000000123"}
		return ">_ Session status\nOverview   Configuration   Session\n" + rows[b.status-2] + "\n←/→ tabs · esc close", nil
	}
	if b.snapText != "" {
		return b.snapText, nil
	}
	draft := b.draft
	if draft == "" {
		draft = "Ask Codex to do anything"
	}
	return "› [Image #1] old question\n• old answer\n\n› " + draft + "\n\n  ? for shortcuts", nil
}

func TestWeChatCodexBusyFeedback(t *testing.T) {
	for _, mode := range []string{"WeChat", "pinned", "local", "marker in local text", "unconfirmed", "scrolled", "restarted"} {
		t.Run(mode, func(t *testing.T) {
			srv, replies := newFakeIlinkServer(t)
			defer srv.Close()
			client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "busy@im.bot", BotToken: "test", BaseURL: srv.URL})
			ctx, owner := context.Background(), config.OwnerUserIDs()[0]
			b := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{{Index: 6, SessionID: "pane", JobName: "codex"}}}}
			state := filepath.Join(t.TempDir(), "binding.json")
			m := terminal.NewManager(b, state)
			pane, err := m.UseSession(ctx, client.BotID(), owner, 6)
			if err != nil {
				t.Fatal(err)
			}
			h := newTestHandler()
			h.SetTerminalManager(m)
			h.mergeSettings = MergeSettings{IdleDelay: time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
			first := "代码逐项提交一下"
			h.HandleMessage(ctx, client, makeWeChatTextMsg(1, owner, first))
			h.waitForIdle()
			prompt := strings.TrimSpace(b.draft)
			if !strings.HasPrefix(prompt, first+"\n[weclaw:") {
				t.Fatal("initial prompt was not submitted")
			}
			if mode != "unconfirmed" {
				event, _ := json.Marshal(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": pane.CodexThread, "turn_id": "turn", "prompt": prompt})
				req, err := terminal.CodexHookNotification(state, strings.NewReader(string(event)))
				if err != nil || req == nil {
					t.Fatalf("submit hook: %v", err)
				}
				if _, _, _, err = m.HandleCodexHook(*req); err != nil {
					t.Fatal(err)
				}
			}
			b.snapText = "› " + strings.ReplaceAll(prompt, "\n", "\n  ") + "\n\n"
			if mode == "pinned" {
				b.snapText = "› " + strings.Join(strings.Fields(prompt), " ") + "\n    30 +example\n"
			}
			if mode == "marker in local text" {
				b.snapText = strings.Replace(b.snapText, first, "私人本机任务", 1)
			}
			if mode == "local" {
				b.snapText += "› 私人本机任务\n\n"
			}
			if mode == "scrolled" {
				b.snapText = "• Running a command\n\n"
			}
			if mode == "restarted" {
				h.SetTerminalManager(terminal.NewManager(b, state))
			}
			b.snapText += "• Working (esc to interrupt)\n\n› Ask Codex to do anything\n\n ? for shortcuts"
			h.HandleMessage(ctx, client, makeWeChatTextMsg(2, owner, "Hi"))
			h.waitForIdle()
			out := replies.snapshot()
			if len(out) != 1 {
				t.Fatalf("got %d replies: %v", len(out), out)
			}
			want := "6 号窗口正在处理其他任务。"
			if mode == "WeChat" || mode == "pinned" {
				want = "6 号窗口正在处理你之前发的「" + first + "」。"
			}
			if !strings.Contains(out[0], want) || !strings.Contains(out[0], "刚发的「Hi」未提交") || !strings.Contains(out[0], "/snap") || strings.Contains(out[0], "私人本机任务") || strings.Contains(out[0], "[weclaw:") || len(b.sentKeys) != 1 {
				t.Fatalf("unexpected busy feedback %q, keys %v", out[0], b.sentKeys)
			}
		})
	}
}

func TestCodexTerminalImageTurns(t *testing.T) {
	for _, order := range []string{"TAB", "ABT", "A", "T", "AF", "switch", "shell", "exit-codex", "unconfirmed", "paste", "enter"} {
		t.Run(order, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, sent := newFakeIlinkServer(t)
			defer srv.Close()
			imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/F" {
					http.Error(w, "failed", 500)
					return
				}
				_, _ = w.Write([]byte{0x89, 0x50, 0x4e, 0x47, r.URL.Path[1]})
			}))
			defer imgSrv.Close()
			ctx := context.Background()
			owner := config.OwnerUserIDs()[0]
			bot := "term@im.bot"
			client := ilink.NewClient(&ilink.Credentials{BotToken: "test", ILinkBotID: bot, BaseURL: srv.URL})
			b := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{
				{Index: 1, SessionID: "one", JobName: "codex"}, {Index: 2, SessionID: "two", JobName: "zsh"},
			}}}
			if order == "shell" {
				b.sessions[0].JobName = "zsh"
			}
			if order == "exit-codex" {
				b.onPaste = func() { b.sessions[0].JobName = "zsh" }
			}
			if order == "unconfirmed" {
				b.onPaste = func() { b.draft = "literal path" }
			}
			mgr := terminal.NewManager(b, "")
			if _, err := mgr.UseSession(ctx, bot, owner, 1); err != nil {
				t.Fatal(err)
			}
			h := newTestHandler()
			h.SetSaveDir(t.TempDir())
			backend := &multiImageRecordingAgent{}
			h.SetDefaultAgent("codex", backend)
			h.SetTerminalManager(mgr)
			h.mergeSettings = MergeSettings{IdleDelay: 100 * time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
			seq := order
			switch order {
			case "paste", "enter":
				b.timeout, seq = order, "T"
			case "switch":
				seq = "ATC"
			case "shell", "exit-codex", "unconfirmed":
				seq = "A"
			}
			for i, c := range seq {
				msg := makeWeChatTextMsg(int64(i+1), owner, "问题")
				switch c {
				case 'C':
					msg = makeWeChatTextMsg(int64(i+1), owner, "/use 2")
				case 'T':
				default:
					msg.ItemList = []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{URL: imgSrv.URL + "/" + string(c)}}}
				}
				h.HandleMessage(ctx, client, msg)
			}
			h.waitForIdle()
			if calls := backend.multiCallsSnapshot(); len(calls) != 0 {
				t.Fatalf("backend received %v", calls)
			}
			switch order {
			case "paste", "enter":
				wantKeys := 0
				if order == "enter" {
					wantKeys = 1
				}
				out := sent.snapshot()
				if len(b.sentKeys) != wantKeys || len(b.payloads) != 1 || len(out) != 1 ||
					!strings.Contains(out[0], "超时") || !strings.Contains(out[0], "草稿") || strings.Contains(out[0], "[weclaw:") {
					t.Fatalf("keys=%v prompts=%v replies=%v", b.sentKeys, b.payloads, out)
				}
			case "switch", "shell", "AF", "exit-codex", "unconfirmed":
				if len(b.sentKeys) != 0 || len(b.payloads) != 0 || len(sent.snapshot()) == 0 {
					t.Fatalf("keys=%v prompts=%v feedback=%v", b.sentKeys, b.payloads, sent.snapshot())
				}
				if order == "switch" {
					id, _ := mgr.CurrentSessionID(bot, owner)
					if id != "two" || len(b.sentTexts) != 0 {
						t.Fatalf("binding=%s sends=%v", id, b.sentTexts)
					}
				}
			default:
				if !slices.Equal(b.sentKeys, []string{"one:enter"}) || len(b.payloads) != 1 || len(sent.snapshot()) != 0 {
					t.Fatalf("keys=%v prompts=%v replies=%v", b.sentKeys, b.payloads, sent.snapshot())
				}
				if strings.Contains(seq, "T") && b.payloads[0] != "问题" {
					t.Fatalf("wrong prompt %q", b.payloads[0])
				}
				var contents string
				for _, p := range b.paths {
					data, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					contents += string(data[len(data)-1])
				}
				if want := strings.ReplaceAll(seq, "T", ""); contents != want {
					t.Fatalf("saved image order %q, want %q", contents, want)
				}
				files, err := os.ReadDir(h.saveDir)
				if err != nil || len(files) != 2*len(b.paths) {
					t.Fatalf("archive images and sidecars: count=%d err=%v", len(files), err)
				}
			}
		})
	}
}

func TestSwitchWhileTerminalImageDownloads(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	downloading := make(chan struct{})
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(downloading)
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			http.Error(w, "download should have been cancelled", 500)
		}
	}))
	defer images.Close()
	srv, replies := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "interrupt@im.bot", BotToken: "test", BaseURL: srv.URL})
	owner := config.OwnerUserIDs()[0]
	ctx := context.Background()
	bridge := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{
		{Index: 1, SessionID: "old", JobName: "codex"}, {Index: 2, SessionID: "new", JobName: "codex"},
	}}}
	mgr := terminal.NewManager(bridge, "")
	if _, err := mgr.UseSession(ctx, client.BotID(), owner, 1); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.mergeSettings = MergeSettings{IdleDelay: 10 * time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
	h.SetTerminalManager(mgr)
	img := makeWeChatTextMsg(1, owner, "")
	img.ItemList = []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{URL: images.URL}}}
	h.HandleMessage(ctx, client, img)
	select {
	case <-downloading:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}
	h.HandleMessage(ctx, client, makeWeChatTextMsg(2, owner, "/UsE 2"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(3, owner, "新会话问题"))
	h.waitForIdle()
	if !slices.Equal(bridge.sentKeys, []string{"new:enter"}) || !slices.Equal(bridge.payloads, []string{"新会话问题"}) || len(bridge.paths) != 0 {
		t.Fatalf("keys=%v prompts=%v paths=%v", bridge.sentKeys, bridge.payloads, bridge.paths)
	}
	if !strings.Contains(strings.Join(replies.snapshot(), "\n"), errTerminalInterrupt.Error()) {
		t.Fatal("missing interrupted-turn reply")
	}
}

func TestRepeatUseDuringCodexInput(t *testing.T) {
	for _, stage := range []string{"merge", "download", "pasted"} {
		t.Run(stage, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			entered, resume := make(chan struct{}), make(chan struct{})
			pause := func() { close(entered); <-resume }
			images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "download" {
					pause()
				}
				w.Write([]byte("fixture"))
			}))
			defer images.Close()
			srv, replies := newFakeIlinkServer(t)
			defer srv.Close()
			client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "test@im.bot", BotToken: "test", BaseURL: srv.URL})
			ctx, owner := context.Background(), config.OwnerUserIDs()[0]
			b := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{{Index: 3, SessionID: "pane", JobName: "codex"}}}}
			if stage == "pasted" {
				b.onPaste = func() {
					if len(b.payloads) == 1 {
						pause()
					}
				}
			}
			mgr := terminal.NewManager(b, "")
			if _, err := mgr.UseSession(ctx, client.BotID(), owner, 3); err != nil {
				t.Fatal(err)
			}
			h := newTestHandler()
			h.mergeSettings = MergeSettings{IdleDelay: 10 * time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
			h.SetTerminalManager(mgr)
			img := makeWeChatTextMsg(1, owner, "")
			img.ItemList = []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{URL: images.URL}}}
			h.HandleMessage(ctx, client, img)
			if stage == "merge" {
				for i := 0; i < 3; i++ {
					h.HandleMessage(ctx, client, makeWeChatTextMsg(int64(100+i), owner, "/use 3"))
				}
				close(entered)
			}
			h.HandleMessage(ctx, client, makeWeChatTextMsg(2, owner, "测试图文"))
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(resume)
				t.Fatal("did not reach " + stage)
			}
			for i, cmd := range []string{"/use 3", "/USE 3", "/Use 3", "/use", "/use 99", "/codex"} {
				h.HandleMessage(ctx, client, makeWeChatTextMsg(int64(i+3), owner, cmd))
			}
			close(resume)
			h.waitForIdle()
			if len(b.paths) != 1 || !slices.Equal(b.payloads, []string{"测试图文"}) || !slices.Equal(b.sentKeys, []string{"pane:enter"}) || len(b.sentTexts) != 2 {
				t.Fatalf("stage=%s paths=%d payloads=%v enter=%v text writes=%d", stage, len(b.paths), b.payloads, b.sentKeys, len(b.sentTexts))
			}
			if !strings.Contains(strings.Join(replies.snapshot(), "\n"), "已在运行") {
				t.Fatal("missing already-running reply")
			}
		})
	}
}

func (f *fakeTermBridge) ListSessions(context.Context) ([]terminal.SessionInfo, error) {
	return append([]terminal.SessionInfo(nil), f.sessions...), nil
}

func (f *fakeTermBridge) NewSession(_ context.Context, cwd string) (terminal.SessionInfo, error) {
	s := f.newSess
	if cwd != "" {
		s.Path = cwd
	}
	f.sessions = append(f.sessions, s)
	return s, nil
}

func (f *fakeTermBridge) SendText(_ context.Context, sessionID, text string, submit bool) (terminal.SendResult, error) {
	f.sentTexts = append(f.sentTexts, sessionID+":"+text)
	job := "zsh"
	for _, s := range f.sessions {
		if s.SessionID == sessionID && s.JobName != "" {
			job = s.JobName
		}
	}
	return terminal.SendResult{OK: true, SessionID: sessionID, JobName: job}, nil
}

func (f *fakeTermBridge) SendKey(_ context.Context, sessionID, key string) error {
	f.sentKeys = append(f.sentKeys, sessionID+":"+key)
	return nil
}

func (f *fakeTermBridge) Snap(context.Context, string) (string, error) {
	return f.snapText, nil
}

func (f *fakeTermBridge) CloseSession(_ context.Context, sessionID string) error {
	f.closedIDs = append(f.closedIDs, sessionID)
	return nil
}

func makeWeChatTextMsg(id int64, from, text string) ilink.WeixinMessage {
	return ilink.WeixinMessage{
		MessageID:    ilink.MessageID(id),
		FromUserID:   from,
		MessageType:  ilink.MessageTypeUser,
		MessageState: ilink.MessageStateFinish,
		ContextToken: "ctx-tok",
		ItemList: []ilink.MessageItem{{
			Type:     ilink.ItemTypeText,
			TextItem: &ilink.TextItem{Text: text},
		}},
	}
}

func TestMixedCaseTerminalCommands(t *testing.T) {
	srv, replies := newFakeIlinkServer(t)
	defer srv.Close()
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "case@im.bot", BaseURL: srv.URL})
	b := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{
		{Index: 6, SessionID: "pane", JobName: "codex"},
	}}}
	mgr := terminal.NewManager(b, "")
	if _, err := mgr.UseSession(ctx, client.BotID(), owner, 6); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	h.mergeSettings = MergeSettings{IdleDelay: time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
	var id int64
	send := func(text string) {
		id++
		h.HandleMessage(ctx, client, makeWeChatTextMsg(id, owner, text))
		h.waitForIdle()
	}
	b.draft = "本机未发的草稿"
	for _, text := range []string{" /Ls ", "/LS", "/lS", "6", "/UsE 6", "/SnAp"} {
		send(text)
	}
	out := strings.Join(replies.snapshot(), "\n")
	if strings.Count(out, "60 秒") != 3 || strings.Count(out, "当前已是会话 6") != 2 ||
		!strings.Contains(out, b.draft) || len(b.sentTexts)+len(b.sentKeys) != 0 || b.draft != "本机未发的草稿" {
		t.Fatalf("replies=%q, writes=%v keys=%v draft=%q", out, b.sentTexts, b.sentKeys, b.draft)
	}
	b.draft = ""
	send("/Ls")
	send("进度如何？Hello")
	if !slices.Equal(b.payloads, []string{"进度如何？Hello"}) || !slices.Equal(b.sentKeys, []string{"pane:enter"}) {
		t.Fatalf("unexpected prompt or duplicate submit: %q %q", b.payloads, b.sentKeys)
	}
}

func TestTerminalTimeoutAfterBridgeReceivedInput(t *testing.T) {
	var writes, snaps atomic.Int32
	pane := terminal.SessionInfo{Index: 6, SessionID: "original", JobName: "codex"}
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /sessions/new":
			json.NewEncoder(w).Encode(map[string]any{"session": pane})
		case "GET /sessions":
			json.NewEncoder(w).Encode(map[string]any{"sessions": []terminal.SessionInfo{pane}})
		case "POST /sessions/send":
			var payload struct {
				ID     string `json:"session_id"`
				Text   string
				Submit bool
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.ID != pane.SessionID || payload.Text != "/Native" || !payload.Submit {
				t.Errorf("unexpected payload: %+v, %v", payload, err)
			}
			writes.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
				t.Error("client did not time out")
			}
		case "GET /sessions/snap":
			snaps.Add(1)
			json.NewEncoder(w).Encode(map[string]string{"text": "› /Native\n\n ⚠ 1 warning · f2 to view"})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer bridge.Close()
	srv, replies := newFakeIlinkServer(t)
	defer srv.Close()
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "timeout@im.bot", BaseURL: srv.URL})
	mgr := terminal.NewManager(terminal.NewStaticBridgeClientWithHTTP(bridge.URL, "test", &http.Client{Timeout: 250 * time.Millisecond}), "")
	if _, err := mgr.NewWindow(ctx, client.BotID(), owner, ""); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	for i, text := range []string{"/Ls", "/Native", "/LS"} {
		h.HandleMessage(ctx, client, makeWeChatTextMsg(int64(i+1), owner, text))
		h.waitForIdle()
	}
	out := replies.snapshot()
	if writes.Load() != 1 || snaps.Load() != 1 || len(out) != 3 || !strings.Contains(out[0], "60 秒") || !strings.Contains(out[2], "60 秒") ||
		!strings.Contains(out[1], "超时") || !strings.Contains(out[1], "草稿") || strings.Contains(out[1], "/Native") || strings.Contains(out[1], "失败") {
		t.Fatalf("writes=%d snaps=%d replies=%q", writes.Load(), snaps.Load(), out)
	}
}

func TestTerminalIdleReplies(t *testing.T) {
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	for _, cmd := range []string{"/snap", "/key esc", "/exit", "普通消息", "图片", "/ls", "/use 6", "/new"} {
		t.Run(cmd, func(t *testing.T) {
			srv, sent := newFakeIlinkServer(t)
			defer srv.Close()
			client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "idle@im.bot", BaseURL: srv.URL})
			bridge := &fakeTermBridge{
				sessions: []terminal.SessionInfo{{Index: 6, SessionID: "pane", JobName: "zsh"}},
				newSess:  terminal.SessionInfo{Index: 7, SessionID: "new", JobName: "zsh"},
				snapText: "actual screen",
			}
			path := filepath.Join(t.TempDir(), "term.json")
			mgr := terminal.NewManager(bridge, path)
			if _, err := mgr.UseSession(ctx, client.BotID(), owner, 6); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var saved map[string]terminal.Binding
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			for key, binding := range saved {
				binding.LastActivity = time.Now().Add(-31 * time.Minute)
				saved[key] = binding
			}
			data, err = json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			mgr = terminal.NewManager(bridge, path)
			h := newTestHandler()
			h.SetTerminalManager(mgr)
			backend := &recordingAgent{}
			h.SetDefaultAgent("codex", backend)
			msg := makeWeChatTextMsg(1, owner, cmd)
			if cmd == "图片" {
				msg.ItemList = []ilink.MessageItem{{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{}}}
			}
			h.HandleMessage(ctx, client, msg)
			h.waitForIdle()
			out := sent.snapshot()
			if len(out) != 1 || len(backend.callsSnapshot()) != 0 || len(bridge.sentTexts)+len(bridge.sentKeys) != 0 {
				t.Fatalf("expected one local reply, got %q, model calls %q", out, backend.callsSnapshot())
			}
			send := func(id int64, text string) {
				h.HandleMessage(ctx, client, makeWeChatTextMsg(id, owner, text))
				h.waitForIdle()
			}
			switch cmd {
			case "/ls":
				if !strings.Contains(out[0], "60 秒") || !strings.Contains(out[0], "已因空闲") {
					t.Fatalf("expected list and notice together: %q", out)
				}
				send(2, "6")
			case "/use 6", "/new":
				if strings.Contains(out[0], "已因空闲") {
					t.Fatalf("obsolete notice after rebind: %q", out)
				}
			default:
				if !strings.Contains(out[0], "终端绑定已因空闲超过 30 分钟自动解除") || !strings.Contains(out[0], "/ls") || !strings.Contains(out[0], "/use 6") {
					t.Fatalf("missing idle or rebind instructions: %q", out)
				}
				send(2, "/snap")
				if more := sent.snapshot(); len(more) != 2 || !strings.Contains(more[1], "未绑定") || strings.Contains(more[1], "已因空闲") {
					t.Fatalf("expected local unbound reply on retry: %q", more)
				}
				send(3, "/use 6")
			}
			if !mgr.InTerminalMode(client.BotID(), owner) {
				t.Fatal("rebind was lost")
			}
			send(4, "/snap")
			out = sent.snapshot()
			if !strings.Contains(out[len(out)-2], "空闲超过 30 分钟自动解除绑定") ||
				!strings.Contains(out[len(out)-1], "actual screen") || strings.Contains(out[len(out)-1], "30 分钟") || len(backend.callsSnapshot()) != 0 {
				t.Fatalf("binding hint or snapshot incorrect: %q", out)
			}
		})
	}
}

func TestTerminalNumberChoice(t *testing.T) {
	srv, replies := newFakeIlinkServer(t)
	defer srv.Close()
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "menu@im.bot", BaseURL: srv.URL})
	bridge := &fakeTermBridge{sessions: []terminal.SessionInfo{
		{Index: 1, SessionID: "one", JobName: "zsh"},
		{Index: 2, SessionID: "two", JobName: "zsh"},
		{Index: 12, SessionID: "twelve", JobName: "zsh"},
	}}
	mgr := terminal.NewManager(bridge, "")
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	backend := &recordingAgent{}
	h.SetDefaultAgent("codex", backend)
	var id int64
	send := func(texts ...string) {
		for _, text := range texts {
			id++
			h.HandleMessage(ctx, client, makeWeChatTextMsg(id, owner, text))
		}
		h.waitForIdle()
	}
	check := func(want string, inputs ...string) {
		t.Helper()
		pane, _ := mgr.CurrentSessionID(client.BotID(), owner)
		if pane != want || !slices.Equal(bridge.sentTexts, inputs) || len(backend.callsSnapshot()) != 0 {
			t.Fatalf("pane=%q terminal=%v agent=%v", pane, bridge.sentTexts, backend.callsSnapshot())
		}
		bridge.sentTexts = nil
	}
	send("/ls")
	send(" 2 ", "下一条")
	check("two", "two:下一条")
	if out := replies.snapshot(); len(out) != 2 || !strings.Contains(out[0], "60 秒") || !strings.Contains(out[0], "/use") || !strings.Contains(out[1], "已切换到会话 2") {
		t.Fatalf("list and switch replies: %v", out)
	}
	send("1")
	check("two", "two:1")
	send("/ls")
	send("0", "99", strings.Repeat("9", 45), "12")
	check("twelve")
	if out := strings.Join(replies.snapshot(), "\n"); strings.Count(out, "编号无效") != 3 {
		t.Fatalf("invalid choices must allow retries: %s", out)
	}
	send("/ls")
	send("12", "2")
	check("twelve", "twelve:2")
	if !strings.Contains(strings.Join(replies.snapshot(), "\n"), "当前已是会话 12") {
		t.Fatal("same-pane selection must reuse /use")
	}
	send("/ls")
	send("/use 1", "2")
	check("one", "one:2")
	send("/ls")
	send("2 件", "2")
	check("one", "one:2 件", "one:2")
	send("/ls")
	bridge.sessions[1].SessionID = "other"
	send("2")
	check("one")
	if out := replies.snapshot(); !strings.Contains(out[len(out)-1], "/ls") {
		t.Fatal("missing refresh hint after renumbering")
	}
	send("/ls")
	send("2")
	check("other")
}

func TestTerminalNumberChoiceIsolation(t *testing.T) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	a := ilink.NewClient(&ilink.Credentials{ILinkBotID: "a@im.bot", BaseURL: srv.URL})
	b := ilink.NewClient(&ilink.Credentials{ILinkBotID: "b@im.bot", BaseURL: srv.URL})
	bridge := &fakeTermBridge{sessions: []terminal.SessionInfo{{Index: 2, SessionID: "two", JobName: "zsh"}}}
	mgr := terminal.NewManager(bridge, "")
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	ownerAgent, shared := &recordingAgent{}, newSharedTestAgent(t)
	h.SetDefaultAgent("codex", ownerAgent)
	h.agents["codex-shared"] = shared
	h.HandleMessage(ctx, a, makeWeChatTextMsg(1, owner, "/ls"))
	h.waitForIdle()
	h.HandleMessage(ctx, a, makeWeChatTextMsg(2, "other@im.wechat", "2"))
	h.HandleMessage(ctx, b, makeWeChatTextMsg(3, owner, "2"))
	h.waitForIdle()
	h.HandleMessage(ctx, a, makeWeChatTextMsg(4, owner, "2"))
	h.waitForIdle()
	if !mgr.InTerminalMode(a.BotID(), owner) || mgr.InTerminalMode(b.BotID(), owner) ||
		!slices.Equal(shared.callsSnapshot(), []string{"2"}) || !slices.Equal(ownerAgent.callsSnapshot(), []string{"2"}) {
		t.Fatalf("selection crossed chat boundary: owner=%v shared=%v", ownerAgent.callsSnapshot(), shared.callsSnapshot())
	}
}

func TestTerminalNumberChoiceBoundaries(t *testing.T) {
	owner := config.OwnerUserIDs()[0]
	at := time.Now()
	list := &terminalList{sentAt: at, panes: map[int]string{2: "two"}}
	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{
		{"before list", -time.Second, false},
		{"last instant", time.Minute - 1, true},
		{"expired", time.Minute, false},
		{"null reference", 0, true},
		{"quoted", 0, false},
		{"voice", 0, false},
		{"image", 0, false},
		{"signed", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := makeWeChatTextMsg(1, owner, "2")
			switch tc.name {
			case "null reference":
				msg.ItemList[0].RefMsg = json.RawMessage("null")
			case "quoted":
				msg.ItemList[0].RefMsg = json.RawMessage(`{"svr_id":"1"}`)
			case "voice":
				msg.ItemList[0] = ilink.MessageItem{Type: ilink.ItemTypeVoice, VoiceItem: &ilink.VoiceItem{Text: "2"}}
			case "image":
				msg.ItemList = append(msg.ItemList, ilink.MessageItem{Type: ilink.ItemTypeImage, ImageItem: &ilink.ImageItem{}})
			case "signed":
				msg.ItemList[0].TextItem.Text = "+2"
			}
			job := chatJob{ctx: withProcessingReceivedAt(context.Background(), at.Add(tc.age)), msg: msg}
			text := strings.TrimSpace(extractText(msg))
			if text == "" {
				text = extractVoiceText(msg)
			}
			if picked := list.accepts(&job, text); picked != tc.want {
				t.Fatalf("accepted=%v, want %v", picked, tc.want)
			}
		})
	}
}

func TestTerminalNumberChoiceRequiresDeliveredList(t *testing.T) {
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	for _, mode := range []string{"empty", "send failure"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "send failure" {
					fmt.Fprint(w, `{"ret":-1}`)
					return
				}
				fmt.Fprint(w, `{"ret":0}`)
			}))
			defer srv.Close()
			client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "delivery@im.bot", BaseURL: srv.URL})
			bridge := &fakeTermBridge{}
			if mode == "send failure" {
				bridge.sessions = []terminal.SessionInfo{{Index: 2, SessionID: "two", JobName: "zsh"}}
			}
			h := newTestHandler()
			h.SetTerminalManager(terminal.NewManager(bridge, ""))
			key := chatKey(client, owner)
			queue := &chatQueue{terminalList: &terminalList{sentAt: time.Now(), panes: map[int]string{2: "old"}}}
			h.chatQueues.Store(key, queue)
			h.HandleMessage(ctx, client, makeWeChatTextMsg(1, owner, "/ls"))
			h.waitForIdle()
			if queue.terminalList != nil {
				t.Fatal("empty or undelivered list still accepts numbers")
			}
		})
	}
}

func TestTerminalNumberChoiceBeforeCodexPrompt(t *testing.T) {
	t.Run("reselect", func(t *testing.T) { testQueuedNumberChoice(t, "/use 2", "new") })
	t.Run("switch back", func(t *testing.T) { testQueuedNumberChoice(t, "/use 1", "old") })
}

func testQueuedNumberChoice(t *testing.T, lastCommand, wantPane string) {
	srv, _ := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "codex@im.bot", BaseURL: srv.URL})
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	b := &imageTermBridge{fakeTermBridge: fakeTermBridge{sessions: []terminal.SessionInfo{
		{Index: 1, SessionID: "old", JobName: "codex"}, {Index: 2, SessionID: "new", JobName: "codex"},
	}}}
	mgr := terminal.NewManager(b, "")
	if _, err := mgr.UseSession(ctx, client.BotID(), owner, 1); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	h.mergeSettings = MergeSettings{IdleDelay: 10 * time.Millisecond, MaxWait: time.Second, MaxMessages: 10, MaxChars: 4000}
	h.HandleMessage(ctx, client, makeWeChatTextMsg(1, owner, "/ls"))
	h.waitForIdle()
	// Hold the worker so all three messages are admitted before binding changes.
	proceed := make(chan struct{})
	h.enqueueChat(chatKey(client, owner), chatJob{run: func() { <-proceed }})
	h.HandleMessage(ctx, client, makeWeChatTextMsg(2, owner, "2"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(3, owner, "新问题"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(4, owner, lastCommand))
	close(proceed)
	h.waitForIdle()
	if pane, _ := mgr.CurrentSessionID(client.BotID(), owner); pane != wantPane {
		t.Fatalf("pane=%q, want %q", pane, wantPane)
	}
	if wantPane == "old" {
		if len(b.sentTexts)+len(b.sentKeys) != 0 {
			t.Fatalf("prompt crossed switch: prompts=%v keys=%v", b.payloads, b.sentKeys)
		}
		return
	}
	if !slices.Equal(b.payloads, []string{"新问题"}) || !slices.Equal(b.sentKeys, []string{"new:enter"}) {
		t.Fatalf("prompts=%v keys=%v", b.payloads, b.sentKeys)
	}
}

func TestTerminalNumberChoicePrecedence(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	withTestStore(t)
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "priority@im.bot", BaseURL: srv.URL})
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	bridge := &fakeTermBridge{sessions: []terminal.SessionInfo{
		{Index: 1, SessionID: "one", JobName: "zsh"}, {Index: 2, SessionID: "two", JobName: "zsh"},
	}}
	mgr := terminal.NewManager(bridge, "")
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	var id int64
	send := func(text string) {
		id++
		h.HandleMessage(ctx, client, makeWeChatTextMsg(id, owner, text))
		h.waitForIdle()
	}
	send("/use 2")
	send("/ls")
	if err := SendTextReply(ctx, client, owner, continuationNoticePrefix+continuationNoticeInstruction, "ctx", "quota"); err != nil {
		t.Fatal(err)
	}
	send("1")
	if out := sent.snapshot(); out[len(out)-1] != continuationAcknowledgement {
		t.Fatal("quota prompt lost priority")
	}
	send("1")
	send("/ls")
	if res, err := mgr.SendInput(ctx, client.BotID(), owner, "rm -rf build", true); err != nil || res.PendingConfirm == nil {
		t.Fatal("expected suspended command", err)
	}
	send("1")
	send("1")
	if pane, _ := mgr.CurrentSessionID(client.BotID(), owner); pane != "two" || mgr.HasPendingConfirm(client.BotID(), owner) ||
		!slices.Equal(bridge.sentTexts, []string{"two:1", "two:1"}) {
		t.Fatalf("pending confirmation lost priority: pane=%s sends=%v", pane, bridge.sentTexts)
	}
	send("/ls")
	send("1")
	if pane, _ := mgr.CurrentSessionID(client.BotID(), owner); pane != "one" {
		t.Fatal("1 should select the first pane after a fresh list")
	}
}

func TestTerminalSnapAnswerHeadings(t *testing.T) {
	const screen = "› 解释 ### 标题\n\n  ### 用户输入\n\n• 梁师傅，取屏标题测试。\n\n  ### 功能改动\n\n  • 数字 6、C# 和 #123 保留\n\n  ### 测试结果\n\n   项目      结果\n   缩进      正常\n\n› Ask Codex to do anything"
	const want = "```\n› 解释 ### 标题\n\n  ### 用户输入\n\n• 梁师傅，取屏标题测试。\n```\n\n" +
		"**功能改动**\n\n```\n  • 数字 6、C# 和 #123 保留\n```\n\n" +
		"**测试结果**\n\n```\n   项目      结果\n   缩进      正常\n\n› Ask Codex to do anything\n```"
	for _, tc := range []struct{ name, input, expected string }{
		{"TUI answer", screen, want},
		{"first line", "• ### 测试结果\n\n  通过", "**测试结果**\n\n```\n  通过\n```"},
		{"other agent", "● 结果\n\n  ###\tTest C#\n\n  ok", "```\n● 结果\n```\n\n**Test C#**\n\n```\n  ok\n```"},
		{"empty sections", "• ### 一\n\n  ### 二\n\n  内容\n\n  ### 三", "**一**\n\n**二**\n\n```\n  内容\n```\n\n**三**"},
		{"spacing", "• ### 缩进  \r\n\r\n    a  \r\n\r\n\r\n\tb", "**缩进**\n\n```\n    a  \n\n\n\tb\n```"},
		{"already bold", "• ### **测试结果**\n\n  ok", "**测试结果**\n\n```\n  ok\n```"},
		{"literal title", "• ### A * B 和 [示例](url)\n\n  ok", "**A \\* B 和 \\[示例\\]\\(url)**\n\n```\n  ok\n```"},
		{"shell comments", "#!/bin/sh\n\n  ### 初始化\n\necho ok\n### 注释", ""},
		{"fenced code", "• 示例\n\n  ```sh\n\n  ### 初始化\n\n  echo ok\n  ```\n\n  ### 结果\n\n  通过", "````\n• 示例\n\n  ```sh\n\n  ### 初始化\n\n  echo ok\n  ```\n````\n\n**结果**\n\n```\n  通过\n```"},
		{"tilde fence", "• ~~~python\n\n  ### 注释\n\n  print(123)\n  ~~~", ""},
		{"literal hashes", "• 说明\n\n  # 注释\n\n  ## 保留\n\n  ###\n\n  ###123\n\n  #### 标题\n\n  文中 ### 标记\n\n      ### 缩进代码", ""},
		{"command output", "• Ran script\n  └ 输出\n  ### 注释\n  echo ok", ""},
		{"draft", "• 已回答\n\n› 草稿\n\n  ### 输入框内容\n\n  正文", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := tc.expected
			if expected == "" {
				expected = "```\n" + tc.input + "\n```"
			}
			expected += "\n\n/key esc 中断 · /exit 退出终端模式"
			parts := terminalSnapReplies(tc.input)
			if len(parts) != 1 || parts[0] != expected || FormatWeChatMarkdown(parts[0]) != expected {
				t.Fatalf("unexpected screen: %q", parts)
			}
		})
	}
}

func TestTerminalSnapPacksHeadingsWithBody(t *testing.T) {
	// The heading would fit at the end of the first message but the table would not.
	lead := "• " + strings.Repeat("a", terminalSnapLimit-40)
	const table = "  项目      结果\n  缩进      正常"
	screen := lead + "\n\n  ### 表格\n\n" + table + "\n\n  ### 备注\n\n  保留"
	want := []string{
		"〖1/2〗\n\n```\n" + lead + "\n```",
		"〖2/2〗\n\n**表格**\n\n```\n" + table + "\n```\n\n**备注**\n\n```\n  保留\n```\n\n/key esc 中断 · /exit 退出终端模式",
	}
	var sent []string
	for _, reply := range terminalSnapReplies(screen) {
		sent = append(sent, WeChatMarkdownChunks(reply, weChatTextSafetyLimitBytes)...)
	}
	if !slices.Equal(sent, want) {
		t.Fatalf("wanted intact sections in two messages, got %d messages", len(sent))
	}
}

func TestTerminalSnapPreservesScreen(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "snap@im.bot", BaseURL: srv.URL})
	ctx, owner := context.Background(), config.OwnerUserIDs()[0]
	bridge := &fakeTermBridge{sessions: []terminal.SessionInfo{{Index: 1, SessionID: "one", JobName: "zsh"}}}
	mgr := terminal.NewManager(bridge, "")
	if _, err := mgr.UseSession(ctx, client.BotID(), owner, 1); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.SetTerminalManager(mgr)
	const footer = "\n\n/key esc 中断 · /exit 退出终端模式"
	const screen = "   名称    数量\n   样品      12\n\n\n  # 标题\n  **原文**\n  | a | b |\n  |---|---|"
	const secret = "sk-1234567890abcdef123456"
	cases := []struct{ input, want string }{
		{screen + "\r\n" + secret, "```\n" + screen + "\nsk-1…3456\n```"},
		{"  ```go\n\tvalue\n```\n## 原样", "````\n  ```go\n\tvalue\n```\n## 原样\n````"},
		{"\x00 \n\t", "(当前屏幕为空)"},
		{"• ### 功能改动\n\n  /ls    选窗\n  /snap  取屏\n\n  ### 测试结果\n\n  项目    结果\n  取屏    通过",
			"**功能改动**\n\n```\n  /ls    选窗\n  /snap  取屏\n```\n\n**测试结果**\n\n```\n  项目    结果\n  取屏    通过\n```"},
		{"• ### " + secret + "\n\n  " + secret, "**sk-1…3456**\n\n```\n  sk-1…3456\n```"},
	}
	for i, test := range cases {
		bridge.snapText = test.input
		h.HandleMessage(ctx, client, makeWeChatTextMsg(int64(i+1), owner, "/snap"))
		h.waitForIdle()
		if out := sent.snapshot(); len(out) != i+1 || out[i] != test.want+footer {
			t.Fatalf("case %d: got %q, want %q", i, out[len(out)-1], test.want+footer)
		}
	}
	bridge.snapText = strings.Repeat("    终端原文     42\n", 1200) + strings.Repeat("字", 6000)
	h.HandleMessage(ctx, client, makeWeChatTextMsg(int64(len(cases)+1), owner, "/snap"))
	h.waitForIdle()
	parts := sent.snapshot()[len(cases):]
	if len(parts) < 3 {
		t.Fatalf("expected multiple messages, got %d", len(parts))
	}
	var restored strings.Builder
	for i, part := range parts {
		if !utf8.ValidString(part) || len(part) > weChatTextSafetyLimitBytes || strings.HasSuffix(part, footer) != (i == len(parts)-1) {
			t.Fatalf("invalid chunk %d (%d bytes)", i, len(part))
		}
		body, ok := strings.CutPrefix(part, fmt.Sprintf("〖%d/%d〗\n\n```\n", i+1, len(parts)))
		body, closed := strings.CutSuffix(strings.TrimSuffix(body, footer), "\n```")
		if !ok || !closed {
			t.Fatalf("unbalanced screen chunk %d", i)
		}
		restored.WriteString(body)
	}
	if restored.String() != bridge.snapText {
		t.Fatal("screen changed across message boundaries")
	}
}

func TestOwnerTerminalFlowAndNonOwnerIsolation(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()

	client := ilink.NewClient(&ilink.Credentials{
		ILinkBotID: "bot-1@im.bot",
		BotToken:   "tok",
		BaseURL:    srv.URL,
	})

	ownerID := config.OwnerUserIDs()[0]
	nonOwnerID := "stranger@im.wechat"

	codexAgent := &recordingAgent{}
	sharedAgent := newSharedTestAgent(t)
	h := newTestHandler()
	h.defaultName = "codex"
	h.agents["codex"] = codexAgent
	h.agents["codex-shared"] = sharedAgent

	bridge := &fakeTermBridge{
		sessions: []terminal.SessionInfo{
			{Index: 1, SessionID: "s1", Name: "zsh", Path: "/repo", JobName: "zsh"},
			{Index: 2, SessionID: "s2", Name: "work", Path: "/app", JobName: "codex"},
		},
		newSess:  terminal.SessionInfo{Index: 3, SessionID: "s3", Name: "zsh", Path: "/tmp", JobName: "zsh"},
		snapText: "screen snapshot line",
	}
	mgr := terminal.NewManager(bridge, filepath.Join(t.TempDir(), "term.json"))
	h.SetTerminalManager(mgr)

	ctx := context.Background()

	// 1. Non-owner /new still resets non-owner's chat session and never hits terminal.
	h.HandleMessage(ctx, client, makeWeChatTextMsg(1, nonOwnerID, "/new"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(2, nonOwnerID, "/Ls"))
	h.waitForIdle()
	if len(bridge.sentTexts) != 0 || mgr.InTerminalMode("bot-1@im.bot", nonOwnerID) {
		t.Fatalf("non-owner must never touch terminal bridge")
	}
	if calls := sharedAgent.callsSnapshot(); len(calls) != 1 || calls[0] != "/Ls" {
		t.Fatalf("expected non-owner /Ls to route to shared agent as chat text, got %v", calls)
	}

	// 2. Owner chat-mode /codex keeps existing chat switch behavior.
	h.HandleMessage(ctx, client, makeWeChatTextMsg(3, ownerID, "/codex"))
	h.waitForIdle()
	if len(bridge.sentTexts) != 0 {
		t.Fatalf("chat-mode /codex should not hit terminal")
	}

	// 3. Owner /new opens window & enters terminal mode.
	h.HandleMessage(ctx, client, makeWeChatTextMsg(4, ownerID, "/NeW /tmp/Mixed Case"))
	h.waitForIdle()
	if !mgr.InTerminalMode("bot-1@im.bot", ownerID) || bridge.sessions[2].Path != "/tmp/Mixed Case" {
		t.Fatal("/NeW must bind the new window and preserve the directory")
	}

	// 4. Case-insensitive exact /Codex and /Agy launch in bound session;
	// "/codex hello" passes through literally.
	h.HandleMessage(ctx, client, makeWeChatTextMsg(5, ownerID, "/Codex"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(6, ownerID, "/CoDex Hello"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(7, ownerID, "//Ls"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(15, ownerID, "/Agy"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(16, ownerID, "/Users/Dev/MyTool Run"))
	h.waitForIdle()
	if !slices.Equal(bridge.sentTexts, []string{"s3:codex", "s3:/CoDex Hello", "s3:/Ls", "s3:agy", "s3:/Users/Dev/MyTool Run"}) {
		t.Fatalf("unexpected sentTexts: %v", bridge.sentTexts)
	}
	bridge.sentTexts = nil

	// 5. High-risk command in shell session pauses and requires literal "确认".
	h.HandleMessage(ctx, client, makeWeChatTextMsg(8, ownerID, "/use 1"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(9, ownerID, "rm -rf build"))
	h.waitForIdle()
	if len(bridge.sentTexts) != 0 {
		t.Fatalf("dangerous command should pause before SendText, got %v", bridge.sentTexts)
	}
	h.HandleMessage(ctx, client, makeWeChatTextMsg(10, ownerID, "确认"))
	h.waitForIdle()
	if !slices.Equal(bridge.sentTexts, []string{"s1:rm -rf build"}) {
		t.Fatalf("expected confirmed execution, got %v", bridge.sentTexts)
	}

	// 6. /snap, /key esc, /exit, and /clear in chat mode.
	h.HandleMessage(ctx, client, makeWeChatTextMsg(11, ownerID, "/snap"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(12, ownerID, "/KEY Esc"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(13, ownerID, "/ExIt"))
	h.HandleMessage(ctx, client, makeWeChatTextMsg(14, ownerID, "/CLEAR"))
	h.waitForIdle()

	if mgr.InTerminalMode("bot-1@im.bot", ownerID) {
		t.Fatal("owner should have exited terminal mode")
	}
	if len(bridge.sentKeys) != 1 || bridge.sentKeys[0] != "s1:esc" {
		t.Fatalf("sentKeys = %v", bridge.sentKeys)
	}
	allReplies := strings.Join(sent.snapshot(), "\n---\n")
	for _, want := range []string{"已新建终端窗口", "screen snapshot line", "已发送按键：esc", "已退出终端模式", "已创建新的"} {
		if !strings.Contains(allReplies, want) {
			t.Errorf("missing %q in replies:\n%s", want, allReplies)
		}
	}
	if calls := codexAgent.callsSnapshot(); len(calls) != 0 {
		t.Fatalf("terminal commands should not leak to chat agent, got %v", calls)
	}
}

func TestBuildHelpTextNonOwnerStillHidesTerminal(t *testing.T) {
	if got := buildHelpText(false); strings.Contains(got, "/ls") || strings.Contains(got, "/snap") {
		t.Fatalf("non-owner help leaked terminal commands: %s", got)
	}
	if got := buildHelpText(true); !strings.Contains(got, "/ls") || !strings.Contains(got, "/clear") {
		t.Fatalf("owner help should list terminal and /clear commands: %s", got)
	}
}

func TestFormatTerminalResultRedactsAndFormats(t *testing.T) {
	code := 2
	out := FormatTerminalResult(terminal.ResultNotification{
		SessionID: "s1",
		Source:    "shell",
		ExitCode:  &code,
		Output:    "TOKEN=sk-1234567890abcdef123456",
	})
	if strings.Contains(out, "sk-1234567890abcdef123456") {
		t.Fatalf("secret leaked: %s", out)
	}
	if !strings.Contains(out, "[退出码 2]") || !strings.Contains(out, "/snap 看屏幕") {
		t.Fatalf("unexpected formatted output: %s", out)
	}

	codexOut := FormatTerminalResult(terminal.ResultNotification{
		SessionID: "s1",
		Source:    "codex",
		Text:      "### 1. 标题\n- **技术栈**：[package.json](file:///Users/a/package.json)",
	})
	chunks := WeChatMarkdownChunks(codexOut, 16000)
	if len(chunks) != 1 || !strings.Contains(chunks[0], "### 1. 标题") || !strings.Contains(chunks[0], "**技术栈**") || !strings.Contains(chunks[0], "`package.json`") {
		t.Fatalf("expected Markdown preserved in WeChatMarkdownChunks: %v", chunks)
	}
}

func TestTerminalReplySendsContiguousMarkdownTable(t *testing.T) {
	srv, sent := newFakeIlinkServer(t)
	defer srv.Close()
	client := ilink.NewClient(&ilink.Credentials{ILinkBotID: "bot-1@im.bot", BotToken: "tok", BaseURL: srv.URL})
	reply := FormatTerminalResult(terminal.ResultNotification{
		Source: "codex",
		Text:   "| 维度 | 内容 |\n| --- | --- |\n| **项目名称** | `ai-video-studio` |\n| 命令 | `npm test` |",
	})
	h := newTestHandler()
	h.sendTerminalReply(context.Background(), client, config.OwnerUserIDs()[0], reply, "ctx", "test-table")
	want := "| 维度 | 内容 |\n| --- | --- |\n| **项目名称** | `ai-video-studio` |\n| 命令 | `npm test` |\n\n---\n\n/snap 看屏幕 · /key esc 中断 · /exit 退出终端模式"
	if got := sent.snapshot(); len(got) != 1 || got[0] != want {
		t.Fatalf("sent table = %q\nwant one message with %q", got, want)
	}
}

// Keep unused agent import check clean if refactoring later.
var _ agent.Agent = (*recordingAgent)(nil)
