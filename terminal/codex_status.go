package terminal

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

var errCodexBusy = errors.New("Codex 输入框暂不可用")
var errCodexBinding = errors.New("终端绑定已改变，请重新选择会话。")

// Keep only the marker and digest from the last visible user turn in this busy
// frame. Terminal output and local prompts must never become reply excerpts.
type workingPane struct {
	request, screenHash string
	hasPrompt           bool
}

func (workingPane) Error() string { return codexWorking.Error() }
func (workingPane) Unwrap() error { return codexWorking }

func visibleWorkingPane(screen string) workingPane {
	screen = "\n" + screen
	composer := strings.LastIndex(screen, "\n›")
	if composer < 0 {
		return workingPane{}
	}
	history := screen[:composer]
	start := strings.LastIndex(history, "\n› ")
	if start < 0 {
		return workingPane{}
	}
	// A user message may have several paragraphs. Codex indents its
	// continuation lines; stop before any following assistant/tool output.
	var prompt strings.Builder
	for i, line := range strings.Split(history[start+len("\n› "):], "\n") {
		if i > 0 && line != "" && !strings.HasPrefix(line, " ") {
			break
		}
		prompt.WriteString(strings.Join(strings.Fields(line), ""))
		// A pinned user turn can sit directly above indented tool output.
		// End at the bridge suffix; the full prompt digest is checked later.
		if strings.HasSuffix(strings.TrimSpace(line), "]") {
			s := prompt.String()
			at := strings.LastIndex(s, requestPrefix)
			if at >= 0 {
				id := s[at+len(requestPrefix) : len(s)-1]
				if _, err := uuid.Parse(id); err == nil {
					return workingPane{request: id, screenHash: promptDigest(s), hasPrompt: true}
				}
			}
		}
	}
	return workingPane{hasPrompt: true}
}

type composerError string

func (e composerError) Error() string        { return string(e) }
func (e composerError) Is(target error) bool { return target == errCodexBusy }

const (
	codexWorking      composerError = "Codex 正在回答，本条未提交。发 /snap 可查看进度。"
	codexHasDraft     composerError = "终端输入框里已有草稿，本条未提交，原草稿已保留。发 /snap 查看，在电脑上处理草稿后再发。"
	codexPanelOpen    composerError = "Codex 状态面板正在显示，本条未提交。发 /snap 可查看。"
	codexSelection    composerError = "Codex 正在等待选择，本条未提交。发 /snap 查看终端提示。"
	codexUnrecognized composerError = "暂时无法确认 Codex 输入框为空，本条未提交。发 /snap 可查看。"
)

func composerState(screen string) error {
	if statusPanel(screen) != "" {
		return codexPanelOpen
	}
	// Inspect the last composer only. Earlier user turns also start with this glyph.
	lines := strings.Split(strings.TrimRightFunc(screen, unicode.IsSpace), "\n")
	footer := strings.TrimSpace(lines[len(lines)-1])
	if strings.Contains(footer, "enter select") && strings.Contains(footer, "esc back") {
		return codexSelection
	}
	i := len(lines) - 1
	for ; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "›" || strings.HasPrefix(line, "› ") {
			break
		}
	}
	if i < 0 {
		return codexUnrecognized
	}
	for j := max(0, i-4); j < len(lines); j++ {
		if strings.Contains(strings.ToLower(lines[j]), "esc to interrupt") {
			return codexWorking
		}
	}
	trimArt := func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x2800 && r <= 0x28ff) }
	line := strings.TrimFunc(strings.TrimPrefix(strings.TrimSpace(lines[i]), "›"), trimArt)
	const placeholder = "Ask Codex to do anything"
	// With a draft the real TUI hides the shortcut hint. A literal placeholder
	// typed by hand is ambiguous and must never qualify as an empty composer.
	if line != "" && line != placeholder && i+1 < len(lines) {
		return codexHasDraft
	}
	if !strings.Contains(footer, "? for shortcuts") {
		return codexUnrecognized
	}
	if line != placeholder || !strings.HasPrefix(lines[i], "› ") {
		return codexUnrecognized
	}
	if i+1 >= len(lines) || strings.TrimSpace(lines[i+1]) != "" {
		return codexUnrecognized
	}
	return nil
}

// A status overlay can disappear one frame before the composer has been redrawn.
// Retry by reading only, without touching a draft or dismissing a user's panel.
func (m *Manager) requireIdleComposer(ctx context.Context, id string) error {
	until := time.Now().Add(800 * time.Millisecond)
	for {
		screen, err := m.codexScreen(ctx, id)
		if err != nil {
			return err
		}
		err = composerState(screen)
		if err == codexWorking {
			return visibleWorkingPane(screen)
		}
		if err != codexUnrecognized && err != codexPanelOpen || time.Now().After(until) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func statusPanel(screen string) string {
	const header = ">_ Session status"
	i := strings.LastIndex(screen, header)
	if i < 0 {
		return ""
	}
	panel := screen[i+len(header):]
	if !strings.Contains(strings.Join(strings.Fields(panel), " "), "Overview Configuration Session") ||
		!strings.HasSuffix(strings.TrimSpace(panel), "esc close") {
		return ""
	}
	return panel
}

func statusThread(panel string) string {
	for _, line := range strings.Split(panel, "\n") {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "Session:"); ok {
			id = strings.TrimSpace(id)
			if u, err := uuid.Parse(id); err == nil && u.String() == id {
				return id
			}
		}
	}
	return ""
}

func (m *Manager) codexScreen(ctx context.Context, id string) (string, error) {
	s, err := m.bridge.Snap(ctx, id)
	return strings.ReplaceAll(s, "\x00", " "), err
}

func (m *Manager) awaitCodexScreen(ctx context.Context, id string, matches func(string) bool) (string, error) {
	for {
		s, err := m.codexScreen(ctx, id)
		if err != nil || matches(s) {
			return s, err
		}
		select {
		case <-ctx.Done():
			return "", errors.New("未能在指定窗格确认 Codex 界面。")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m *Manager) currentBinding(bot, user string) *Binding {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := bindingKey(bot, user)
	m.expireStaleLocked(key)
	return m.bindings[key]
}

func (m *Manager) checkCodexPane(ctx context.Context, b *Binding) error {
	if b == nil || m.currentBinding(b.BotID, b.UserID) != b {
		return errCodexBinding
	}
	job, err := m.BoundJob(ctx, b.BotID, b.UserID, b.SessionID)
	if err != nil {
		return err
	}
	if job != "codex" || m.HasPendingConfirm(b.BotID, b.UserID) {
		return errors.New("终端已退出 Codex 或正在等待确认。")
	}
	return ctx.Err()
}

// A timed-out write may still land. Inspect only the original Codex pane,
// without opening /status, echoing screen text, retrying or pressing a key.
func (m *Manager) writeError(ctx context.Context, b *Binding, cause error) error {
	var timeout net.Error
	if !errors.Is(cause, context.DeadlineExceeded) && !(errors.As(cause, &timeout) && timeout.Timeout()) {
		return cause
	}
	const notice = "终端发送超时。"
	unknown := errors.New(notice + "无法核实输入框状态，请先检查原窗口，避免重复发送。")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if ctx.Err() != nil || m.checkCodexPane(ctx, b) != nil {
		return unknown
	}
	screen, err := m.codexScreen(ctx, b.SessionID)
	if err != nil || ctx.Err() != nil || m.currentBinding(b.BotID, b.UserID) != b {
		return unknown
	}
	switch composerState(screen) {
	case codexHasDraft:
		return errors.New(notice + "输入框里有草稿，已保留。发 /snap 查看，在电脑上处理草稿后再发。")
	case codexWorking:
		return errors.New(notice + "Codex 正在处理任务，无法确认是否为本条。请先发 /snap 查看进度。")
	case nil:
		return errors.New(notice + "当前输入框为空，无法确认是否已提交。请先发 /snap 核对结果，避免重复发送。")
	default:
		return unknown
	}
}

// Caller serializes access to the composer. Never press Enter on unverified text.
func (m *Manager) readCodexThread(parent context.Context, b *Binding) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	id := b.SessionID
	if err := m.checkCodexPane(ctx, b); err != nil {
		return "", err
	}
	if err := m.requireIdleComposer(ctx, id); err != nil {
		return "", err
	}
	if _, err := m.bridge.SendText(ctx, id, "/status", false); err != nil {
		return "", m.writeError(parent, b, err)
	}
	_, err := m.awaitCodexScreen(ctx, id, func(s string) bool {
		draft, ok := codexDraft(s)
		return ok && draft == "/status" && strings.Contains(s, "/statusline ")
	})
	if err != nil {
		return "", err
	}
	if err := m.checkCodexPane(ctx, b); err != nil {
		return "", err
	}
	if err := m.bridge.SendKey(ctx, id, "enter"); err != nil {
		return "", m.writeError(parent, b, err)
	}
	screen, err := m.awaitCodexScreen(ctx, id, func(s string) bool { return statusPanel(s) != "" })
	if err != nil {
		return "", err
	}
	// Restore only the status panel opened here, including on cancellation.
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if s, err := m.codexScreen(cleanup, id); err == nil && statusPanel(s) != "" {
			_ = m.bridge.SendKey(cleanup, id, "esc")
			_, _ = m.awaitCodexScreen(cleanup, id, func(s string) bool { return statusPanel(s) == "" })
		}
	}()
	for tab := 0; tab < 3; tab++ {
		panel := statusPanel(screen)
		if thread := statusThread(panel); thread != "" {
			return thread, nil
		}
		if panel == "" || tab == 2 {
			break
		}
		if err := m.checkCodexPane(ctx, b); err != nil {
			return "", err
		}
		if _, err := m.bridge.SendText(ctx, id, "\x1b[C", false); err != nil {
			return "", m.writeError(parent, b, err)
		}
		screen, err = m.awaitCodexScreen(ctx, id, func(s string) bool { return statusPanel(s) != panel })
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("无法确认当前 Codex 聊天编号。")
}

func (m *Manager) pairCodexThread(ctx context.Context, b *Binding) (string, error) {
	thread, err := m.readCodexThread(ctx, b)
	if err != nil {
		return "", err
	}
	return thread, m.recordCodexThread(b, thread, false)
}

func (m *Manager) recordCodexThread(b *Binding, thread string, explicitSelection bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindings[bindingKey(b.BotID, b.UserID)] != b {
		return errCodexBinding
	}
	if b.CodexThread == thread {
		return nil
	}
	oldThread, oldReplies := b.CodexThread, b.CodexReplies
	b.CodexReplies = nil
	if explicitSelection || b.CodexThread == "" {
		b.CodexThread = thread
	}
	if err := m.saveLocked(); err != nil {
		b.CodexThread, b.CodexReplies = oldThread, oldReplies
		return err
	}
	if b.CodexThread != thread {
		return errors.New("窗格已切换 Codex 聊天，请用 /use 编号 重新绑定。")
	}
	return nil
}
