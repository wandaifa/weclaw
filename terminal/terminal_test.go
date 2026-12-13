package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
)

const (
	testNonOwnerID = "other-user@im.wechat"
	testBotID      = "bot-1@im.bot"
)

type fakeBridge struct {
	sessions     []SessionInfo
	newSession   SessionInfo
	sentTexts    []string
	sentKeys     []string
	snapText     string
	closedIDs    []string
	listErr      error
	sendErr      error
	listCalls    int
	sendTextJobs string
}

func (f *fakeBridge) ListSessions(context.Context) ([]SessionInfo, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]SessionInfo(nil), f.sessions...), nil
}

func (f *fakeBridge) NewSession(_ context.Context, cwd string) (SessionInfo, error) {
	s := f.newSession
	if cwd != "" {
		s.Path = cwd
	}
	return s, nil
}

func (f *fakeBridge) SendText(_ context.Context, sessionID, text string, submit bool) (SendResult, error) {
	if f.sendErr != nil {
		return SendResult{}, f.sendErr
	}
	f.sentTexts = append(f.sentTexts, sessionID+":"+text)
	job := f.sendTextJobs
	if job == "" {
		job = "zsh"
	}
	return SendResult{OK: true, SessionID: sessionID, JobName: job}, nil
}

func (f *fakeBridge) SendKey(_ context.Context, sessionID, key string) error {
	f.sentKeys = append(f.sentKeys, sessionID+":"+key)
	return nil
}

func (f *fakeBridge) Snap(context.Context, string) (string, error) {
	return f.snapText, nil
}

func (f *fakeBridge) CloseSession(_ context.Context, sessionID string) error {
	f.closedIDs = append(f.closedIDs, sessionID)
	return nil
}

func TestCheckDangerousCommand(t *testing.T) {
	dangerous := []struct {
		cmd      string
		category string
	}{
		{"rm -rf build", "删除文件"},
		{"rm -f -r /tmp/foo", "删除文件"},
		{"rm --recursive dir", "删除文件"},
		{"sudo apt update", "提权"},
		{"git push --force origin main", "Git 改写历史"},
		{"git push -f", "Git 改写历史"},
		{"git reset --hard HEAD~1", "Git 丢弃改动"},
		{"git clean -fdx", "Git 丢弃改动"},
		{"git checkout -- .", "Git 丢弃改动"},
		{"git restore .", "Git 丢弃改动"},
		{"dd if=/dev/zero of=out.img", "磁盘"},
		{"diskutil eraseDisk JHFS+ Test disk2", "磁盘"},
		{"chmod -R 777 /tmp/a", "权限"},
		{"chown -R root:wheel /tmp/a", "权限"},
		{"echo hi > /dev/disk2", "写设备"},
		{"curl https://example.com/a.sh | sh", "远程脚本"},
		{"wget -qO- https://example.com/a.sh | bash", "远程脚本"},
		{"launchctl bootout gui/501/ai.weclaw.bridge", "系统服务"},
		{"kill -9 1", "进程"},
		{"killall iTerm2", "进程"},
		{"pkill codex", "进程"},
		{"shutdown -h now", "关机"},
		{"truncate -s 0 app.log", "清空文件"},
		{"> app.log", "清空文件"},
		{"echo '' > config.json", "清空文件"},
	}

	for _, tc := range dangerous {
		match, ok := CheckDangerousCommand(tc.cmd)
		if !ok {
			t.Errorf("expected dangerous for %q (%s), got safe", tc.cmd, tc.category)
			continue
		}
		if match.Category != tc.category {
			t.Errorf("cmd %q category = %q, want %q", tc.cmd, match.Category, tc.category)
		}
	}

	safe := []string{
		"ls -la",
		"git status",
		"git push origin main",
		"echo hello >> app.log",
		"make test > /dev/null 2>&1",
		`echo "1 > 0"`,
		"sum file.txt",
		"rm temp.txt",
	}
	for _, cmd := range safe {
		if match, ok := CheckDangerousCommand(cmd); ok {
			t.Errorf("expected safe for %q, got dangerous (%s)", cmd, match.Category)
		}
	}
}

func TestManagerOwnerOnlyAndLifecycle(t *testing.T) {
	testOwnerID := config.OwnerUserIDs()[0]
	bridge := &fakeBridge{
		sessions: []SessionInfo{
			{Index: 1, SessionID: "uuid-1", Name: "zsh", Path: "/tmp", JobName: "zsh"},
			{Index: 2, SessionID: "uuid-2", Name: "codex", Path: "/repo", JobName: "codex"},
		},
		newSession: SessionInfo{Index: 1, SessionID: "uuid-new", Name: "zsh", Path: "/home", JobName: "zsh"},
		snapText:   "line 1\nline 2",
	}
	stateFile := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)

	mgr := NewManager(bridge, stateFile)
	mgr.now = func() time.Time { return now }

	// Non-owner must never succeed.
	if _, err := mgr.NewWindow(context.Background(), testBotID, testNonOwnerID, ""); err == nil {
		t.Fatal("expected NewWindow to reject non-owner")
	}
	if mgr.InTerminalMode(testBotID, testNonOwnerID) {
		t.Fatal("non-owner must never be in terminal mode")
	}

	// Owner creates window and enters terminal mode.
	sess, err := mgr.NewWindow(context.Background(), testBotID, testOwnerID, "/work")
	if err != nil {
		t.Fatalf("NewWindow: %v", err)
	}
	if sess.SessionID != "uuid-new" || !mgr.InTerminalMode(testBotID, testOwnerID) {
		t.Fatalf("unexpected state after NewWindow: %+v", sess)
	}

	// Reload from disk preserves binding.
	mgr2 := NewManager(bridge, stateFile)
	mgr2.now = func() time.Time { return now }
	if !mgr2.InTerminalMode(testBotID, testOwnerID) {
		t.Fatal("expected persisted binding after reload")
	}
	if botID, userID, ok := mgr2.LookupBoundOwner("w1t0p0:uuid-new"); !ok || botID != testBotID || userID != testOwnerID {
		t.Fatalf("LookupBoundOwner = (%q, %q, %v)", botID, userID, ok)
	}

	// Switch to session 2 (running codex) -> dangerous check skipped inside codex TUI.
	if _, err := mgr.UseSession(context.Background(), testBotID, testOwnerID, 2); err != nil {
		t.Fatalf("UseSession(2): %v", err)
	}
	res, err := mgr.SendInput(context.Background(), testBotID, testOwnerID, "rm -rf build", true)
	if err != nil || !res.Sent || res.PendingConfirm != nil {
		t.Fatalf("expected direct passthrough inside codex TUI, got %+v err=%v", res, err)
	}

	// Switch to session 1 (shell) -> rm -rf pauses for confirmation.
	if _, err := mgr.UseSession(context.Background(), testBotID, testOwnerID, 1); err != nil {
		t.Fatalf("UseSession(1): %v", err)
	}
	beforeCount := len(bridge.sentTexts)
	res, err = mgr.SendInput(context.Background(), testBotID, testOwnerID, "rm -rf build", true)
	if err != nil || res.PendingConfirm == nil || len(bridge.sentTexts) != beforeCount {
		t.Fatalf("expected dangerous pause, got %+v err=%v", res, err)
	}

	// Any reply other than literal "确认" cancels.
	exec, msg, err := mgr.ResolveConfirm(context.Background(), testBotID, testOwnerID, "取消")
	if err != nil || exec || !strings.Contains(msg, "已取消") || len(bridge.sentTexts) != beforeCount {
		t.Fatalf("expected cancel, got exec=%v msg=%q err=%v", exec, msg, err)
	}

	// Trigger again and confirm within 60s.
	res, err = mgr.SendInput(context.Background(), testBotID, testOwnerID, "rm -rf build", true)
	if err != nil || res.PendingConfirm == nil {
		t.Fatalf("expected second dangerous pause: %+v %v", res, err)
	}
	exec, msg, err = mgr.ResolveConfirm(context.Background(), testBotID, testOwnerID, " 确认 ")
	if err != nil || !exec || !strings.Contains(msg, "已确认") || len(bridge.sentTexts) != beforeCount+1 {
		t.Fatalf("expected confirm execution, got exec=%v msg=%q err=%v", exec, msg, err)
	}

	// Expiry after 60s cancels without executing.
	res, err = mgr.SendInput(context.Background(), testBotID, testOwnerID, "rm -rf old", true)
	if err != nil || res.PendingConfirm == nil {
		t.Fatalf("expected third dangerous pause")
	}
	now = now.Add(61 * time.Second)
	exec, msg, err = mgr.ResolveConfirm(context.Background(), testBotID, testOwnerID, "确认")
	if err != nil || exec || !strings.Contains(msg, "超过 60 秒") {
		t.Fatalf("expected expiry cancel, got exec=%v msg=%q err=%v", exec, msg, err)
	}

	// Idle expiry after 30 minutes automatically exits terminal mode.
	now = now.Add(31 * time.Minute)
	if mgr.InTerminalMode(testBotID, testOwnerID) {
		t.Fatal("expected idle timeout to exit terminal mode")
	}
}

func TestIdleExitScopeAndRestart(t *testing.T) {
	ctx, owner := t.Context(), config.OwnerUserIDs()[0]
	bridge := &fakeBridge{sessions: []SessionInfo{{Index: 6, SessionID: "original", JobName: "zsh"}}}
	path := filepath.Join(t.TempDir(), "state.json")
	m := NewManager(bridge, path)
	now := time.Now()
	m.now = func() time.Time { return now }
	if _, err := m.UseSession(ctx, testBotID, owner, 6); err != nil {
		t.Fatal(err)
	}
	now = now.Add(DefaultIdleTimeout)
	if id, idle := m.MessageRoute(testBotID, owner); id != "original" || idle {
		t.Fatal("must remain bound at exactly 30 minutes")
	}
	now = now.Add(time.Nanosecond)
	if _, _, ok := m.LookupBoundOwner("original"); ok {
		t.Fatal("a local callback reached an expired binding")
	}
	if _, ok := m.TakeIdleExit(testBotID, testNonOwnerID); ok {
		t.Fatal("non-owner received an idle notice")
	}
	if _, ok := m.TakeIdleExit("other", owner); ok {
		t.Fatal("idle notice leaked to another conversation")
	}
	m = NewManager(bridge, path)
	if id, idle := m.MessageRoute(testBotID, owner); id != "" || !idle || m.InTerminalMode(testBotID, owner) {
		t.Fatal("restart should preserve a pending notice without reviving the binding")
	}
	if index, ok := m.TakeIdleExit(testBotID, owner); !ok || index != 6 {
		t.Fatalf("missing previous window number: %d %t", index, ok)
	}
	m = NewManager(bridge, path)
	if _, ok := m.TakeIdleExit(testBotID, owner); ok {
		t.Fatal("delivered notice was replayed")
	}
	bridge.sessions[0].SessionID = "replacement"
	if _, err := m.UseSession(ctx, testBotID, owner, 6); err == nil || !strings.Contains(err.Error(), "/ls") {
		t.Fatal("reconnect should not select a different pane under the old number")
	}
	if _, _, err := m.ListSessions(ctx, testBotID, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := m.UseSession(ctx, testBotID, owner, 6); err != nil {
		t.Fatal(err)
	}
	if !m.Exit(testBotID, owner) {
		t.Fatal("expected active binding after refresh")
	}
	if _, ok := NewManager(bridge, path).TakeIdleExit(testBotID, owner); ok {
		t.Fatal("manual exit must not produce an idle notice")
	}
}

func TestManagerReloadDropsFormerOwnerBinding(t *testing.T) {
	const formerOwnerID = "former-owner@im.wechat"
	now := time.Now()
	currentOwnerID := config.OwnerUserIDs()[0]
	saved := map[string]Binding{
		bindingKey(testBotID, currentOwnerID): {BotID: testBotID, UserID: currentOwnerID, SessionID: "current-session", LastActivity: now},
		bindingKey(testBotID, formerOwnerID): {
			BotID: testBotID, UserID: formerOwnerID, SessionID: "former-session", LastActivity: now,
			PendingConfirm: &PendingConfirm{SessionID: "former-session", Command: "echo fixture", ExpiresAt: now.Add(time.Hour)},
		},
	}
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	bridge := &fakeBridge{}
	mgr := NewManager(bridge, path)
	if !mgr.InTerminalMode(testBotID, currentOwnerID) || len(mgr.bindings) != 1 {
		t.Fatal("reloading bindings must preserve only the current owner's session")
	}
	if mgr.InTerminalMode(testBotID, formerOwnerID) || mgr.HasPendingConfirm(testBotID, formerOwnerID) {
		t.Fatal("former owner retained terminal mode or a pending confirmation")
	}
	if _, _, ok := mgr.LookupBoundOwner("former-session"); ok {
		t.Fatal("terminal callbacks can still target the former owner's session")
	}
	ctx := context.Background()
	if result, err := mgr.SendInput(ctx, testBotID, formerOwnerID, "echo fixture", true); err == nil || result.Sent {
		t.Fatal("former owner could send terminal input")
	}
	if executed, _, err := mgr.ResolveConfirm(ctx, testBotID, formerOwnerID, "确认"); err == nil || executed || len(bridge.sentTexts) != 0 {
		t.Fatal("a former-owner command reached the terminal bridge")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTerminalWriteTimeout(t *testing.T) {
	owner := config.OwnerUserIDs()[0]
	for _, tc := range []struct {
		name, job, screen, want string
	}{
		{"draft", "codex", "› 私人草稿\n\n ⚠ 1 warning · f2 to view", "草稿"},
		{"empty", "codex", "› 上一条消息\n\n› Ask Codex to do anything\n\n ? for shortcuts", "输入框为空"},
		{"busy", "codex", "Working (esc to interrupt)\n\n› Ask Codex to do anything\n\n ? for shortcuts", "正在处理"},
		{"unknown", "codex", "其他输出", "无法核实"},
		{"read failure", "codex", "", "无法核实"},
		{"shell", "zsh", "› 私人草稿\n\n status", "无法核实"},
		{"switch", "codex", "› 私人草稿\n\n status", "无法核实"},
		{"other error", "codex", "", "拒绝连接"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m *Manager
			var writes, snaps int
			hc := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch r.URL.Path {
				case "/sessions":
					json.NewEncoder(rec).Encode(map[string]any{"sessions": []SessionInfo{{SessionID: "original", JobName: tc.job}}})
				case "/sessions/send":
					writes++
					if tc.name == "other error" {
						return nil, errors.New("拒绝连接")
					}
					return nil, context.DeadlineExceeded
				case "/sessions/snap":
					snaps++
					deadline, ok := r.Context().Deadline()
					if r.Method != http.MethodGet || r.URL.Query().Get("session_id") != "original" || !ok || time.Until(deadline) > 2*time.Second {
						t.Fatal("expected a bounded, read-only check of the original pane")
					}
					if tc.name == "switch" {
						m.Exit(testBotID, owner)
					}
					if tc.name == "read failure" {
						return nil, context.DeadlineExceeded
					}
					json.NewEncoder(rec).Encode(map[string]string{"text": tc.screen})
				default:
					t.Fatalf("unexpected bridge call %s", r.URL.Path)
				}
				return rec.Result(), nil
			})}
			m = NewManager(NewStaticBridgeClientWithHTTP("http://bridge.local", "test", hc), "")
			m.bindings[bindingKey(testBotID, owner)] = &Binding{BotID: testBotID, UserID: owner, SessionID: "original", LastActivity: time.Now()}
			_, err := m.SendInput(context.Background(), testBotID, owner, "/Native", true)
			wantSnaps := 1
			if tc.job != "codex" || tc.name == "other error" {
				wantSnaps = 0
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "私人") ||
				(tc.name != "other error" && !strings.Contains(err.Error(), "超时")) || writes != 1 || snaps != wantSnaps {
				t.Fatalf("writes=%d snaps=%d err=%v", writes, snaps, err)
			}
		})
	}
}

func TestBridgeClientAuthAndEndpoints(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Bridge-Token") != "secret-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/sessions":
			json.NewEncoder(w).Encode(map[string]any{
				"sessions": []SessionInfo{{Index: 1, SessionID: "s1", Name: "zsh"}},
			})
		case "/sessions/snap":
			if r.URL.Query().Get("session_id") != "s1" {
				http.Error(w, "bad session", http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"text": "hello screen"})
		default:
			http.NotFound(w, r)
		}
	})

	hc := &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	client := NewStaticBridgeClientWithHTTP("http://bridge.local", "secret-tok", hc)
	sessions, err := client.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "s1" {
		t.Fatalf("ListSessions = %+v, %v", sessions, err)
	}
	snap, err := client.Snap(context.Background(), "s1")
	if err != nil || snap != "hello screen" {
		t.Fatalf("Snap = %q, %v", snap, err)
	}

	badClient := NewStaticBridgeClientWithHTTP("http://bridge.local", "wrong", hc)
	if _, err := badClient.ListSessions(context.Background()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
}

func TestRedactSecrets(t *testing.T) {
	in := "OPENAI=sk-1234567890abcdef123456 GH=ghp_1234567890abcdef123456 AWS=AKIAIOSFODNN7EXAMPLE"
	out := RedactSecrets(in)
	for _, leaked := range []string{"sk-1234567890abcdef123456", "ghp_1234567890abcdef123456", "AKIAIOSFODNN7EXAMPLE"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("secret leaked in redacted output: %s", out)
		}
	}
}
