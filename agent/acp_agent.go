package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ACPAgent communicates with ACP-compatible agents (claude-agent-acp, codex-acp, cursor agent, etc.) via stdio JSON-RPC 2.0.
type ACPAgent struct {
	command              string
	args                 []string
	model                string
	modelReasoningEffort string
	systemPrompt         string
	cwd                  string
	env                  map[string]string
	protocol             string // "legacy_acp" or "codex_app_server"
	restrictToWorkspace  bool

	mu            sync.Mutex
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	scanner       *bufio.Scanner
	started       bool
	nextID        atomic.Int64
	sessions      map[string]string             // conversationID -> sessionID (legacy ACP)
	sessionOwners map[string]string             // sessionID -> conversationID (legacy ACP), for policy lookups on permission requests
	threads       map[string]string             // conversationID -> threadID (codex app-server)
	policies      map[string]ConversationPolicy // conversationID -> sandbox tier
	personas      map[string]PersonaOverride    // conversationID -> persona override (codex app-server only)

	// pending tracks in-flight JSON-RPC requests
	pendingMu sync.Mutex
	pending   map[int64]chan *rpcResponse

	// notifications channel for session/update events
	notifyMu sync.Mutex
	notifyCh map[string]chan *sessionUpdate // sessionID -> channel
	turnCh   map[string]chan *codexTurnEvent

	stderr *acpStderrWriter // captures stderr for error reporting

	// rpcCall allows tests to stub JSON-RPC interactions without a subprocess.
	rpcCall func(ctx context.Context, method string, params interface{}) (json.RawMessage, error)
}

var _ MultiImageChatAgent = (*ACPAgent)(nil)

// ACPAgentConfig holds configuration for the ACP agent.
type ACPAgentConfig struct {
	Command              string   // path to ACP agent binary (claude-agent-acp, codex-acp, cursor agent, etc.)
	Args                 []string // extra args for command (e.g. ["acp"] for cursor)
	Model                string
	ModelReasoningEffort string
	SystemPrompt         string
	Cwd                  string            // working directory
	Env                  map[string]string // extra environment variables
	RestrictToWorkspace  bool              // require a named permission profile scoped to the conversation's cwd
}

// --- JSON-RPC types ---

type rpcRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int64       `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// --- ACP protocol types ---

type initParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities clientCapabilities `json:"clientCapabilities"`
}

type clientCapabilities struct {
	FS *fsCapabilities `json:"fs,omitempty"`
}

type fsCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type newSessionParams struct {
	Cwd        string        `json:"cwd"`
	McpServers []interface{} `json:"mcpServers"`
}

type newSessionResult struct {
	SessionID string `json:"sessionId"`
}

type promptParams struct {
	SessionID string        `json:"sessionId"`
	Prompt    []promptEntry `json:"prompt"`
}

type promptEntry struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`     // base64-encoded image data (for type=image)
	MimeType string `json:"mimeType,omitempty"` // e.g. "image/jpeg" (for type=image)
}

type promptResult struct {
	StopReason string `json:"stopReason"`
}

type sessionUpdateParams struct {
	SessionID string        `json:"sessionId"`
	Update    sessionUpdate `json:"update"`
}

type sessionUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content,omitempty"`
	// For agent_message_chunk
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}

type permissionRequestParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  json.RawMessage    `json:"toolCall"`
	Options   []permissionOption `json:"options"`
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// Codex app-server protocol constants and types.
const (
	protocolLegacyACP           = "legacy_acp"
	protocolCodexAppServer      = "codex_app_server"
	SharedReadOnlyProfile       = "weclaw-read-only"
	SharedWorkspaceWriteProfile = "weclaw-workspace-write"
)

type codexUserInput struct {
	Type         string        `json:"type"`
	Text         string        `json:"text,omitempty"`
	TextElements []interface{} `json:"text_elements,omitempty"`
	URL          string        `json:"url,omitempty"`
	Detail       string        `json:"detail,omitempty"`
}

type codexTurnEvent struct {
	Kind  string
	Delta string
	Text  string
}

func detectACPProtocol(command string, args []string) string {
	base := strings.ToLower(filepath.Base(command))
	// codex-acp is a standard ACP wrapper, NOT codex app-server
	// Only `codex app-server` uses the codex-native protocol
	if base == "codex" || base == "codex.exe" {
		for _, arg := range args {
			if arg == "app-server" {
				return protocolCodexAppServer
			}
		}
	}
	return protocolLegacyACP
}

// NewACPAgent creates a new ACP agent.
func NewACPAgent(cfg ACPAgentConfig) *ACPAgent {
	if cfg.Command == "" {
		cfg.Command = "claude-agent-acp"
	}
	if cfg.Cwd == "" {
		cfg.Cwd = defaultWorkspace()
	}
	protocol := detectACPProtocol(cfg.Command, cfg.Args)
	return &ACPAgent{
		command:              cfg.Command,
		args:                 cfg.Args,
		model:                cfg.Model,
		modelReasoningEffort: cfg.ModelReasoningEffort,
		systemPrompt:         cfg.SystemPrompt,
		cwd:                  cfg.Cwd,
		env:                  cfg.Env,
		protocol:             protocol,
		restrictToWorkspace:  cfg.RestrictToWorkspace,
		sessions:             make(map[string]string),
		sessionOwners:        make(map[string]string),
		threads:              make(map[string]string),
		policies:             make(map[string]ConversationPolicy),
		personas:             make(map[string]PersonaOverride),
		pending:              make(map[int64]chan *rpcResponse),
		notifyCh:             make(map[string]chan *sessionUpdate),
		turnCh:               make(map[string]chan *codexTurnEvent),
	}
}

// Start launches the claude-agent-acp subprocess and initializes the connection.
func (a *ACPAgent) Start(ctx context.Context) error {
	if a.restrictToWorkspace && a.protocol != protocolCodexAppServer {
		return fmt.Errorf("workspace permission profiles require codex app-server")
	}
	if a.restrictToWorkspace && !filepath.IsAbs(a.env["CODEX_HOME"]) {
		return fmt.Errorf("shared Codex requires an explicit absolute CODEX_HOME")
	}
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return nil
	}

	a.cmd = exec.CommandContext(ctx, a.command, a.args...)
	a.cmd.Dir = a.cwd
	if len(a.env) > 0 {
		base := os.Environ()
		if a.restrictToWorkspace {
			base = sharedCodexParentEnv(base)
		}
		cmdEnv, err := mergeEnv(base, a.env)
		if err != nil {
			a.mu.Unlock()
			return fmt.Errorf("build acp env: %w", err)
		}
		a.cmd.Env = cmdEnv
	}
	// Capture stderr for debugging and error reporting
	a.stderr = &acpStderrWriter{prefix: "[acp-stderr]"}
	a.cmd.Stderr = a.stderr

	var err error
	a.stdin, err = a.cmd.StdinPipe()
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("create stdin pipe: %w", err)
	}

	stdout, err := a.cmd.StdoutPipe()
	if err != nil {
		a.mu.Unlock()
		return fmt.Errorf("create stdout pipe: %w", err)
	}

	if err := a.cmd.Start(); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("start acp agent %s: %w", a.command, err)
	}

	pid := a.cmd.Process.Pid
	log.Printf("[acp] started subprocess (command=%s, pid=%d)", a.command, pid)

	a.scanner = bufio.NewScanner(stdout)
	a.scanner.Buffer(make([]byte, 0, 4*1024*1024), 4*1024*1024) // 4MB
	a.started = true

	// Start reading loop
	go a.readLoop()

	// Release lock before calling initialize — call() needs a.mu to write to stdin
	a.mu.Unlock()

	// Initialize handshake with timeout
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	log.Printf("[acp] sending initialize handshake (pid=%d, protocol=%s)...", pid, a.protocol)
	var result json.RawMessage
	if a.protocol == protocolCodexAppServer {
		params := map[string]interface{}{
			"clientInfo": map[string]string{"name": "weclaw", "version": "0.3.0"},
		}
		if a.restrictToWorkspace {
			params["capabilities"] = map[string]bool{"experimentalApi": true}
		}
		result, err = a.rpc(initCtx, "initialize", params)
		if err == nil {
			// codex app-server expects an "initialized" notification after initialize response
			err = a.notify("initialized", nil)
		}
	} else {
		result, err = a.rpc(initCtx, "initialize", initParams{
			ProtocolVersion: 1,
			ClientCapabilities: clientCapabilities{
				FS: &fsCapabilities{ReadTextFile: true, WriteTextFile: true},
			},
		})
	}
	if err != nil {
		a.mu.Lock()
		a.started = false
		a.mu.Unlock()
		a.stdin.Close()
		a.cmd.Process.Kill()
		a.cmd.Wait()
		// Use stderr detail if available (e.g. "connect ECONNREFUSED")
		if detail := a.stderr.LastError(); detail != "" {
			return fmt.Errorf("agent startup failed: %s", detail)
		}
		// Provide a helpful hint when the binary looks like a Claude CLI that doesn't support ACP
		base := strings.ToLower(filepath.Base(a.command))
		if base == "claude" || base == "claude.exe" {
			return fmt.Errorf("agent startup failed (pid=%d): %w\n\nHint: the 'claude' CLI does not support ACP protocol directly.\nSet type to \"cli\" in your config, or install claude-agent-acp and set command to \"claude-agent-acp\".", pid, err)
		}
		return fmt.Errorf("agent startup failed (pid=%d): %w", pid, err)
	}

	log.Printf("[acp] initialized (pid=%d): %s", pid, string(result))
	return nil
}

// The shared app-server uses its own HOME and credentials. Inherit only
// the host settings needed to find its tools, format text and reach its proxy.
func sharedCodexParentEnv(base []string) []string {
	var allowed []string
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH", "TMPDIR", "LANG", "LANGUAGE", "LC_ALL", "LC_COLLATE", "LC_CTYPE",
			"LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
			"http_proxy", "https_proxy", "no_proxy", "all_proxy":
			allowed = append(allowed, entry)
		}
	}
	return allowed
}

// Stop terminates the subprocess.
func (a *ACPAgent) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.started {
		return
	}
	a.stdin.Close()
	a.cmd.Process.Kill()
	a.cmd.Wait()
	a.started = false
}

// SetCwd changes the working directory for subsequent sessions.
func (a *ACPAgent) SetCwd(cwd string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cwd = cwd
}

// codexHome returns the CODEX_HOME directory this agent instance actually
// runs with: the env override if the agent config set one (e.g.
// codex-shared's isolated home, which already IS the CODEX_HOME dir),
// otherwise the owner's real codex instance at "<OS home>/.codex" (owner's
// codex-cli has no CODEX_HOME override and falls back to that default).
func (a *ACPAgent) codexHome() string {
	if home := a.env["CODEX_HOME"]; home != "" {
		return home
	}
	if a.restrictToWorkspace {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// GeneratedImagesDir returns only the active conversation thread's image directory.
func (a *ACPAgent) GeneratedImagesDir(conversationID string) string {
	a.mu.Lock()
	threadID := a.threads[conversationID]
	a.mu.Unlock()
	return codexThreadImagesDir(a.codexHome(), threadID)
}

// SetConversationPolicy records the sandbox tier for one conversationID.
// codex ties sandbox/cwd to a thread at creation time, so a policy change
// invalidates the cached thread/session for that conversation to force a
// rebuild with the new settings on the next turn.
func (a *ACPAgent) SetConversationPolicy(conversationID string, policy ConversationPolicy) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if old, ok := a.policies[conversationID]; ok && policiesEqual(old, policy) {
		return
	}
	a.policies[conversationID] = policy
	delete(a.threads, conversationID)
	if oldSessionID, ok := a.sessions[conversationID]; ok {
		delete(a.sessionOwners, oldSessionID)
	}
	delete(a.sessions, conversationID)
}

// SetPersonaOverride records the persona override for one conversationID.
// Like SetConversationPolicy, codex ties baseInstructions to a thread at
// creation time, so a change invalidates the cached thread/session for that
// conversation to force a rebuild with the new baseInstructions on the next
// turn — persona rebinds take effect on the very next message, not just on
// a brand-new conversation.
func (a *ACPAgent) SetPersonaOverride(conversationID string, override PersonaOverride) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if old, ok := a.personas[conversationID]; ok && old == override {
		return
	}
	a.personas[conversationID] = override
	delete(a.threads, conversationID)
	if oldSessionID, ok := a.sessions[conversationID]; ok {
		delete(a.sessionOwners, oldSessionID)
	}
	delete(a.sessions, conversationID)
}

// SetModelConfig updates the model tier and reasoning effort this agent
// uses for future conversations (e.g. codex-shared's non-owner model tier,
// changed live from the 18022 admin panel). Unlike SetPersonaOverride/
// SetConversationPolicy, which invalidate a single conversationID, this
// invalidates every cached thread/session: codex binds a thread's model at
// thread/start time, and the change affects all future turns, not just one
// conversation. Already-in-flight turns are unaffected; every conversation
// picks up the new model on its next turn, when it re-does thread/start.
func (a *ACPAgent) SetModelConfig(model, reasoningEffort string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.model == model && a.modelReasoningEffort == reasoningEffort {
		return
	}
	a.model = model
	a.modelReasoningEffort = reasoningEffort
	a.threads = make(map[string]string)
	a.sessions = make(map[string]string)
	a.sessionOwners = make(map[string]string)
}

// effectivePolicy returns the policy for conversationID, defaulting to the
// most restrictive tier (fail-closed) if none was ever set. Callers must
// hold a.mu.
func (a *ACPAgent) effectivePolicyLocked(conversationID string) ConversationPolicy {
	if p, ok := a.policies[conversationID]; ok {
		return p
	}
	return ConversationPolicy{Level: SandboxReadOnly, Cwd: a.cwd}
}

func policiesEqual(a, b ConversationPolicy) bool {
	if a.Level != b.Level || a.Cwd != b.Cwd || len(a.WritableRoots) != len(b.WritableRoots) {
		return false
	}
	for i := range a.WritableRoots {
		if a.WritableRoots[i] != b.WritableRoots[i] {
			return false
		}
	}
	return true
}

// codexSandboxParams maps a ConversationPolicy to codex app-server's
// thread/start "sandbox" (string enum) and turn/start "sandboxPolicy"
// (object) shapes, plus the cwd to use.
func codexSandboxParams(policy ConversationPolicy, agentCwd string) (sandboxMode string, sandboxPolicy map[string]interface{}, cwd string) {
	cwd = policy.Cwd
	if cwd == "" {
		cwd = agentCwd
	}
	switch policy.Level {
	case SandboxFullAccess:
		return "danger-full-access", map[string]interface{}{"type": "dangerFullAccess"}, cwd
	case SandboxWorkspaceWrite:
		return "workspace-write", map[string]interface{}{
			"type":          "workspaceWrite",
			"writableRoots": policy.WritableRoots,
		}, cwd
	default:
		return "read-only", map[string]interface{}{"type": "readOnly"}, cwd
	}
}

// ResetSession clears the existing session for the given conversationID and
// immediately creates a new one, returning the new session ID.
func (a *ACPAgent) ResetSession(ctx context.Context, conversationID string) (string, error) {
	if a.restrictToWorkspace && a.protocol != protocolCodexAppServer {
		return "", fmt.Errorf("workspace permission profiles require codex app-server")
	}
	if a.protocol == protocolCodexAppServer {
		a.mu.Lock()
		delete(a.threads, conversationID)
		a.mu.Unlock()
		log.Printf("[acp] thread reset (conversation=%s), creating new thread", conversationID)

		threadID, _, err := a.getOrCreateThread(ctx, conversationID)
		if err != nil {
			return "", fmt.Errorf("create new thread: %w", err)
		}
		return threadID, nil
	}

	a.mu.Lock()
	if oldSessionID, ok := a.sessions[conversationID]; ok {
		delete(a.sessionOwners, oldSessionID)
	}
	delete(a.sessions, conversationID)
	a.mu.Unlock()
	log.Printf("[acp] session reset (conversation=%s), creating new session", conversationID)

	sessionID, _, err := a.getOrCreateSession(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("create new session: %w", err)
	}
	return sessionID, nil
}

// Chat sends a message and returns the full response.
func (a *ACPAgent) Chat(ctx context.Context, conversationID string, message string) (string, error) {
	if !a.started {
		if err := a.Start(ctx); err != nil {
			return "", err
		}
	}

	// Route to codex app-server protocol if applicable
	if a.protocol == protocolCodexAppServer {
		return a.chatCodexAppServer(ctx, conversationID, message)
	}

	// Get or create session
	sessionID, isNew, err := a.getOrCreateSession(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("session error: %w", err)
	}

	pid := a.cmd.Process.Pid
	if isNew {
		log.Printf("[acp] new session created (pid=%d, session=%s, conversation=%s)", pid, sessionID, conversationID)
	} else {
		log.Printf("[acp] reusing session (pid=%d, session=%s, conversation=%s)", pid, sessionID, conversationID)
	}

	// Register notification channel for this session
	notifyCh := make(chan *sessionUpdate, 256)
	a.notifyMu.Lock()
	a.notifyCh[sessionID] = notifyCh
	a.notifyMu.Unlock()

	defer func() {
		a.notifyMu.Lock()
		delete(a.notifyCh, sessionID)
		a.notifyMu.Unlock()
	}()

	// Send prompt (this blocks until the prompt completes)
	type promptDoneMsg struct {
		result json.RawMessage
		err    error
	}
	promptDone := make(chan promptDoneMsg, 1)
	go func() {
		result, err := a.rpc(ctx, "session/prompt", promptParams{
			SessionID: sessionID,
			Prompt:    []promptEntry{{Type: "text", Text: message}},
		})
		if result != nil {
			log.Printf("[acp] prompt result (session=%s): %s", sessionID, string(result))
		}
		promptDone <- promptDoneMsg{result: result, err: err}
	}()

	// Collect text chunks from notifications
	var textParts []string

	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case update := <-notifyCh:
			if update.SessionUpdate == "agent_message_chunk" {
				text := extractChunkText(update)
				if text != "" {
					textParts = append(textParts, text)
				}
			}
		case done := <-promptDone:
			// Drain remaining notifications
			for {
				select {
				case update := <-notifyCh:
					if update.SessionUpdate == "agent_message_chunk" {
						text := extractChunkText(update)
						if text != "" {
							textParts = append(textParts, text)
						}
					}
				default:
					goto drained
				}
			}
		drained:
			if done.err != nil {
				return "", fmt.Errorf("prompt error: %w", done.err)
			}
			result := strings.TrimSpace(strings.Join(textParts, ""))
			if result == "" {
				// Try extracting from prompt result (some agents return content here)
				result = extractPromptResultText(done.result)
			}
			if result == "" {
				return "", fmt.Errorf("agent returned empty response")
			}
			return result, nil
		}
	}
}

// buildPrompt constructs prompt entries from text and optional image.
func (a *ACPAgent) buildPrompt(message string, image *ImageInput) []promptEntry {
	if image == nil {
		return a.buildPromptWithImages(message, nil)
	}
	return a.buildPromptWithImages(message, []*ImageInput{image})
}

func (a *ACPAgent) buildPromptWithImages(message string, images []*ImageInput) []promptEntry {
	var entries []promptEntry
	for _, image := range images {
		if image == nil || len(image.Data) == 0 {
			continue
		}
		entries = append(entries, promptEntry{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(image.Data),
			MimeType: image.MimeType,
		})
	}
	if message != "" {
		entries = append(entries, promptEntry{Type: "text", Text: message})
	}
	return entries
}

// ChatWithImage sends a message with an image to the agent.
func (a *ACPAgent) ChatWithImage(ctx context.Context, conversationID string, message string, image *ImageInput) (string, error) {
	if image == nil || len(image.Data) == 0 {
		return a.ChatWithImages(ctx, conversationID, message, nil)
	}
	return a.ChatWithImages(ctx, conversationID, message, []*ImageInput{image})
}

// ChatWithImages sends a message with one or more images to the agent.
func (a *ACPAgent) ChatWithImages(ctx context.Context, conversationID string, message string, images []*ImageInput) (string, error) {
	if !a.started {
		if err := a.Start(ctx); err != nil {
			return "", err
		}
	}

	var validImages []*ImageInput
	for _, img := range images {
		if img != nil && len(img.Data) > 0 {
			validImages = append(validImages, img)
		}
	}

	if a.protocol == protocolCodexAppServer {
		if len(validImages) == 0 {
			return a.chatCodexAppServer(ctx, conversationID, message)
		}
		inputs := make([]codexUserInput, 0, len(validImages)+1)
		for _, img := range validImages {
			imageURL := fmt.Sprintf("data:%s;base64,%s", img.MimeType, base64.StdEncoding.EncodeToString(img.Data))
			inputs = append(inputs, codexUserInput{
				Type:   "image",
				URL:    imageURL,
				Detail: "high",
			})
		}
		if message != "" {
			inputs = append(inputs, codexUserInput{
				Type:         "text",
				Text:         message,
				TextElements: []interface{}{},
			})
		}
		return a.chatCodexAppServerWithInput(ctx, conversationID, inputs)
	}

	sessionID, isNew, err := a.getOrCreateSession(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("session error: %w", err)
	}

	pid := a.cmd.Process.Pid
	if isNew {
		log.Printf("[acp] new session created (pid=%d, session=%s, conversation=%s)", pid, sessionID, conversationID)
	} else {
		log.Printf("[acp] reusing session (pid=%d, session=%s, conversation=%s)", pid, sessionID, conversationID)
	}

	notifyCh := make(chan *sessionUpdate, 256)
	a.notifyMu.Lock()
	a.notifyCh[sessionID] = notifyCh
	a.notifyMu.Unlock()
	defer func() {
		a.notifyMu.Lock()
		delete(a.notifyCh, sessionID)
		a.notifyMu.Unlock()
	}()

	prompt := a.buildPromptWithImages(message, validImages)

	type promptDoneMsg struct {
		result json.RawMessage
		err    error
	}
	promptDone := make(chan promptDoneMsg, 1)
	go func() {
		result, err := a.rpc(ctx, "session/prompt", promptParams{
			SessionID: sessionID,
			Prompt:    prompt,
		})
		if result != nil {
			log.Printf("[acp] prompt result (session=%s): %s", sessionID, string(result))
		}
		promptDone <- promptDoneMsg{result: result, err: err}
	}()

	var textParts []string
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case update := <-notifyCh:
			if update.SessionUpdate == "agent_message_chunk" {
				text := extractChunkText(update)
				if text != "" {
					textParts = append(textParts, text)
				}
			}
		case done := <-promptDone:
			for {
				select {
				case update := <-notifyCh:
					if update.SessionUpdate == "agent_message_chunk" {
						text := extractChunkText(update)
						if text != "" {
							textParts = append(textParts, text)
						}
					}
				default:
					goto drained2
				}
			}
		drained2:
			if done.err != nil {
				return "", fmt.Errorf("prompt error: %w", done.err)
			}
			result := strings.TrimSpace(strings.Join(textParts, ""))
			if result == "" {
				result = extractPromptResultText(done.result)
			}
			if result == "" {
				return "", fmt.Errorf("agent returned empty response")
			}
			return result, nil
		}
	}
}

func (a *ACPAgent) getOrCreateSession(ctx context.Context, conversationID string) (string, bool, error) {
	a.mu.Lock()
	sid, exists := a.sessions[conversationID]
	a.mu.Unlock()

	if exists {
		return sid, false, nil
	}

	a.mu.Lock()
	policy := a.effectivePolicyLocked(conversationID)
	agentCwd := a.cwd
	a.mu.Unlock()
	cwd := policy.Cwd
	if cwd == "" {
		cwd = agentCwd
	}

	result, err := a.rpc(ctx, "session/new", newSessionParams{
		Cwd:        cwd,
		McpServers: []interface{}{},
	})
	if err != nil {
		return "", false, err
	}

	var sessionResult newSessionResult
	if err := json.Unmarshal(result, &sessionResult); err != nil {
		return "", false, fmt.Errorf("parse session result: %w", err)
	}

	a.mu.Lock()
	a.sessions[conversationID] = sessionResult.SessionID
	a.sessionOwners[sessionResult.SessionID] = conversationID
	a.mu.Unlock()

	return sessionResult.SessionID, true, nil
}

// --- Codex app-server protocol ---

// codexStartParamsLocked builds the common thread/start and turn/start fields.
// Shared agents must have an explicit conversation workspace, including on cached turns.
func (a *ACPAgent) codexStartParamsLocked(conversationID string, turn bool) (map[string]interface{}, error) {
	params := map[string]interface{}{"approvalPolicy": "never"}
	if a.model != "" {
		params["model"] = a.model
	}
	if a.restrictToWorkspace {
		policy := a.policies[conversationID]
		dir, err := sharedCodexWorkspace(policy.Cwd)
		if err != nil {
			return nil, err
		}
		switch policy.Level {
		case SandboxReadOnly:
			params["permissions"] = SharedReadOnlyProfile
		case SandboxWorkspaceWrite:
			params["permissions"] = SharedWorkspaceWriteProfile
		default:
			return nil, fmt.Errorf("unsupported shared Codex permission level %q", policy.Level)
		}
		params["cwd"] = dir
		params["runtimeWorkspaceRoots"] = []string{dir}
		return params, nil
	}

	mode, sandboxPolicy, cwd := codexSandboxParams(a.effectivePolicyLocked(conversationID), a.cwd)
	params["cwd"] = cwd
	if turn {
		params["sandboxPolicy"] = sandboxPolicy
	} else {
		params["sandbox"] = mode
	}
	return params, nil
}

func sharedCodexWorkspace(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Dir(dir) == dir {
		return "", fmt.Errorf("shared Codex requires an absolute conversation workspace")
	}
	for _, path := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(path)
		if err != nil {
			return "", fmt.Errorf("inspect shared Codex workspace: %w", err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("shared Codex workspace and its parent must be directories, not links")
		}
	}
	return filepath.EvalSymlinks(dir)
}

func (a *ACPAgent) getOrCreateThread(ctx context.Context, conversationID string) (string, bool, error) {
	a.mu.Lock()
	if tid, exists := a.threads[conversationID]; exists {
		a.mu.Unlock()
		return tid, false, nil
	}
	params, err := a.codexStartParamsLocked(conversationID, false)
	if err != nil {
		a.mu.Unlock()
		return "", false, err
	}
	policy := a.policies[conversationID]
	override := a.personas[conversationID]
	model, effort := a.model, a.modelReasoningEffort
	a.mu.Unlock()
	if effort != "" {
		params["config"] = map[string]interface{}{"model_reasoning_effort": effort}
	}
	if override.SystemPrompt != "" {
		params["baseInstructions"] = override.SystemPrompt
	}
	result, err := a.rpc(ctx, "thread/start", params)
	if err != nil {
		return "", false, err
	}

	var threadResult struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(result, &threadResult); err != nil {
		return "", false, fmt.Errorf("parse thread/start result: %w", err)
	}
	if threadResult.Thread.ID == "" {
		return "", false, fmt.Errorf("thread/start returned empty thread id")
	}
	if a.restrictToWorkspace {
		if err := confirmSharedCodexThread(result, params); err != nil {
			return "", false, err
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.restrictToWorkspace && (!policiesEqual(policy, a.policies[conversationID]) ||
		override != a.personas[conversationID] || model != a.model || effort != a.modelReasoningEffort) {
		return "", false, fmt.Errorf("shared Codex conversation settings changed while starting thread")
	}
	a.threads[conversationID] = threadResult.Thread.ID

	return threadResult.Thread.ID, true, nil
}

func confirmSharedCodexThread(result json.RawMessage, requested map[string]interface{}) error {
	var actual struct {
		ActivePermissionProfile struct {
			ID string `json:"id"`
		} `json:"activePermissionProfile"`
		ApprovalPolicy        string   `json:"approvalPolicy"`
		Cwd                   string   `json:"cwd"`
		RuntimeWorkspaceRoots []string `json:"runtimeWorkspaceRoots"`
	}
	if err := json.Unmarshal(result, &actual); err != nil {
		return fmt.Errorf("parse thread/start permissions: %w", err)
	}
	if actual.ActivePermissionProfile.ID != requested["permissions"] || actual.ApprovalPolicy != "never" ||
		actual.Cwd != requested["cwd"] || len(actual.RuntimeWorkspaceRoots) != 1 || actual.RuntimeWorkspaceRoots[0] != actual.Cwd {
		return fmt.Errorf("thread/start did not confirm the shared Codex permission profile, workspace and approval policy")
	}
	return nil
}

func (a *ACPAgent) chatCodexAppServer(ctx context.Context, conversationID string, message string) (string, error) {
	return a.chatCodexAppServerWithInput(ctx, conversationID, []codexUserInput{{
		Type:         "text",
		Text:         message,
		TextElements: []interface{}{},
	}})
}

func (a *ACPAgent) chatCodexAppServerWithInput(ctx context.Context, conversationID string, input []codexUserInput) (string, error) {
	threadID, isNew, err := a.getOrCreateThread(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("thread error: %w", err)
	}

	pid := 0
	a.mu.Lock()
	if a.cmd != nil && a.cmd.Process != nil {
		pid = a.cmd.Process.Pid
	}
	a.mu.Unlock()

	if isNew {
		log.Printf("[acp] new thread created (pid=%d, thread=%s, conversation=%s)", pid, threadID, conversationID)
	} else {
		log.Printf("[acp] reusing thread (pid=%d, thread=%s, conversation=%s)", pid, threadID, conversationID)
	}
	existingGeneratedImages := snapshotCodexGeneratedImages(a.codexHome(), threadID)

	// Register turn event channel
	turnCh := make(chan *codexTurnEvent, 256)
	a.notifyMu.Lock()
	a.turnCh[threadID] = turnCh
	a.notifyMu.Unlock()

	defer func() {
		a.notifyMu.Lock()
		delete(a.turnCh, threadID)
		a.notifyMu.Unlock()
	}()

	a.mu.Lock()
	if a.restrictToWorkspace && a.threads[conversationID] != threadID {
		a.mu.Unlock()
		return "", fmt.Errorf("shared Codex conversation settings changed before starting turn")
	}
	params, err := a.codexStartParamsLocked(conversationID, true)
	a.mu.Unlock()
	if err != nil {
		return "", err
	}
	params["threadId"] = threadID
	params["input"] = input

	// Start turn (call returns quickly with turn info, actual content comes via events)
	go func() {
		_, err := a.rpc(ctx, "turn/start", params)
		if err != nil {
			// If call itself fails, signal via turn channel
			turnCh <- &codexTurnEvent{Kind: "error", Text: err.Error()}
		}
	}()

	// Collect text from events until turn/completed
	var textParts []string
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case evt := <-turnCh:
			if evt.Kind == "error" {
				return "", fmt.Errorf("turn error: %s", evt.Text)
			}
			if evt.Delta != "" {
				textParts = append(textParts, evt.Delta)
			}
			if evt.Text != "" {
				textParts = append(textParts, evt.Text)
			}
			if evt.Kind == "completed" {
				result := strings.TrimSpace(strings.Join(textParts, ""))
				result = appendNewCodexGeneratedImages(result, a.codexHome(), threadID, existingGeneratedImages)
				if result == "" {
					return "", fmt.Errorf("agent returned empty response")
				}
				return result, nil
			}
		}
	}
}

func snapshotCodexGeneratedImages(home, threadID string) map[string]struct{} {
	paths := codexGeneratedImagePaths(home, threadID)
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		seen[path] = struct{}{}
	}
	return seen
}

func appendNewCodexGeneratedImages(reply, home, threadID string, existing map[string]struct{}) string {
	var newPaths []string
	for _, path := range codexGeneratedImagePaths(home, threadID) {
		if _, ok := existing[path]; ok {
			continue
		}
		newPaths = append(newPaths, path)
	}
	if len(newPaths) == 0 {
		return reply
	}
	if strings.TrimSpace(reply) == "" {
		return strings.Join(newPaths, "\n")
	}
	return strings.TrimSpace(reply) + "\n" + strings.Join(newPaths, "\n")
}

func codexGeneratedImagePaths(home, threadID string) []string {
	root := codexThreadImagesDir(home, threadID)
	if root == "" {
		return nil
	}
	var paths []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if isCodexGeneratedImagePath(path) {
			paths = append(paths, path)
		}
		return nil
	}); err != nil {
		return nil
	}
	sort.Strings(paths)
	return paths
}

func codexThreadImagesDir(home, threadID string) string {
	if !filepath.IsAbs(home) || !filepath.IsLocal(threadID) || threadID == "." ||
		filepath.Base(threadID) != threadID || strings.ContainsAny(threadID, "\\\x00") {
		return ""
	}
	return filepath.Join(home, "generated_images", threadID)
}

func isCodexGeneratedImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func (a *ACPAgent) rpc(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	if a.rpcCall != nil {
		return a.rpcCall(ctx, method, params)
	}
	return a.call(ctx, method, params)
}

// notify sends a JSON-RPC notification (no id, no response expected).
func (a *ACPAgent) notify(method string, params interface{}) error {
	msg := struct {
		JSONRPC string      `json:"jsonrpc"`
		Method  string      `json:"method"`
		Params  interface{} `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal notification: %w", err)
	}

	a.mu.Lock()
	_, err = fmt.Fprintf(a.stdin, "%s\n", data)
	a.mu.Unlock()
	return err
}

// call sends a JSON-RPC request and waits for the response.
func (a *ACPAgent) call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	id := a.nextID.Add(1)

	ch := make(chan *rpcResponse, 1)
	a.pendingMu.Lock()
	a.pending[id] = ch
	a.pendingMu.Unlock()

	defer func() {
		a.pendingMu.Lock()
		delete(a.pending, id)
		a.pendingMu.Unlock()
	}()

	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	a.mu.Lock()
	_, err = fmt.Fprintf(a.stdin, "%s\n", data)
	a.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("write to stdin: %w", err)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case resp := <-ch:
		if resp.Error != nil {
			msg := resp.Error.Message
			// Enrich with stderr context if available
			if a.stderr != nil {
				if detail := a.stderr.LastError(); detail != "" {
					msg = detail
				}
			}
			return nil, fmt.Errorf("agent error: %s", msg)
		}
		return resp.Result, nil
	}
}

// readLoop reads NDJSON lines from stdout and dispatches to pending requests or notification channels.
func (a *ACPAgent) readLoop() {
	for a.scanner.Scan() {
		line := a.scanner.Text()
		if line == "" {
			continue
		}

		var msg rpcResponse
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			log.Printf("[acp] failed to parse message: %v", err)
			continue
		}

		// Response to a request we made (has id, no method)
		if msg.ID != nil && msg.Method == "" {
			a.pendingMu.Lock()
			ch, ok := a.pending[*msg.ID]
			a.pendingMu.Unlock()
			if ok {
				ch <- &msg
			}
			continue
		}

		// Request from agent or notification
		switch msg.Method {
		case "session/update":
			a.handleSessionUpdate(msg.Params)

		case "session/request_permission":
			// Auto-allow all permissions
			a.handlePermissionRequest(line)

		// Codex app-server events (multiple protocol versions)
		case "codex/event/agent_message_delta":
			a.handleCodexDelta(msg.Params)
		case "item/agentMessage/delta":
			a.handleCodexItemDelta(msg.Params)
		case "item/started":
			a.handleCodexItemStarted(msg.Params)
		case "turn/started", "turn/completed":
			a.handleCodexTurnEvent(msg.Method, msg.Params)
		case "codex/event/agent_message", "codex/event/task_complete",
			"codex/event/item_completed", "codex/event/token_count",
			"item/completed", "thread/tokenUsage/updated",
			"account/rateLimits/updated", "thread/status/changed":
			// Known events we don't need to act on
		case "turn/approval/request":
			a.handlePermissionRequest(line)

		default:
			if msg.Method != "" {
				log.Printf("[acp] unhandled method: %s (raw: %.200s)", msg.Method, line)
			}
		}
	}

	if err := a.scanner.Err(); err != nil {
		log.Printf("[acp] read loop error: %v", err)
	}
	log.Println("[acp] read loop ended")
}

func (a *ACPAgent) handleSessionUpdate(params json.RawMessage) {
	var p sessionUpdateParams
	if err := json.Unmarshal(params, &p); err != nil {
		log.Printf("[acp] failed to parse session/update: %v (raw: %s)", err, string(params))
		return
	}

	// Only log non-streaming events (skip chunks to reduce noise)
	switch p.Update.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		// skip — too noisy
	default:
		log.Printf("[acp] session/update (session=%s, type=%s)", p.SessionID, p.Update.SessionUpdate)
	}

	a.notifyMu.Lock()
	ch, ok := a.notifyCh[p.SessionID]
	a.notifyMu.Unlock()

	if ok {
		select {
		case ch <- &p.Update:
		default:
			log.Printf("[acp] notification channel full, dropping update (session=%s)", p.SessionID)
		}
	}
}

func (a *ACPAgent) handleCodexDelta(params json.RawMessage) {
	var p struct {
		Msg struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		} `json:"msg"`
		ConversationID string `json:"conversationId"`
		ThreadID       string `json:"threadId"` // some versions use threadId
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}

	// Try conversationId first (codex uses this), fallback to threadId
	key := p.ConversationID
	if key == "" {
		key = p.ThreadID
	}

	delta := p.Msg.Delta
	if delta == "" {
		return
	}

	a.dispatchToTurnCh(key, &codexTurnEvent{Delta: delta})
}

// handleCodexItemDelta handles "item/agentMessage/delta" events.
// These contain incremental text deltas for the agent's response.
func (a *ACPAgent) handleCodexItemDelta(params json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		ItemID   string `json:"itemId"`
		Delta    string `json:"delta"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}

	if p.Delta == "" {
		return
	}

	a.dispatchToTurnCh(p.ThreadID, &codexTurnEvent{Delta: p.Delta})
}

// handleCodexItemStarted handles "item/started" events.
// When type=agentMessage, extracts text from content array.
func (a *ACPAgent) handleCodexItemStarted(params json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"item"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}

	if p.Item.Type != "agentMessage" {
		return
	}

	for _, c := range p.Item.Content {
		if c.Type == "text" && c.Text != "" {
			a.dispatchToTurnCh(p.ThreadID, &codexTurnEvent{Text: c.Text})
		}
	}
}

// handleCodexTurnEvent handles "turn/started" and "turn/completed" notifications.
func (a *ACPAgent) handleCodexTurnEvent(method string, params json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}

	if method == "turn/completed" {
		a.dispatchToTurnCh(p.ThreadID, &codexTurnEvent{Kind: "completed"})
	}
}

// dispatchToTurnCh sends an event to the turn channel for a thread.
func (a *ACPAgent) dispatchToTurnCh(threadID string, evt *codexTurnEvent) {
	a.notifyMu.Lock()
	ch, ok := a.turnCh[threadID]
	if !ok && !a.restrictToWorkspace {
		// Preserve the legacy fallback only for agents outside the shared workspace boundary.
		for _, c := range a.turnCh {
			ch = c
			ok = true
			break
		}
	}
	a.notifyMu.Unlock()

	if ok {
		select {
		case ch <- evt:
		default:
		}
	}
}

// handlePermissionRequest answers a legacy-ACP "session/request_permission"
// call (claude-agent-acp, cursor). Unlike codex app-server, this protocol has
// no per-turn sandbox: the only enforcement available is deciding allow vs.
// reject here, based on which conversation's policy owns the session. Owners
// (full_access) are auto-allowed exactly as before; everyone else is denied.
func (a *ACPAgent) handlePermissionRequest(raw string) {
	var req struct {
		ID     json.RawMessage         `json:"id"`
		Params permissionRequestParams `json:"params"`
	}
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		log.Printf("[acp] failed to parse permission request: %v", err)
		return
	}

	a.mu.Lock()
	conversationID := a.sessionOwners[req.Params.SessionID]
	policy := a.effectivePolicyLocked(conversationID)
	a.mu.Unlock()
	allow := policy.Level == SandboxFullAccess

	optionID := selectPermissionOption(req.Params.Options, allow)
	if optionID == "" {
		log.Printf("[acp] permission request had no usable options (session=%s)", req.Params.SessionID)
		return
	}

	// Send response
	resp := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result": map[string]interface{}{
			"outcome": map[string]interface{}{
				"outcome":  "selected",
				"optionId": optionID,
			},
		},
	}

	data, err := json.Marshal(resp)
	if err != nil {
		log.Printf("[acp] failed to marshal permission response: %v", err)
		return
	}

	a.mu.Lock()
	fmt.Fprintf(a.stdin, "%s\n", data)
	a.mu.Unlock()

	verdict := "denied"
	if allow {
		verdict = "allowed"
	}
	log.Printf("[acp] permission request %s (conversation=%s, session=%s)", verdict, conversationID, req.Params.SessionID)
}

// selectPermissionOption picks the option ID matching the desired decision.
// ACP's PermissionOptionKind enum is allow_once/allow_always/reject_once/
// reject_always; prefer the "_once" variant so we never silently grant a
// standing "always allow" for the rest of the session. Falls back to any
// option of the right family, then to the first option offered, so we always
// answer rather than leave the agent's tool call hanging.
func selectPermissionOption(options []permissionOption, allow bool) string {
	wantOnce := "reject_once"
	wantPrefix := "reject"
	if allow {
		wantOnce = "allow_once"
		wantPrefix = "allow"
	}
	for _, opt := range options {
		if opt.Kind == wantOnce {
			return opt.OptionID
		}
	}
	for _, opt := range options {
		if strings.HasPrefix(opt.Kind, wantPrefix) {
			return opt.OptionID
		}
	}
	if len(options) > 0 {
		return options[0].OptionID
	}
	return ""
}

// Info returns metadata about this agent.
func (a *ACPAgent) Info() AgentInfo {
	info := AgentInfo{
		Name:    a.command,
		Type:    "acp",
		Model:   a.model,
		Command: a.command,
	}
	a.mu.Lock()
	if a.cmd != nil && a.cmd.Process != nil {
		info.PID = a.cmd.Process.Pid
	}
	a.mu.Unlock()
	return info
}

func extractChunkText(update *sessionUpdate) string {
	// The content field in agent_message_chunk can be a text content block
	if update.Text != "" {
		return update.Text
	}

	// Try to extract from content JSON
	if update.Content != nil {
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(update.Content, &content); err == nil && content.Text != "" {
			return content.Text
		}
	}

	return ""
}

// extractPromptResultText tries to extract text from the session/prompt response.
// Some ACP agents include response content in the result alongside stopReason.
func extractPromptResultText(result json.RawMessage) string {
	if result == nil {
		return ""
	}

	// Try to extract content array from result
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		// Some agents use a flat text field
		Text string `json:"text"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		return ""
	}

	if r.Text != "" {
		return r.Text
	}

	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" && c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "")
}

// acpStderrWriter forwards the ACP subprocess stderr to the application log
// and captures the last meaningful error line.
type acpStderrWriter struct {
	prefix string
	mu     sync.Mutex
	last   string // last non-empty, non-traceback line
}

func (w *acpStderrWriter) Write(p []byte) (int, error) {
	lines := strings.Split(strings.TrimRight(string(p), "\n"), "\n")
	w.mu.Lock()
	for _, line := range lines {
		if line != "" {
			log.Printf("%s %s", w.prefix, line)
			// Capture lines that look like actual error messages (not traceback frames)
			if !strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "Traceback") && !strings.HasPrefix(line, "...") {
				w.last = line
			}
		}
	}
	w.mu.Unlock()
	return len(p), nil
}

// LastError returns the last captured error line and resets it.
func (w *acpStderrWriter) LastError() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.last
	w.last = ""
	return s
}
