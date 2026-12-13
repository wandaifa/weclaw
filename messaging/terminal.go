package messaging

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/terminal"
)

const (
	terminalResultFooter = "/snap 看屏幕 · /key esc 中断 · /exit 退出终端模式"
	terminalBoundFooter  = "发送 /codex、/claude 或 /agy 启动 · /ls 查看会话 · /exit 退出终端模式"
	terminalListFooter   = "60 秒内直接回复数字切换窗口，也可用 /use 编号\n/close 编号 关闭 · /new 新建"
	terminalSnapFooter   = "\n\n/key esc 中断 · /exit 退出终端模式"
	terminalSnapLimit    = weChatTextSafetyLimitBytes - len(terminalSnapFooter) - 64 // room for the part number
	terminalIdleMinutes  = int(terminal.DefaultIdleTimeout / time.Minute)
)

var (
	terminalIdleHint   = fmt.Sprintf("⏳ 空闲超过 %d 分钟自动解除绑定", terminalIdleMinutes)
	terminalIdleNotice = fmt.Sprintf("⏰ 终端绑定已因空闲超过 %d 分钟自动解除，原窗口不会因此关闭。", terminalIdleMinutes)
)

func terminalIdleReply(index int, command string) string {
	notice := terminalIdleNotice
	switch command {
	case "/exit":
		notice += "\n当前已回到聊天模式。"
	case "/snap":
	default:
		notice += "\n本条消息未提交，重新绑定后请重发。"
	}
	actions := "/ls 查看会话，回复数字重新绑定"
	if index > 0 {
		actions = fmt.Sprintf("/ls 查看会话 · /use %d 重新绑定", index)
	}
	return notice + "\n\n" + actions
}

// SetTerminalManager enables owner-only iTerm2 terminal control commands.
func (h *Handler) SetTerminalManager(mgr *terminal.Manager) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.terminal = mgr
}

func (h *Handler) terminalManager() *terminal.Manager {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.terminal
}

var errTerminalInterrupt = errors.New("收到终端控制指令，本轮图文转发已中断。")

type useSelection struct {
	index int
	id    string
	err   error
}
type useSelectionKey struct{}

type terminalList struct {
	sentAt time.Time
	panes  map[int]string
}

func terminalReceivedAt(ctx context.Context) time.Time {
	if state, ok := ctx.Value(replyFeedbackKey{}).(*replyFeedback); ok {
		return state.receivedAt
	}
	return time.Now()
}

func (list *terminalList) accepts(job *chatJob, text string) bool {
	if list == nil || len(job.msg.ItemList) != 1 || text == "" || strings.Trim(text, "0123456789") != "" {
		return false
	}
	item := job.msg.ItemList[0]
	if item.Type != ilink.ItemTypeText || item.TextItem == nil {
		return false
	}
	if ref := strings.TrimSpace(string(item.RefMsg)); ref != "" && ref != "null" {
		return false
	}
	age := terminalReceivedAt(job.ctx).Sub(list.sentAt)
	return age >= 0 && age < time.Minute
}

// Resolve both forms at admission so a later /use sees the planned pane even
// if the preceding number is still queued. Keep the raw message for renewal.
func (h *Handler) prepareTerminalSelection(job *chatJob, queue *chatQueue, mgr *terminal.Manager, list *terminalList, cmd string) *useSelection {
	numeric := list.accepts(job, cmd)
	if !numeric && cmd != "/use" && !strings.HasPrefix(cmd, "/use ") {
		return nil
	}
	bot, user := job.client.BotID(), job.msg.FromUserID
	if mgr.HasPendingConfirm(bot, user) || (numeric && h.shouldAcknowledgeContinuation(job.ctx, bot, user, cmd)) {
		return nil
	}
	job.passDuringMerge = true
	if numeric {
		job.mergeable = false
		cmd = "/use " + cmd
	}
	index, valid := useIndex(cmd)
	if numeric && (!valid || list.panes[index] == "") {
		queue.terminalList = list // A typo does not extend the original deadline.
		return &useSelection{err: errors.New("编号无效，请在原时限内重选，或发 /ls 刷新列表。")}
	}
	if !valid {
		return nil
	}
	target, err := mgr.ResolveSelection(job.ctx, bot, user, index)
	return &useSelection{index: index, id: target.SessionID, err: err}
}

func (h *Handler) offerTerminalList(key string, panes map[int]string) {
	value, ok := h.chatQueues.Load(key)
	if !ok {
		return
	}
	queue := value.(*chatQueue)
	queue.admit.Lock()
	defer queue.admit.Unlock()
	queue.mu.Lock()
	defer queue.mu.Unlock()
	// A message received while /ls was being sent already ended the choice.
	if len(queue.jobs) == 0 {
		queue.terminalList = &terminalList{sentAt: time.Now(), panes: panes}
	}
}

func useIndex(text string) (int, bool) {
	cmd := strings.Fields(text)
	if len(cmd) != 2 || cmd[0] != "/use" {
		return 0, false
	}
	i, err := strconv.Atoi(cmd[1])
	return i, err == nil && i > 0
}

func interruptsTerminalTurn(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "/new", "/exit", "/close", "/key":
		return true
	}
	return false
}

func (h *Handler) handleTerminalImages(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, sources []ilink.WeixinMessage, sessionID, text string) {
	mgr := h.terminalManager()
	clientID := NewClientID()
	foreground, err := mgr.BoundJob(ctx, client.BotID(), msg.FromUserID, sessionID)
	if err != nil {
		h.sendTerminalReply(ctx, client, msg.FromUserID, err.Error(), msg.ContextToken, clientID)
		return
	}
	if mgr.HasPendingConfirm(client.BotID(), msg.FromUserID) || foreground != "codex" {
		h.sendTerminalReply(ctx, client, msg.FromUserID, "图片未提交。请先结束待确认操作，并绑定正在运行 Codex 的终端。", msg.ContextToken, clientID)
		return
	}
	var paths []string
	for i, img := range extractImages(msg) {
		data, err := downloadInboundImage(ctx, img)
		var path string
		if err == nil {
			path, err = saveInboundImage(defaultInboundImageDir(), msg.FromUserID, data)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.sendTerminalReply(ctx, client, msg.FromUserID, fmt.Sprintf("第 %d 张图片下载或保存失败，本轮未提交。", i+1), msg.ContextToken, clientID)
			return
		}
		source := msg
		if i < len(sources) {
			source = sources[i]
		}
		persistInboundMedia(client.BotID(), source, "image", filepath.Base(path), path, int64(len(data)))
		if h.saveDir != "" {
			if _, err := h.archiveImage(data); err != nil {
				log.Printf("[terminal] failed to archive image %d: %v", i+1, err)
			}
		}
		paths = append(paths, path)
	}
	if text == "" {
		text = "请按顺序描述收到的图片。"
	} else {
		text = withQuotedContext(ctx, client, msg.FromUserID, text)
	}
	h.submitTerminalTurn(ctx, client, msg, sessionID, text, paths)
}

func (h *Handler) submitTerminalTurn(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, sessionID, text string, paths []string) {
	h.contextTokens.Store(msg.FromUserID, msg.ContextToken)
	err := h.terminalManager().SendCodexTurnAt(ctx, client.BotID(), msg.FromUserID, sessionID, text, paths, terminalReceivedAt(ctx))
	if err != nil && ctx.Err() == nil {
		h.sendTerminalReply(ctx, client, msg.FromUserID, err.Error(), msg.ContextToken, NewClientID())
	}
}

func (h *Handler) handleOwnerTerminal(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, text, clientID string) bool {
	if !config.IsOwner(msg.FromUserID) {
		return false
	}
	mgr := h.terminalManager()
	if mgr == nil {
		return false
	}

	botID := client.BotID()
	userID := msg.FromUserID
	trimmed := strings.TrimSpace(text)

	// Any message while a high-risk command is awaiting confirmation resolves or
	// cancels that confirmation first (spec: only literal "确认" runs it).
	if mgr.InTerminalMode(botID, userID) && mgr.HasPendingConfirm(botID, userID) {
		_, reply, err := mgr.ResolveConfirm(ctx, botID, userID, trimmed)
		if err != nil {
			reply = fmt.Sprintf("确认处理失败：%v", err)
		}
		h.sendTerminalReply(ctx, client, userID, reply, msg.ContextToken, clientID)
		return true
	}

	index, expired := mgr.TakeIdleExit(botID, userID)
	if trimmed == "/ls" {
		notice := ""
		if expired {
			notice = terminalIdleNotice + "\n"
		}
		sessions, currentID, err := mgr.ListSessions(ctx, botID, userID)
		if err != nil {
			h.sendTerminalReply(ctx, client, userID, notice+fmt.Sprintf("获取会话列表失败：%v", err), msg.ContextToken, clientID)
			return true
		}
		if len(sessions) == 0 {
			h.sendTerminalReply(ctx, client, userID, notice+"当前没有打开的 iTerm2 会话。\n发送 /new 新建终端窗口", msg.ContextToken, clientID)
			return true
		}
		lines := []string{"当前 iTerm2 会话："}
		panes := make(map[int]string, len(sessions))
		for _, s := range sessions {
			lines = append(lines, terminal.FormatSessionSummary(s, currentID != "" && s.SessionID == currentID))
			panes[s.Index] = s.SessionID
		}
		lines = append(lines, "", notice+terminalListFooter)
		if h.sendTerminalReply(ctx, client, userID, strings.Join(lines, "\n"), msg.ContextToken, clientID) {
			h.offerTerminalList(chatKey(client, userID), panes)
		}
		return true
	}

	// Commands available to the owner in both chat mode and terminal mode.
	if reply, handled := h.handleSharedTerminalCommand(ctx, mgr, botID, userID, trimmed); handled {
		if expired && !mgr.InTerminalMode(botID, userID) {
			reply = terminalIdleNotice + "\n" + reply
		}
		h.sendTerminalReply(ctx, client, userID, reply, msg.ContextToken, clientID)
		return true
	}

	if expired {
		h.sendTerminalReply(ctx, client, userID, terminalIdleReply(index, trimmed), msg.ContextToken, clientID)
		return true
	}
	if !mgr.InTerminalMode(botID, userID) {
		if trimmed == "/snap" || trimmed == "/exit" || trimmed == "/key" || strings.HasPrefix(trimmed, "/key ") {
			h.sendTerminalReply(ctx, client, userID, "当前未绑定终端会话。\n/ls 查看会话，回复数字选窗", msg.ContextToken, clientID)
			return true
		}
		return false
	}

	// Terminal-mode-only control commands.
	if trimmed == "/exit" {
		_, pending := mgr.ExitWithStatus(botID, userID)
		reply := "已退出终端模式，回到聊天模式（终端窗口仍在电脑上运行）。\n发送 /ls 查看会话 · /use 编号 重新接入"
		if pending {
			reply += "\n上条消息已提交，答案将留在原终端。"
		}
		h.sendTerminalReply(ctx, client, userID, reply, msg.ContextToken, clientID)
		return true
	}

	if trimmed == "/snap" {
		snap, err := mgr.Snap(ctx, botID, userID)
		if err != nil {
			h.sendTerminalReply(ctx, client, userID, fmt.Sprintf("截屏失败：%v", err), msg.ContextToken, clientID)
			return true
		}
		for _, part := range terminalSnapReplies(snap) {
			if !h.sendTerminalReply(ctx, client, userID, part, msg.ContextToken, clientID) {
				break
			}
			clientID = "" // SendTextReply assigns a fresh ID to subsequent parts.
		}
		return true
	}

	if trimmed == "/key" || strings.HasPrefix(trimmed, "/key ") {
		rawKey := strings.TrimSpace(strings.TrimPrefix(trimmed, "/key"))
		if rawKey == "" {
			h.sendTerminalReply(ctx, client, userID, "用法：/key 按键（支持 esc、enter、ctrl-c、up、down、tab）", msg.ContextToken, clientID)
			return true
		}
		key, err := mgr.SendKey(ctx, botID, userID, rawKey)
		if err != nil {
			h.sendTerminalReply(ctx, client, userID, fmt.Sprintf("%v", err), msg.ContextToken, clientID)
			return true
		}
		h.sendTerminalReply(ctx, client, userID, fmt.Sprintf("已发送按键：%s", key), msg.ContextToken, clientID)
		return true
	}

	// Exact /codex, /claude, or /agy (case-insensitive) launches that CLI in the bound window.
	if strings.EqualFold(trimmed, "/codex") || strings.EqualFold(trimmed, "/claude") || strings.EqualFold(trimmed, "/agy") {
		cmdName := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
		running, err := mgr.LaunchCLI(ctx, botID, userID, cmdName)
		if err != nil {
			h.sendTerminalReply(ctx, client, userID, err.Error(), msg.ContextToken, clientID)
			return true
		}
		if running {
			h.sendTerminalReply(ctx, client, userID, "当前窗口已在运行 "+cmdName+"。发 /snap 可查看进度。", msg.ContextToken, clientID)
			return true
		}
		reply := fmt.Sprintf("已向当前终端提交 %s 启动命令。\n%s", cmdName, terminalResultFooter)
		h.sendTerminalReply(ctx, client, userID, reply, msg.ContextToken, clientID)
		return true
	}

	// Double-slash escape ("//new" -> "/new") forwards a slash command literally.
	payload := strings.TrimRight(text, "\r\n")
	if !strings.HasPrefix(trimmed, "/") {
		if id, ok := mgr.CurrentSessionID(botID, userID); ok {
			job, err := mgr.BoundJob(ctx, botID, userID, id)
			if err != nil {
				h.sendTerminalReply(ctx, client, userID, err.Error(), msg.ContextToken, clientID)
				return true
			}
			if job == "codex" {
				h.submitTerminalTurn(ctx, client, msg, id, payload, nil)
				return true
			}
		}
	}
	if strings.HasPrefix(trimmed, "//") {
		payload = trimmed[1:]
	}

	res, err := mgr.SendInput(ctx, botID, userID, payload, true)
	if err != nil {
		h.sendTerminalReply(ctx, client, userID, fmt.Sprintf("发送到终端失败：%v", err), msg.ContextToken, clientID)
		return true
	}
	if res.PendingConfirm != nil {
		reply := fmt.Sprintf(
			"检测到高危命令：%s（%s）\n回复「确认」执行，其他内容取消。60 秒内有效。",
			res.PendingConfirm.Command,
			res.PendingConfirm.Category,
		)
		h.sendTerminalReply(ctx, client, userID, reply, msg.ContextToken, clientID)
		return true
	}

	go func() {
		if err := SendTypingState(ctx, client, userID, msg.ContextToken); err != nil {
			log.Printf("[terminal] failed to send typing indicator: %v", err)
		}
	}()
	return true
}

type snapSection struct {
	heading string
	body    string
}

// Only the title leaves the code fence. Keep its text literal inside the bold span.
var snapTitleEscaper = strings.NewReplacer(
	"\\", "\\\\", "*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~",
	"[", "\\[", "](", "\\]\\(", "<", "\\<",
)

// Codex and Claude mark replies with a bullet and indent continuation rows.
// Leave ambiguous shell output, drafts and literal code examples untouched.
func snapSections(screen string) []snapSection {
	if !strings.Contains(screen, "###") {
		return []snapSection{{body: screen}}
	}
	lines := strings.Split(screen, "\n")
	var sections []snapSection
	var heading string
	start := 0
	flush := func(end int) {
		body := strings.Join(lines[start:end], "\n")
		if strings.TrimSpace(body) == "" {
			body = ""
		}
		if heading != "" || body != "" {
			sections = append(sections, snapSection{heading, body})
		}
	}
	var fence markdownFence
	inReply := false
	for i, line := range lines {
		first := strings.HasPrefix(line, "• ") || strings.HasPrefix(line, "● ")
		body := strings.TrimPrefix(line, "  ")
		if first {
			body = line[len("• "):]
		}
		if fence.width == 0 && line != "" && !strings.HasPrefix(line, "  ") {
			inReply = first
		}
		if fence.consume(body) || !inReply || !strings.HasPrefix(body, "###") {
			continue
		}
		if !first && i > 0 && strings.TrimSpace(lines[i-1]) != "" {
			continue
		}
		if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
			continue
		}
		match := reATXHeading.FindStringSubmatch(body)
		if match == nil || match[1] != "###" {
			continue
		}
		title := strings.TrimSpace(match[2])
		if len(title) > 4 && strings.HasPrefix(title, "**") && strings.HasSuffix(title, "**") {
			title = strings.TrimSpace(title[2 : len(title)-2])
		}
		title = snapTitleEscaper.Replace(title)
		// An oversized line belongs in the UTF-8 aware code splitter.
		if title == "" || len(title) > terminalSnapLimit-32 {
			continue
		}
		// The blank lines bordering a title become Markdown block separators.
		end := i
		if end > start && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		flush(end)
		heading = "**" + title + "**"
		start = min(i+2, len(lines))
	}
	flush(len(lines))
	return sections
}

// Return one independently copyable block and any text that did not fit.
func snapCodeBlock(body string, limit int) (string, string) {
	size := min(len(body), limit-8)
	for {
		part := body[:size]
		if size < len(body) {
			if newline := strings.LastIndexByte(part, '\n'); newline >= 0 {
				part = part[:newline+1]
			} else {
				part, _ = splitTextAtByteLimit(body, size)
			}
		}
		width := 3
		for _, run := range reBackticks.FindAllStringIndex(part, -1) {
			width = max(width, run[1]-run[0]+1)
		}
		if len(part)+2*width+2 > limit {
			size = len(part) / 2
			continue
		}
		fence := strings.Repeat("`", width)
		return fence + "\n" + part + "\n" + fence, body[len(part):]
	}
}

// Fence each screen fragment separately. The normal paragraph splitter would
// otherwise break a code block at blank lines or in the middle of a long row.
func terminalSnapReplies(screen string) []string {
	screen = strings.ReplaceAll(screen, "\r\n", "\n")
	screen = terminal.RedactSecrets(strings.ReplaceAll(screen, "\x00", " "))
	if strings.TrimSpace(screen) == "" {
		return []string{"(当前屏幕为空)" + terminalSnapFooter}
	}

	var parts []string
	var message strings.Builder
	appendBlock := func(block string) {
		if message.Len() > 0 && message.Len()+2+len(block) > terminalSnapLimit {
			parts = append(parts, message.String())
			message.Reset()
		}
		if message.Len() > 0 {
			message.WriteString("\n\n")
		}
		message.WriteString(block)
	}
	for _, section := range snapSections(screen) {
		if section.body == "" {
			appendBlock(section.heading)
			continue
		}
		// Keep a heading with the first block, even at a message boundary.
		prefix := section.heading
		if prefix != "" {
			prefix += "\n\n"
		}
		for section.body != "" {
			code, rest := snapCodeBlock(section.body, terminalSnapLimit-len(prefix))
			appendBlock(prefix + code)
			prefix = ""
			section.body = rest
		}
	}
	parts = append(parts, message.String())
	if len(parts) > 1 {
		for i, part := range parts {
			parts[i] = fmt.Sprintf("〖%d/%d〗\n\n%s", i+1, len(parts), part)
		}
	}
	parts[len(parts)-1] += terminalSnapFooter
	return parts
}

func (h *Handler) handleSharedTerminalCommand(ctx context.Context, mgr *terminal.Manager, botID, userID, trimmed string) (string, bool) {
	if trimmed == "/new" || strings.HasPrefix(trimmed, "/new ") {
		cwd := strings.TrimSpace(strings.TrimPrefix(trimmed, "/new"))
		sess, err := mgr.NewWindow(ctx, botID, userID, cwd)
		if err != nil {
			return fmt.Sprintf("新建终端窗口失败：%v", err), true
		}
		label := sess.Name
		if label == "" {
			label = sess.SessionID
		}
		path := sess.Path
		if path == "" {
			path = "-"
		}
		return fmt.Sprintf("已新建终端窗口并进入终端模式：%s\n目录：%s\n%s\n%s", label, path, terminalBoundFooter, terminalIdleHint), true
	}

	selection, selected := ctx.Value(useSelectionKey{}).(useSelection)
	if selected || trimmed == "/use" || strings.HasPrefix(trimmed, "/use ") {
		if selection.err != nil {
			return selection.err.Error(), true
		}
		idx := selection.index
		if !selected {
			var ok bool
			if idx, ok = useIndex(trimmed); !ok {
				return "用法：/use 编号（例如 /use 1），先发 /ls 查看编号", true
			}
		}
		sess, err := mgr.UseSelectedSession(ctx, botID, userID, idx, selection.id)
		if err != nil {
			return fmt.Sprintf("切换会话失败：%v", err), true
		}
		proj := terminal.ShortProjectName(sess.Path, sess.Name, sess.SessionID)
		job := strings.TrimLeft(strings.TrimSpace(sess.JobName), "-")
		if job == "" {
			job = "-"
		}
		footer := terminalBoundFooter
		if job == "codex" {
			footer = "/snap 看进度 · /ls 查看会话 · /exit 退出终端模式"
			if sess.CheckingReply {
				footer = "Codex 已回答，等待核对终端。若有选择面板，请先在原窗口处理。\n" + footer
			} else if sess.AwaitingReply {
				footer = "上条微信消息已提交，正在等回复。\n" + footer
			} else if sess.CodexThread == "" {
				footer = "已绑定窗格，聊天编号待核实。\n" + footer
			}
		}
		if sess.LeftSubmitted {
			footer += "\n上条消息已提交，答案将留在原终端。"
		}
		verb := "已切换到会话"
		if sess.AlreadyBound {
			verb = "当前已是会话"
		} else {
			footer += "\n" + terminalIdleHint
		}
		title := strings.TrimSpace(sess.Title)
		if title != "" {
			title = " — " + title
		}
		return fmt.Sprintf("%s %d：**%s** · %s%s\n%s", verb, idx, proj, job, title, footer), true
	}

	if trimmed == "/close" || strings.HasPrefix(trimmed, "/close ") {
		arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/close"))
		idx, err := strconv.Atoi(arg)
		if err != nil || idx <= 0 {
			return "用法：/close 编号（例如 /close 1），先发 /ls 查看编号", true
		}
		sess, err := mgr.CloseSession(ctx, botID, userID, idx)
		if err != nil {
			return fmt.Sprintf("关闭会话失败：%v", err), true
		}
		return fmt.Sprintf("已关闭会话 %d：%s", idx, sess.Name), true
	}

	return "", false
}

func (h *Handler) sendTerminalReply(ctx context.Context, client *ilink.Client, userID, reply, contextToken, clientID string) bool {
	if err := SendTextReply(ctx, client, userID, reply, contextToken, clientID, ReplyMeta{Agent: "terminal", RawMarkdown: true}); err != nil {
		log.Printf("[terminal] failed to send reply to %s: %v", userID, err)
		return false
	}
	return true
}

// FormatTerminalResult formats an asynchronous shell/codex/claude/tui callback for WeChat.
// WeChat bot text messages render Markdown natively, so codex/claude/tui output
// preserves Markdown instead of flattening via MarkdownToPlainText.
func FormatTerminalResult(req terminal.ResultNotification) string {
	var body string
	switch req.Source {
	case "codex", "claude", "tui":
		body = strings.TrimSpace(req.Text)
		if body == "" {
			body = "(本轮无文本输出)"
		}
	default:
		out := strings.TrimSpace(req.Output)
		if req.ExitCode != nil && *req.ExitCode != 0 {
			if out != "" {
				body = fmt.Sprintf("[退出码 %d]\n```\n%s\n```", *req.ExitCode, out)
			} else {
				body = fmt.Sprintf("[退出码 %d]", *req.ExitCode)
			}
		} else if out != "" {
			body = fmt.Sprintf("```\n%s\n```", out)
		} else {
			body = "(命令已完成，无输出)"
		}
	}
	body = terminal.RedactSecrets(body)
	return body + "\n\n---\n" + terminalResultFooter
}
