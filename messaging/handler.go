package messaging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/persona"
	"github.com/fastclaw-ai/weclaw/terminal"
	"github.com/google/uuid"
)

// AgentFactory creates an agent by config name. Returns nil if the name is unknown.
type AgentFactory func(ctx context.Context, name string) agent.Agent

// SaveUserAgentFunc persists one user's selected agent to the config file.
type SaveUserAgentFunc func(userID, name string) error

// AgentMeta holds static config info about an agent (for /status display).
type AgentMeta struct {
	Name    string
	Type    string // "acp", "cli", "http"
	Command string // binary path or endpoint
	Model   string
}

// Handler processes incoming WeChat messages and dispatches replies.
type Handler struct {
	mu                  sync.RWMutex
	defaultName         string
	accessMode          config.AccessMode                // gates whether a non-owner reaches an agent at all
	userAgents          map[string]string                // user ID -> selected agent; falls back to defaultName
	permissions         map[string]config.UserPermission // user ID -> sandbox tier (non-owner only)
	personaDir          string                           // ~/.weclaw/personas; empty disables persona injection
	defaultPersona      string                           // config.json default_persona; "" falls back to persona.DefaultName
	userPersonas        map[string]string                // userID -> persona name (non-owner only)
	nonOwnerAgent       string                           // agent name non-owner users are routed to; "" falls back to defaultNonOwnerAgentName
	allowNonOwnerSwitch bool                             // whether non-owner users may switch between claude/codex-shared via /claude, /codex
	agents              map[string]agent.Agent           // name -> running agent
	agentMetas          []AgentMeta                      // all configured agents (for /status)
	agentWorkDirs       map[string]string                // agent name -> configured/runtime cwd
	agentCodexHomes     map[string]string                // agent name -> CODEX_HOME (acp agents with an env override, e.g. codex-shared)
	customAliases       map[string]string                // custom alias -> agent name (from config)
	factory             AgentFactory
	saveUserAgent       SaveUserAgentFunc
	contextTokens       sync.Map       // map[userID]contextToken
	saveDir             string         // directory to save images/files to
	seenMsgs            sync.Map       // map[int64]time.Time — dedup by message_id
	pendingMedia        sync.Map       // map[botID+userID][]pendingMedia — inbound files/videos waiting for a text instruction
	activeChats         sync.Map       // map[userID]time.Time — prevent overlapping turns across agents for one user
	chatQueues          sync.Map       // map[botID+userID]*chatQueue — serializes one conversation's turns
	chatWG              sync.WaitGroup // tracks in-flight runChatQueue goroutines; see waitForIdle
	mergeMu             sync.RWMutex
	mergeSettings       MergeSettings
	usageMu             sync.Mutex
	usage               map[string]*dailyUsage // user ID -> today's message count (non-owner only, in-memory)
	projectProgress     ProjectProgressSettings
	terminal            *terminal.Manager
}

// dailyUsage tracks one non-owner user's message count for the current local day.
type dailyUsage struct {
	date  string
	count int
}

type pendingMedia struct {
	Kind string
	Name string
	Path string
}

// ProjectProgressSettings controls the read-only trademark-project snapshot reply.
type ProjectProgressSettings struct {
	SnapshotPath   string
	AllowedUserIDs map[string]struct{}
	MaxAge         time.Duration
}

const projectProgressUnavailableReply = "今日进度快照尚未生成。"

func (h *Handler) SetProjectProgress(settings ProjectProgressSettings) {
	if settings.MaxAge <= 0 {
		settings.MaxAge = 36 * time.Hour
	}
	allowed := make(map[string]struct{}, len(settings.AllowedUserIDs))
	for userID := range settings.AllowedUserIDs {
		allowed[userID] = struct{}{}
	}
	settings.AllowedUserIDs = allowed
	h.mu.Lock()
	h.projectProgress = settings
	h.mu.Unlock()
}

func isProjectProgressQuestion(text string) bool {
	trimmed := strings.TrimSpace(text)
	if len([]rune(trimmed)) > 20 {
		return false
	}
	trimmed = strings.TrimRight(trimmed, "？?。！!")
	for _, question := range []string{"商标进度", "今天干到哪了", "当前阻塞"} {
		if trimmed == question || trimmed == "商标"+question {
			return true
		}
	}
	return false
}

func (h *Handler) projectProgressReply(userID, text string) (string, bool) {
	if !isProjectProgressQuestion(text) {
		return "", false
	}
	h.mu.RLock()
	settings := h.projectProgress
	h.mu.RUnlock()
	if settings.SnapshotPath == "" {
		return "", false
	}
	if _, allowed := settings.AllowedUserIDs[userID]; !allowed {
		return "", false
	}
	var snapshot struct {
		GeneratedAt string `json:"generated_at"`
		Text        string `json:"text"`
	}
	data, err := os.ReadFile(settings.SnapshotPath)
	if err != nil || json.Unmarshal(data, &snapshot) != nil || strings.TrimSpace(snapshot.Text) == "" {
		return projectProgressUnavailableReply, true
	}
	generatedAt, err := time.Parse(time.RFC3339, snapshot.GeneratedAt)
	if err != nil || time.Since(generatedAt) > settings.MaxAge {
		return projectProgressUnavailableReply, true
	}
	return snapshot.Text, true
}

const maxQueuedMessages = 20

const (
	continuationNoticePrefix      = "会话额度提醒："
	continuationNoticeInstruction = "请回复数字 1 来续期。"
	continuationAcknowledgement   = "已续期，自动推送监控继续运行。"
)

// MergeSettings controls how consecutive plain-text messages become one turn.
type MergeSettings struct {
	IdleDelay   time.Duration
	MaxWait     time.Duration
	MaxMessages int
	MaxChars    int
}

// DefaultMergeSettings keeps normal typing pauses together without delaying a request forever.
func DefaultMergeSettings() MergeSettings {
	return MergeSettings{IdleDelay: 3 * time.Second, MaxWait: 10 * time.Second, MaxMessages: 10, MaxChars: 4000}
}

type chatQueue struct {
	admit            sync.Mutex // preserve arrival order while resolving /use outside mu
	mu               sync.Mutex
	jobs             []chatJob
	wake             chan struct{}
	running          bool
	overloadNotified bool
	waitNoticeDone   chan struct{}
	currentContext   context.Context
	terminalEpoch    uint64
	plannedPane      string        // last admitted selection, in arrival order until the queue drains
	terminalList     *terminalList // protected by admit, scoped to this bot and owner
	cancelTerminal   context.CancelCauseFunc
}

type chatJob struct {
	ctx             context.Context
	client          *ilink.Client
	msg             ilink.WeixinMessage
	text            string
	mergeable       bool
	passDuringMerge bool // an existing pane was selected again, or the selection was invalid
	terminalEpoch   uint64
	sourceMsgs      []ilink.WeixinMessage
	leases          []*ilink.MessageLease
	run             func()
}

// NewHandler creates a new message handler.
func NewHandler(factory AgentFactory, saveUserAgent SaveUserAgentFunc) *Handler {
	return &Handler{
		agents:          make(map[string]agent.Agent),
		userAgents:      make(map[string]string),
		permissions:     make(map[string]config.UserPermission),
		userPersonas:    make(map[string]string),
		agentWorkDirs:   make(map[string]string),
		agentCodexHomes: make(map[string]string),
		factory:         factory,
		saveUserAgent:   saveUserAgent,
		mergeSettings:   DefaultMergeSettings(),
		usage:           make(map[string]*dailyUsage),
	}
}

// SetMergeSettings updates consecutive-message merging for new queued turns.
func (h *Handler) SetMergeSettings(settings MergeSettings) error {
	if settings.IdleDelay < time.Second || settings.IdleDelay > 30*time.Second {
		return fmt.Errorf("idle delay must be between 1 and 30 seconds")
	}
	if settings.MaxWait < settings.IdleDelay || settings.MaxWait > time.Minute {
		return fmt.Errorf("max wait must be between idle delay and 60 seconds")
	}
	if settings.MaxMessages < 1 || settings.MaxMessages > maxQueuedMessages {
		return fmt.Errorf("max messages must be between 1 and %d", maxQueuedMessages)
	}
	if settings.MaxChars < 100 || settings.MaxChars > 12000 {
		return fmt.Errorf("max chars must be between 100 and 12000")
	}
	h.mergeMu.Lock()
	h.mergeSettings = settings
	h.mergeMu.Unlock()
	return nil
}

// MergeSettings returns a snapshot safe for queue workers.
func (h *Handler) MergeSettings() MergeSettings {
	h.mergeMu.RLock()
	defer h.mergeMu.RUnlock()
	return h.mergeSettings
}

// SetSaveDir sets the directory for saving images and files.
func (h *Handler) SetSaveDir(dir string) {
	h.saveDir = dir
}

func defaultInboundImageDir() string {
	return filepath.Join(defaultAttachmentWorkspace(), "inbound-images")
}

func defaultInboundFileDir() string {
	return filepath.Join(defaultAttachmentWorkspace(), "inbound-files")
}

func defaultInboundVideoDir() string {
	return filepath.Join(defaultAttachmentWorkspace(), "inbound-videos")
}

func defaultInboundMediaDir(kind string) string {
	if kind == "video" {
		return defaultInboundVideoDir()
	}
	return defaultInboundFileDir()
}

// cleanSeenMsgs removes entries older than 5 minutes from the dedup cache.
func (h *Handler) cleanSeenMsgs() {
	cutoff := time.Now().Add(-5 * time.Minute)
	h.seenMsgs.Range(func(key, value any) bool {
		if t, ok := value.(time.Time); ok && t.Before(cutoff) {
			h.seenMsgs.Delete(key)
		}
		return true
	})
}

// SetCustomAliases sets custom alias mappings from config.
func (h *Handler) SetCustomAliases(aliases map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.customAliases = aliases
}

// SetAgentMetas sets the list of all configured agents (for /status).
func (h *Handler) SetAgentMetas(metas []AgentMeta) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agentMetas = metas
}

// SetAgentWorkDirs sets the configured working directory for each agent.
func (h *Handler) SetAgentWorkDirs(workDirs map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.agentWorkDirs = make(map[string]string, len(workDirs))
	for name, dir := range workDirs {
		h.agentWorkDirs[name] = dir
	}
}

// SetAgentCodexHomes sets the configured CODEX_HOME for each acp-type agent
// that has one (e.g. codex-shared's isolated home). Agents without an
// explicit CODEX_HOME override (e.g. the owner's real "codex") are absent
// from this map and fall back to defaultCodexGeneratedImagesRoot() in
// allowedAttachmentRoots.
func (h *Handler) SetAgentCodexHomes(codexHomes map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.agentCodexHomes = make(map[string]string, len(codexHomes))
	for name, home := range codexHomes {
		h.agentCodexHomes[name] = home
	}
}

// SetDefaultAgent sets the default agent (already started).
func (h *Handler) SetDefaultAgent(name string, ag agent.Agent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.defaultName = name
	h.agents[name] = ag
	log.Printf("[handler] default agent ready: %s (%s)", name, ag.Info())
}

// SetUserAgents restores persisted per-user agent selections.
func (h *Handler) SetUserAgents(selections map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.userAgents = make(map[string]string, len(selections))
	for userID, name := range selections {
		if userID != "" && name != "" {
			h.userAgents[userID] = name
		}
	}
}

// SetUserPermissions restores persisted non-owner sandbox tiers at startup.
func (h *Handler) SetUserPermissions(perms map[string]config.UserPermission) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.permissions = make(map[string]config.UserPermission, len(perms))
	for userID, perm := range perms {
		if userID != "" {
			h.permissions[userID] = perm
		}
	}
}

// SetUserPermission updates one non-owner user's sandbox tier immediately
// (called by the internal permissions API after saving to config).
func (h *Handler) SetUserPermission(userID string, perm config.UserPermission) {
	h.mu.Lock()
	h.permissions[userID] = perm
	h.mu.Unlock()
}

// SetPersonaDir configures where persona text files live. Must be called
// before any non-owner chat reaches chatWithAgent, or persona injection
// falls back to persona.Load's built-in safe text (empty dir behaves the
// same as a dir with no files).
func (h *Handler) SetPersonaDir(dir string) {
	h.mu.Lock()
	h.personaDir = dir
	h.mu.Unlock()
}

// SetDefaultPersona sets the persona non-owner users get when they have no
// explicit binding in userPersonas.
func (h *Handler) SetDefaultPersona(name string) {
	h.mu.Lock()
	h.defaultPersona = name
	h.mu.Unlock()
}

// SetUserPersonas restores persisted non-owner persona bindings at startup.
func (h *Handler) SetUserPersonas(bindings map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.userPersonas = make(map[string]string, len(bindings))
	for userID, name := range bindings {
		if userID != "" && name != "" {
			h.userPersonas[userID] = name
		}
	}
}

// SetUserPersona updates one non-owner user's persona binding immediately
// (called by the internal permissions API after saving to config). An empty
// name clears the binding, falling back to defaultPersona.
func (h *Handler) SetUserPersona(userID, name string) {
	h.mu.Lock()
	if name == "" {
		delete(h.userPersonas, userID)
	} else {
		h.userPersonas[userID] = name
	}
	h.mu.Unlock()
}

// personaOverride resolves the agent.PersonaOverride for one non-owner
// user's claude conversation: an explicit userPersonas binding wins, else
// defaultPersona, else persona.DefaultName. personaName is returned
// alongside for logging/snapshot purposes.
func (h *Handler) personaOverride(userID string) (personaName string, override agent.PersonaOverride) {
	h.mu.RLock()
	dir := h.personaDir
	name, bound := h.userPersonas[userID]
	defaultName := h.defaultPersona
	h.mu.RUnlock()

	if !bound || name == "" {
		name = defaultName
	}
	if name == "" {
		name = persona.DefaultName
	}

	text := persona.Load(dir, name)
	return name, agent.PersonaOverride{SafeMode: true, SystemPrompt: text}
}

// The shared instance uses its sanitized persona for every caller.
func (h *Handler) personaOverrideForUser(userID, agentName string) agent.PersonaOverride {
	if config.IsOwner(userID) && agentName != defaultNonOwnerAgentName {
		return agent.PersonaOverride{FullToolAccess: true}
	}
	_, override := h.personaOverride(userID)
	return override
}

// SetAccessMode updates the gate deciding whether non-owner messages reach
// an agent at all. Called at startup (restoring config) and by the internal
// permissions API after saving a change.
func (h *Handler) SetAccessMode(mode config.AccessMode) {
	h.mu.Lock()
	h.accessMode = mode
	h.mu.Unlock()
}

// AccessMode returns the currently configured access mode, for the internal
// permissions API and /status.
func (h *Handler) AccessMode() config.AccessMode {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.accessMode.OrDefault()
}

// checkAccess reports whether userID (already known not to be the owner) may
// have their message routed to an agent under the current access mode.
func (h *Handler) checkAccess(userID string) bool {
	h.mu.RLock()
	mode := h.accessMode.OrDefault()
	perm, configured := h.permissions[userID]
	h.mu.RUnlock()

	// A per-user block always wins, regardless of AccessMode: a blocked user
	// stays blocked whether the mode is public, allowlist, or owner_only.
	if configured && perm.Blocked {
		return false
	}

	switch mode {
	case config.AccessOwnerOnly:
		return false
	case config.AccessAllowlist:
		return configured
	default: // config.AccessPublic
		return true
	}
}

func accessDeniedReply() string {
	return "抱歉，当前模型 token 消耗完毕，欠费啦 ~"
}

// PermissionSnapshot describes one non-owner user's configured tier, for the
// internal permissions API.
type PermissionSnapshot struct {
	UserID     string
	Level      config.PermissionLevel
	DailyLimit int
	Blocked    bool
	Persona    string // "" = using the default persona
}

// PermissionsSnapshot lists every non-owner user with an explicitly
// configured sandbox tier (loaded from config at startup or set via the
// internal API since). Users who have never been configured are not listed
// here — they still get the fail-closed read-only default in
// conversationPolicy, but the wx-clawbot viewer merges this list against its
// own broader "every user seen in the logs" view to fill in that default.
func (h *Handler) PermissionsSnapshot() []PermissionSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]PermissionSnapshot, 0, len(h.permissions))
	for userID, perm := range h.permissions {
		if config.IsOwner(userID) {
			continue
		}
		out = append(out, PermissionSnapshot{
			UserID: userID, Level: perm.Level, DailyLimit: perm.DailyLimit, Blocked: perm.Blocked,
			Persona: h.userPersonas[userID],
		})
	}
	return out
}

// UsageEntry is one non-owner user's message count for the current local day.
type UsageEntry struct {
	UserID string
	Date   string
	Count  int
	Limit  int
}

// UsageSnapshot returns today's quota usage for every non-owner user with
// activity so far, for the internal permissions API.
func (h *Handler) UsageSnapshot() []UsageEntry {
	h.mu.RLock()
	perms := make(map[string]config.UserPermission, len(h.permissions))
	for userID, perm := range h.permissions {
		perms[userID] = perm
	}
	h.mu.RUnlock()

	limitFor := func(userID string) int {
		if config.IsOwner(userID) {
			return 0 // unlimited
		}
		if perm, ok := perms[userID]; ok && perm.DailyLimit > 0 {
			return perm.DailyLimit
		}
		return config.DefaultDailyMessageLimit
	}

	h.usageMu.Lock()
	defer h.usageMu.Unlock()
	out := make([]UsageEntry, 0, len(h.usage))
	for userID, u := range h.usage {
		out = append(out, UsageEntry{UserID: userID, Date: u.date, Count: u.count, Limit: limitFor(userID)})
	}
	return out
}

// getAgent returns a running agent by name, or starts it on demand via factory.
func (h *Handler) getAgent(ctx context.Context, name string) (agent.Agent, error) {
	// Fast path: already running
	h.mu.RLock()
	ag, ok := h.agents[name]
	h.mu.RUnlock()
	if ok {
		return ag, nil
	}

	// Slow path: create on demand
	if h.factory == nil {
		return nil, fmt.Errorf("agent %q not found and no factory configured", name)
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// Double-check after acquiring write lock
	if ag, ok := h.agents[name]; ok {
		return ag, nil
	}

	log.Printf("[handler] starting agent %q on demand...", name)
	ag = h.factory(ctx, name)
	if ag == nil {
		return nil, fmt.Errorf("agent %q not available", name)
	}

	h.agents[name] = ag
	log.Printf("[handler] agent started on demand: %s (%s)", name, ag.Info())
	return ag, nil
}

// defaultNonOwnerAgentName is used when no NonOwnerDefaultAgent is
// configured. codex-shared is an isolated codex-app-server instance with
// its own CODEX_HOME (see cmd/start.go) — safe to expose to non-owners,
// unlike the real "codex" entry which is the owner's instance with the
// owner's real ~/.codex/AGENTS.md.
const defaultNonOwnerAgentName = "codex-shared"

// SetNonOwnerDefaultAgent configures which agent non-owner users are routed
// to. Empty falls back to defaultNonOwnerAgentName.
func (h *Handler) SetNonOwnerDefaultAgent(name string) {
	h.mu.Lock()
	h.nonOwnerAgent = name
	h.mu.Unlock()
}

// SetAllowNonOwnerAgentSwitch controls whether non-owner users may switch
// between claude and codex-shared via /claude and /codex. Default false:
// non-owner is pinned to whatever SetNonOwnerDefaultAgent configured.
func (h *Handler) SetAllowNonOwnerAgentSwitch(allow bool) {
	h.mu.Lock()
	h.allowNonOwnerSwitch = allow
	h.mu.Unlock()
}

// NonOwnerDefaultAgent returns the currently configured non-owner default
// agent name, as set by SetNonOwnerDefaultAgent.
func (h *Handler) NonOwnerDefaultAgent() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.nonOwnerAgent
}

// AllowNonOwnerAgentSwitch reports whether non-owner users may switch
// between claude and codex-shared, as set by SetAllowNonOwnerAgentSwitch.
func (h *Handler) AllowNonOwnerAgentSwitch() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.allowNonOwnerSwitch
}

// SetAgentModelConfig updates the live model tier/reasoning effort for a
// currently-running agent that supports it (see agent.ModelConfigurableAgent
// — codex-shared is the intended caller, changed from the 18022 admin
// panel). If the named agent isn't running yet, this is a no-op and returns
// nil: callers are expected to also persist the value to config.json, which
// alone determines the model the next time that agent starts. Returns an
// error only if the agent IS running but doesn't support live model
// reconfiguration (e.g. claude, which reads its model fresh per spawn).
func (h *Handler) SetAgentModelConfig(agentName, model, reasoningEffort string) error {
	h.mu.RLock()
	ag, ok := h.agents[agentName]
	h.mu.RUnlock()
	if !ok {
		return nil
	}
	configurable, ok := ag.(agent.ModelConfigurableAgent)
	if !ok {
		return fmt.Errorf("agent %q does not support live model reconfiguration", agentName)
	}
	configurable.SetModelConfig(model, reasoningEffort)
	return nil
}

// nonOwnerSwitchTarget resolves a non-owner's literal "/claude" or "/codex"
// prefix to the actual agent name they're allowed to reach. Deliberately a
// separate, narrow resolver from resolveAlias/agentAliases (the owner's
// alias table) — those are not scoped by caller identity, and non-owner
// must never be able to resolve "/codex" to the real owner-only "codex"
// agent. Returns ("", false) for anything else, including every alias the
// owner's table understands (cx, cc, etc.) — non-owner gets exactly these
// two literal, spelled-out command words, nothing shorter.
//
// Note: routing here goes through switchUserAgent/sendToNamedAgent, but for
// non-owner this is message-level only, not a persistent switch —
// selectedAgent() always pins non-owner to h.nonOwnerAgent regardless of
// what switchUserAgent stores in h.userAgents, so the next message without
// a /claude or /codex prefix still goes to the configured default.
func nonOwnerSwitchTarget(trimmed string) (agentName, rest string, ok bool) {
	for _, prefix := range []string{"/claude", "@claude"} {
		if trimmed == prefix {
			return "claude", "", true
		}
		if strings.HasPrefix(trimmed, prefix+" ") {
			return "claude", strings.TrimSpace(trimmed[len(prefix):]), true
		}
	}
	for _, prefix := range []string{"/codex", "@codex"} {
		if trimmed == prefix {
			return defaultNonOwnerAgentName, "", true
		}
		if strings.HasPrefix(trimmed, prefix+" ") {
			return defaultNonOwnerAgentName, strings.TrimSpace(trimmed[len(prefix):]), true
		}
	}
	return "", "", false
}

// selectedAgent returns the agent selected by this user, falling back to the
// global default. Non-owner users always get h.nonOwnerAgent (or
// defaultNonOwnerAgentName if unset) regardless of defaultName or any
// userAgents override. selected is always true for non-owner so a
// not-yet-running agent still gets lazily started by callers' "ag == nil &&
// selected" fallback.
func (h *Handler) selectedAgent(userID string) (string, agent.Agent, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !config.IsOwner(userID) {
		name := h.nonOwnerAgent
		if name == "" {
			name = defaultNonOwnerAgentName
		}
		return name, h.agents[name], true
	}
	name, selected := h.userAgents[userID]
	if !selected {
		name = h.defaultName
	}
	return name, h.agents[name], selected
}

// isKnownAgent checks if a name corresponds to a configured agent.
func (h *Handler) isKnownAgent(name string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	// Check running agents
	if _, ok := h.agents[name]; ok {
		return true
	}
	// Check configured agents (metas)
	for _, meta := range h.agentMetas {
		if meta.Name == name {
			return true
		}
	}
	return false
}

// agentAliases maps short aliases to agent config names.
var agentAliases = map[string]string{
	"cc":  "claude",
	"cx":  "codex",
	"oc":  "openclaw",
	"cs":  "cursor",
	"km":  "kimi",
	"gm":  "gemini",
	"ocd": "opencode",
	"pi":  "pi",
	"cp":  "copilot",
	"dr":  "droid",
	"if":  "iflow",
	"kr":  "kiro",
	"qw":  "qwen",
}

// commandForMatch is for routing only. Keep the original text for forwarding,
// including escaped commands, shell paths and messages sent to an agent.
func commandForMatch(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || (trimmed[0] != '/' && trimmed[0] != '@') {
		return trimmed
	}
	word, _, _ := strings.Cut(trimmed, " ")
	for _, c := range word[1:] {
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return trimmed
		}
	}
	return strings.ToLower(word) + trimmed[len(word):]
}

// Exact configured names and aliases take priority over case folding.
func (h *Handler) resolveAlias(name string) string {
	h.mu.RLock()
	custom := h.customAliases
	h.mu.RUnlock()
	if full, ok := custom[name]; ok {
		return full
	}
	lower := strings.ToLower(name)
	if name != lower && h.isKnownAgent(name) {
		return name
	}
	if full, ok := custom[lower]; ok {
		return full
	}
	if full, ok := agentAliases[lower]; ok {
		return full
	}
	if name != lower && h.isKnownAgent(lower) {
		return lower
	}
	return name
}

// parseCommand checks if text starts with "/" or "@" followed by agent name(s).
// Supports multiple agents: "@cc @cx hello" returns (["claude","codex"], "hello").
// Returns (agentNames, actualMessage). Aliases are resolved automatically.
// If no command prefix, returns (nil, originalText).
func (h *Handler) parseCommand(text string) ([]string, string) {
	if !strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "@") {
		return nil, text
	}

	// Parse consecutive @name or /name tokens from the start
	var names []string
	rest := text
	for {
		rest = strings.TrimSpace(rest)
		if !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "@") {
			break
		}

		// Strip prefix
		after := rest[1:]
		idx := strings.IndexAny(after, " /@")
		var token string
		if idx < 0 {
			// Rest is just the name, no message
			token = after
			rest = ""
		} else if after[idx] == '/' || after[idx] == '@' {
			// Next token is another @name or /name
			token = after[:idx]
			rest = after[idx:]
		} else {
			// Space — name ends here
			token = after[:idx]
			rest = strings.TrimSpace(after[idx+1:])
		}

		if token != "" {
			names = append(names, h.resolveAlias(token))
		}

		if rest == "" {
			break
		}
	}

	// Deduplicate names preserving order
	seen := make(map[string]bool)
	unique := names[:0]
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}

	return unique, rest
}

// HandleMessage queues a message so one Bot/user conversation is processed in order.
func (h *Handler) HandleMessage(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage) {
	lease := ilink.LeaseFromContext(ctx)

	// Only process user messages that are finished
	if msg.MessageType != ilink.MessageTypeUser {
		lease.MarkIgnored()
		return
	}
	if msg.MessageState != ilink.MessageStateFinish {
		lease.MarkIgnored()
		return
	}

	// Deduplicate by message_id to avoid processing the same message multiple times
	// (voice messages may trigger multiple finish-state updates)
	if msg.MessageID != 0 {
		if _, loaded := h.seenMsgs.LoadOrStore(msg.MessageID, time.Now()); loaded {
			return
		}
		// Clean up old entries periodically (fire-and-forget)
		go h.cleanSeenMsgs()
	}
	ctx = withProcessingReceivedAt(ctx, time.Now())
	botID := client.BotID()
	logMessageMeta(botID, msg)
	text := extractText(msg)
	directText := text != ""
	if text == "" {
		if voiceText := extractVoiceText(msg); voiceText != "" {
			text = voiceText
			log.Printf("[handler] bot=%s voice transcription from %s: %q", botID, msg.FromUserID, truncate(text, 80))
		}
	}
	if text != "" {
		log.Printf("[handler] bot=%s received from %s: %q", botID, msg.FromUserID, truncate(text, 80))
		persistInboundText(botID, msg, text)
	}

	var leases []*ilink.MessageLease
	if lease != nil {
		leases = []*ilink.MessageLease{lease}
	}
	hasImage := extractImage(msg) != nil
	noQuote := extractQuoteRef(msg) == nil
	mergeableText := directText && h.isMergeableText(text) && !isContinuationAcknowledgement(text) && noQuote
	mergeableImage := text == "" && hasImage && noQuote

	key := chatKey(client, msg.FromUserID)
	queued, notifyOverload := h.enqueueChat(key, chatJob{
		ctx:        ctx,
		client:     client,
		msg:        msg,
		text:       text,
		mergeable:  mergeableText || mergeableImage,
		sourceMsgs: []ilink.WeixinMessage{msg},
		leases:     leases,
	})
	if !queued {
		lease.MarkFinished()
		if notifyOverload {
			reply := "消息较多，我会按顺序处理；请稍后再发新的需求。"
			go func() {
				noticeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				if err := SendTextReply(noticeCtx, client, msg.FromUserID, reply, msg.ContextToken, NewClientID()); err != nil {
					log.Printf("[handler] failed to send queue notice to %s: %v", msg.FromUserID, err)
				}
			}()
		}
	}
}

func (h *Handler) enqueueChat(key string, job chatJob) (queued, notifyOverload bool) {
	value, _ := h.chatQueues.LoadOrStore(key, &chatQueue{wake: make(chan struct{}, 1)})
	queue := value.(*chatQueue)
	queue.admit.Lock()
	defer queue.admit.Unlock()
	var selection *useSelection
	owner := config.IsOwner(job.msg.FromUserID) && job.client != nil
	ownerControl := owner && extractImage(job.msg) == nil
	cmd := commandForMatch(job.text)
	mgr := h.terminalManager()
	if owner && mgr != nil {
		list := queue.terminalList
		queue.terminalList = nil
		if ownerControl {
			selection = h.prepareTerminalSelection(&job, queue, mgr, list, cmd)
		}
		if selection != nil {
			job.ctx = context.WithValue(job.ctx, useSelectionKey{}, *selection)
		}
	}
	queue.mu.Lock()
	if len(queue.jobs) >= maxQueuedMessages {
		notifyOverload = !queue.overloadNotified
		queue.overloadNotified = true
		queue.mu.Unlock()
		return false, notifyOverload
	}
	var noticeDone chan struct{}
	activeCtx := queue.currentContext
	if job.mergeable && job.client != nil && queue.waitNoticeDone == nil {
		_, active := h.activeChats.Load(key)
		if active && (config.IsOwner(job.msg.FromUserID) || h.checkAccess(job.msg.FromUserID)) {
			noticeDone = make(chan struct{})
			queue.waitNoticeDone = noticeDone
		}
	}
	if ownerControl {
		interrupt := interruptsTerminalTurn(cmd)
		if selection != nil && selection.err == nil {
			prior := queue.plannedPane
			if prior == "" {
				prior, _ = mgr.CurrentSessionID(job.client.BotID(), job.msg.FromUserID)
			}
			interrupt = prior != selection.id
			job.passDuringMerge = !interrupt
			queue.plannedPane = selection.id
		} else if interrupt && !strings.HasPrefix(cmd, "/key ") {
			queue.plannedPane = ""
		}
		if interrupt {
			queue.terminalEpoch++
			if queue.cancelTerminal != nil {
				queue.cancelTerminal(errTerminalInterrupt)
			}
		}
	}
	job.terminalEpoch = queue.terminalEpoch
	queue.jobs = append(queue.jobs, job)
	select {
	case queue.wake <- struct{}{}:
	default:
	}
	if !queue.running {
		queue.running = true
		h.chatWG.Add(1)
		go h.runChatQueue(queue)
	}
	queue.mu.Unlock()
	if noticeDone != nil {
		go func() {
			defer close(noticeDone)
			ctx, cancel := context.WithTimeout(job.ctx, 3*time.Second)
			defer cancel()
			if err := SendTextReply(ctx, job.client, job.msg.FromUserID, "已收到，上一条处理完就接着处理。", job.msg.ContextToken, NewClientID()); err != nil {
				log.Printf("[handler] failed to send waiting notice to %s: %v", job.msg.FromUserID, err)
			} else if activeCtx != nil {
				refreshReplyTyping(activeCtx)
			}
		}()
	}
	return true, false
}

// waitForIdle blocks until every in-flight runChatQueue goroutine has
// finished — including the queued job's full handling chain (persistMessage
// included). Test-only: production code fires and forgets these goroutines
// by design, since a WeChat reply doesn't need anyone to wait for it.
func (h *Handler) waitForIdle() {
	h.chatWG.Wait()
}

// WaitForDrain waits up to timeout for queued and active chat jobs to finish
// updating their final journal state before shutdown exits.
func (h *Handler) WaitForDrain(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		h.chatWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (h *Handler) runChatQueue(queue *chatQueue) {
	defer h.chatWG.Done()
	for {
		queue.mu.Lock()
		if len(queue.jobs) == 0 {
			queue.running = false
			queue.plannedPane = ""
			queue.currentContext = nil
			queue.mu.Unlock()
			return
		}
		job := queue.jobs[0]
		queue.currentContext = job.ctx
		queue.jobs = queue.jobs[1:]
		noticeDone := queue.waitNoticeDone
		queue.waitNoticeDone = nil
		if len(queue.jobs) < maxQueuedMessages {
			queue.overloadNotified = false
		}
		queue.mu.Unlock()
		// Keep the next turn's replies behind its queue receipt, even during a slow send.
		if noticeDone != nil {
			<-noticeDone
		}
		if job.run != nil {
			job.run()
			continue
		}
		h.processQueuedMessage(queue, job)
	}
}

func (h *Handler) processQueuedMessage(queue *chatQueue, job chatJob) {
	// Earlier /use and /exit commands have now run in arrival order.
	parent := job.ctx
	var sessionID string
	var routeErr error
	if mgr := h.terminalManager(); mgr != nil {
		var idleNotice bool
		sessionID, idleNotice = mgr.MessageRoute(job.client.BotID(), job.msg.FromUserID)
		if idleNotice {
			job.mergeable = false
		}
		if sessionID != "" && (job.mergeable || extractImage(job.msg) != nil) {
			bot, user := job.client.BotID(), job.msg.FromUserID
			var foreground string
			if !mgr.HasPendingConfirm(bot, user) {
				foreground, routeErr = mgr.BoundJob(job.ctx, bot, user, sessionID)
			}
			if foreground == "codex" {
				var cancel context.CancelCauseFunc
				job.ctx, cancel = context.WithCancelCause(parent)
				queue.mu.Lock()
				queue.cancelTerminal = cancel
				if queue.terminalEpoch != job.terminalEpoch {
					cancel(errTerminalInterrupt)
				}
				queue.mu.Unlock()
				defer func() {
					queue.mu.Lock()
					queue.cancelTerminal = nil
					queue.mu.Unlock()
					cancel(nil)
				}()
			} else {
				job.mergeable = false
			}
		}
	}
	if job.mergeable {
		if config.IsOwner(job.msg.FromUserID) || h.checkAccess(job.msg.FromUserID) {
			ctx, stopTyping := startTyping(job.ctx, job.client, job.msg.FromUserID, job.msg.ContextToken, typingRefreshInterval)
			defer stopTyping()
			job.ctx = ctx
		}
		job = h.mergeQueuedText(queue, job)
	}
	if parent.Err() != nil {
		// Shutdown canceled before execution started: keep leases pending in the journal.
		return
	}
	for _, lease := range job.leases {
		lease.MarkStarted()
	}
	if routeErr == nil && job.ctx.Err() == nil {
		h.handleMessageBatch(job.ctx, job.client, job.msg, job.sourceMsgs, sessionID, sessionID != "" && job.mergeable)
	}
	if errors.Is(context.Cause(job.ctx), errTerminalInterrupt) {
		routeErr = errTerminalInterrupt
	}
	if routeErr != nil && parent.Err() == nil {
		h.sendTerminalReply(parent, job.client, job.msg.FromUserID, routeErr.Error(), job.msg.ContextToken, NewClientID())
	}
	if parent.Err() != nil {
		for _, lease := range job.leases {
			lease.MarkInterrupted()
		}
		return
	}
	for _, lease := range job.leases {
		lease.MarkFinished()
	}
}

func (h *Handler) isMergeableText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "@") {
		return false
	}
	return h.saveDir == "" || !IsURL(trimmed)
}

func (h *Handler) mergeQueuedText(queue *chatQueue, first chatJob) chatJob {
	settings := h.MergeSettings()
	batch := []chatJob{first}
	chars := len(first.text)
	idle := time.NewTimer(settings.IdleDelay)
	deadline := time.NewTimer(settings.MaxWait)
	defer idle.Stop()
	defer deadline.Stop()

	var ctxDone <-chan struct{}
	if first.ctx != nil {
		ctxDone = first.ctx.Done()
	}
	// A preceding turn can consume the only wakeup while stopping at a
	// control message. Inspect already queued siblings before waiting.
	select {
	case queue.wake <- struct{}{}:
	default:
	}

	for {
		select {
		case <-ctxDone:
			return mergedBatchJob(batch)
		case <-queue.wake:
			queue.mu.Lock()
			merged := false
			terminalWaiting := queue.cancelTerminal != nil
			pos := 0
			for pos < len(queue.jobs) && len(batch) < settings.MaxMessages {
				next := queue.jobs[pos]
				if terminalWaiting && next.passDuringMerge {
					pos++
					continue
				}
				if !next.mergeable {
					break
				}
				nextLen := len(next.text)
				if nextLen > 0 && chars > 0 && chars+1+nextLen > settings.MaxChars {
					break
				}
				if nextLen > 0 && chars == 0 && nextLen > settings.MaxChars {
					break
				}
				queue.jobs = slices.Delete(queue.jobs, pos, pos+1)
				batch = append(batch, next)
				if nextLen > 0 {
					if chars > 0 {
						chars += 1 + nextLen
					} else {
						chars = nextLen
					}
				}
				merged = true
			}
			atBoundary := pos < len(queue.jobs) && !queue.jobs[pos].mergeable
			queue.mu.Unlock()
			if terminalWaiting && atBoundary {
				return mergedBatchJob(batch)
			}
			if len(batch) >= settings.MaxMessages || chars >= settings.MaxChars {
				return mergedBatchJob(batch)
			}
			if merged {
				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}
				idle.Reset(settings.IdleDelay)
			}
		case <-idle.C:
			return mergedBatchJob(batch)
		case <-deadline.C:
			return mergedBatchJob(batch)
		}
	}
}

func mergedBatchJob(batch []chatJob) chatJob {
	if len(batch) == 1 {
		return batch[0]
	}
	first := batch[0]
	latest := batch[len(batch)-1]

	var texts []string
	var imageItems []ilink.MessageItem
	var sourceMsgs []ilink.WeixinMessage
	var leases []*ilink.MessageLease

	for _, item := range batch {
		leases = append(leases, item.leases...)
		if item.text != "" {
			texts = append(texts, item.text)
		}
		for _, img := range extractImages(item.msg) {
			imageItems = append(imageItems, ilink.MessageItem{Type: ilink.ItemTypeImage, ImageItem: img})
			sourceMsgs = append(sourceMsgs, item.msg)
		}
	}

	merged := first
	merged.msg.ContextToken = latest.msg.ContextToken
	merged.leases = leases
	merged.sourceMsgs = sourceMsgs

	if len(imageItems) == 0 {
		combined := strings.Join(texts, "\n")
		merged.msg.ItemList = []ilink.MessageItem{{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: combined}}}
		merged.text = combined
		log.Printf("[handler] merged %d consecutive messages from %s", len(batch), first.msg.FromUserID)
		return merged
	}

	items := make([]ilink.MessageItem, 0, len(imageItems)+1)
	items = append(items, imageItems...)
	if len(texts) > 0 {
		combined := strings.Join(texts, "\n")
		items = append(items, ilink.MessageItem{Type: ilink.ItemTypeText, TextItem: &ilink.TextItem{Text: combined}})
		merged.text = combined
	} else {
		merged.text = ""
	}
	merged.msg.ItemList = items
	log.Printf("[handler] merged %d consecutive messages (%d images) from %s", len(batch), len(imageItems), first.msg.FromUserID)
	return merged
}

func chatKey(client *ilink.Client, userID string) string {
	return client.BotID() + "\x00" + userID
}

// handleMessage processes one already queued incoming message.
func (h *Handler) handleMessage(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage) {
	var sessionID string
	if mgr := h.terminalManager(); mgr != nil {
		sessionID, _ = mgr.CurrentSessionID(client.BotID(), msg.FromUserID)
	}
	h.handleMessageBatch(ctx, client, msg, nil, sessionID, false)
}

func (h *Handler) handleMessageBatch(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, sourceMsgs []ilink.WeixinMessage, sessionID string, codexText bool) {
	// Access gate: applies before any per-type handling (text, image, video,
	// file) so a refused user can't reach an agent via any message kind.
	if !config.IsOwner(msg.FromUserID) && !h.checkAccess(msg.FromUserID) {
		if err := SendTextReply(ctx, client, msg.FromUserID, accessDeniedReply(), msg.ContextToken, NewClientID()); err != nil {
			log.Printf("[handler] failed to send access-denied reply to %s: %v", msg.FromUserID, err)
		}
		return
	}

	if err := sendPendingLoginWelcome(ctx, client, msg); err != nil {
		log.Printf("[handler] deferred login welcome failed for bot=%s: %v", client.BotID(), err)
	}

	ctx = withQuoteRef(ctx, msg)

	// Extract text from item list (text message or voice transcription)
	text := extractText(msg)
	if text == "" {
		if voiceText := extractVoiceText(msg); voiceText != "" {
			text = voiceText
		}
	}
	if images := extractImages(msg); len(images) > 0 {
		if sessionID != "" {
			h.handleTerminalImages(ctx, client, msg, sourceMsgs, sessionID, text)
			return
		}
		if mgr := h.terminalManager(); mgr != nil {
			if index, expired := mgr.TakeIdleExit(client.BotID(), msg.FromUserID); expired {
				h.sendTerminalReply(ctx, client, msg.FromUserID, terminalIdleReply(index, ""), msg.ContextToken, NewClientID())
				return
			}
		}
		fallbackText, handled := h.handleImagesMessage(ctx, client, msg, images, text, sourceMsgs)
		if handled {
			return
		}
		text = fallbackText
	}
	if text == "" {
		if video := extractVideo(msg); video != nil {
			h.handleStoredMediaMessage(ctx, client, msg, "video", "", video.Media)
			return
		}
		if file := extractFile(msg); file != nil {
			h.handleStoredMediaMessage(ctx, client, msg, "file", file.FileName, file.Media)
			return
		}
		log.Printf("[handler] bot=%s received non-text message from %s, skipping", client.BotID(), msg.FromUserID)
		return
	}

	// Store context token for this user
	h.contextTokens.Store(msg.FromUserID, msg.ContextToken)

	// Generate a clientID for this reply (used to correlate typing → finish)
	clientID := NewClientID()

	// Only the hardcoded owner can switch agents, change the shared cwd, or see
	// those capabilities in /help. Everyone else is confined to their own
	// sandboxed conversation (see conversationPolicy) and never learns these
	// commands exist.
	owner := config.IsOwner(msg.FromUserID)
	if owner && h.shouldAcknowledgeContinuation(ctx, client.BotID(), msg.FromUserID, text) {
		if err := SendTextReply(ctx, client, msg.FromUserID, continuationAcknowledgement, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send continuation acknowledgement to %s: %v", msg.FromUserID, err)
		}
		return
	}
	if reply, handled := h.projectProgressReply(msg.FromUserID, text); handled {
		if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send project progress reply to %s: %v", msg.FromUserID, err)
		}
		return
	}
	if codexText {
		h.submitTerminalTurn(ctx, client, msg, sessionID, text, nil)
		return
	}
	if owner && h.handleOwnerTerminal(ctx, client, msg, text, clientID) {
		return
	}

	// Intercept URLs: save to Linkhoard directly without AI agent
	trimmed := strings.TrimSpace(text)
	if h.saveDir != "" && IsURL(trimmed) {
		rawURL := ExtractURL(trimmed)
		if rawURL != "" {
			log.Printf("[handler] saving URL to linkhoard: %s", rawURL)
			title, err := SaveLinkToLinkhoard(ctx, h.saveDir, rawURL)
			var reply string
			if err != nil {
				log.Printf("[handler] link save failed: %v", err)
				reply = fmt.Sprintf("保存失败: %v", err)
			} else {
				reply = fmt.Sprintf("已保存: %s", title)
			}
			if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
				log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
			}
			return
		}
	}

	// Built-in commands (no typing needed)
	trimmed = commandForMatch(text)
	if trimmed == "/info" {
		reply := h.buildStatus(msg.FromUserID, owner)
		if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
		}
		return
	} else if trimmed == "/help" {
		reply := buildHelpText(owner)
		if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
		}
		return
	} else if trimmed == "/new" || trimmed == "/clear" {
		reply := h.resetDefaultSession(ctx, msg.FromUserID)
		if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
		}
		return
	} else if owner && (trimmed == "/cwd" || strings.HasPrefix(trimmed, "/cwd ")) {
		reply := h.handleCwd(trimmed, msg.FromUserID)
		if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
		}
		return
	}

	// Non-owners never reach the owner's agent-switch/broadcast routing
	// below (that alias table is not scoped by caller identity — resolving
	// through it could hand a non-owner the real, owner-only "codex"
	// agent). The only switching non-owner ever gets is the narrow
	// nonOwnerSwitchTarget check just below, gated by allowNonOwnerSwitch.
	if !owner {
		h.mu.RLock()
		allowSwitch := h.allowNonOwnerSwitch
		h.mu.RUnlock()
		if allowSwitch {
			if targetAgent, rest, matched := nonOwnerSwitchTarget(trimmed); matched {
				if rest == "" {
					reply := h.switchUserAgent(ctx, msg.FromUserID, targetAgent, true)
					if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
						log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
					}
				} else {
					h.sendToNamedAgent(ctx, client, msg, targetAgent, rest, clientID)
				}
				return
			}
		}
		h.sendToDefaultAgent(ctx, client, msg, text, clientID)
		return
	}

	// Route: "/agentname message" or "@agent1 @agent2 message" -> specific agent(s)
	agentNames, message := h.parseCommand(text)

	// No command prefix -> send to default agent
	if len(agentNames) == 0 {
		h.sendToDefaultAgent(ctx, client, msg, text, clientID)
		return
	}

	// No message -> switch default agent (only first name)
	if message == "" {
		if len(agentNames) == 1 && h.isKnownAgent(agentNames[0]) {
			wait, ok := h.tryBeginChat(chatKey(client, msg.FromUserID))
			if !ok {
				reply := agentBusyReply(wait)
				if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
					log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
				}
				return
			}
			reply := h.switchUserAgent(ctx, msg.FromUserID, agentNames[0], false)
			h.endChat(chatKey(client, msg.FromUserID))
			if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
				log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
			}
		} else if len(agentNames) == 1 && !h.isKnownAgent(agentNames[0]) {
			// Unknown agent -> forward to default
			h.sendToDefaultAgent(ctx, client, msg, text, clientID)
		} else {
			reply := "Usage: specify one agent to switch, or add a message to broadcast"
			if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID); err != nil {
				log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
			}
		}
		return
	}

	// Filter to known agents; if single unknown agent -> forward to default
	var knownNames []string
	for _, name := range agentNames {
		if h.isKnownAgent(name) {
			knownNames = append(knownNames, name)
		}
	}
	if len(knownNames) == 0 {
		// No known agents -> forward entire text to default agent
		h.sendToDefaultAgent(ctx, client, msg, text, clientID)
		return
	}

	if len(knownNames) == 1 {
		// Single agent
		h.sendToNamedAgent(ctx, client, msg, knownNames[0], message, clientID)
	} else {
		// Multi-agent broadcast: parallel dispatch, send replies as they arrive
		h.broadcastToAgents(ctx, client, msg, knownNames, message)
	}
}

// isContinuationAcknowledgement reserves only the literal renewal command.
// Every other message keeps its normal route to the selected agent.
func isContinuationAcknowledgement(text string) bool {
	return strings.TrimSpace(text) == "1"
}

// shouldAcknowledgeContinuation only intercepts the literal renewal command
// when the most recent outbound message is the local iLink quota prompt.
func (h *Handler) shouldAcknowledgeContinuation(ctx context.Context, botID, userID, text string) bool {
	if !isContinuationAcknowledgement(text) {
		return false
	}
	message, err := LatestOutboundMessage(ctx, botID, userID)
	if err != nil {
		log.Printf("[handler] failed to read latest outbound message for %s: %v", userID, err)
		return false
	}
	if message == nil {
		return false
	}
	return strings.Contains(message.Text, continuationNoticePrefix) && strings.Contains(message.Text, continuationNoticeInstruction)
}

// sendToDefaultAgent sends the message to the default agent and replies.
func (h *Handler) sendToDefaultAgent(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, text, clientID string) {
	if !h.consumeQuota(msg.FromUserID) {
		if err := SendTextReply(ctx, client, msg.FromUserID, quotaExceededReply(), msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send quota reply to %s: %v", msg.FromUserID, err)
		}
		return
	}

	agentName, ag, selected := h.selectedAgent(msg.FromUserID)

	wait, ok := h.tryBeginChat(chatKey(client, msg.FromUserID))
	if !ok {
		log.Printf("[handler] selected agent %q is busy for %s, sending busy notice", agentName, msg.FromUserID)
		SendTextReply(ctx, client, msg.FromUserID, agentBusyReply(wait), msg.ContextToken, clientID)
		return
	}
	defer h.endChat(chatKey(client, msg.FromUserID))

	if shouldRedirectClaudeImageGeneration(agentName, text) {
		SendTextReply(ctx, client, msg.FromUserID, claudeImageGenerationReply(), msg.ContextToken, clientID)
		return
	}

	ctx, stopFeedback := startReplyFeedback(ctx, client, msg.FromUserID, msg.ContextToken, processingNoticeFor(text))
	defer stopFeedback()

	if ag == nil && selected {
		var err error
		ag, err = h.getAgent(ctx, agentName)
		if err != nil {
			log.Printf("[handler] selected agent %q not available: %v", agentName, err)
			finishProcessingNotice(ctx)
			SendTextReply(ctx, client, msg.FromUserID, agentFailureReply(agentName, err), msg.ContextToken, clientID)
			return
		}
	}

	text = h.withPendingMediaContext(client, msg.FromUserID, text, agentName == defaultNonOwnerAgentName)
	var reply string
	var elapsed time.Duration
	if ag != nil {
		var err error
		reply, elapsed, err = h.chatWithAgent(ctx, client, ag, agentName, msg.FromUserID, text)
		if err != nil {
			reply = agentFailureReply(agentName, err)
		}
	} else {
		log.Printf("[handler] agent not ready, sending recovery notice to %s", msg.FromUserID)
		reply = agentRecoveringReply()
	}

	h.sendReplyWithMedia(ctx, client, msg, agentName, reply, clientID, elapsed)
}

func agentRecoveringReply() string {
	return "系统正在恢复中，请稍后重试。"
}

func agentBusyReply(wait time.Duration) string {
	if wait < 0 {
		wait = 0
	}
	seconds := int(wait.Round(time.Second).Seconds())
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Sprintf("上一条消息还在处理中，已经等了 %d 秒。图片生成和长任务会慢一些，请等当前回复完成后再发新需求。", seconds)
}

func agentFailureReply(agentName string, err error) string {
	name := strings.TrimSpace(agentName)
	if name == "" {
		name = "当前模型"
	}
	detail := strings.ToLower(err.Error())
	switch {
	case strings.Contains(detail, "session limit"), strings.Contains(detail, "usage limit"), strings.Contains(detail, "rate limit"):
		if strings.EqualFold(name, "claude") {
			return "Claude 当前额度或频率已达限制，请稍后重试，或发送 /codex 切换到 Codex。"
		}
		return fmt.Sprintf("%s 当前额度或频率已达限制，请稍后重试。", name)
	case strings.Contains(detail, "auth"), strings.Contains(detail, "login"), strings.Contains(detail, "oauth"):
		return fmt.Sprintf("%s 登录状态异常，请在电脑端重新登录后再试。", name)
	case strings.Contains(detail, "no such file"), strings.Contains(detail, "executable file not found"),
		strings.Contains(detail, "start "+strings.ToLower(name)+":"):
		return fmt.Sprintf("%s 本机进程启动失败，系统会在下一条消息时重新尝试。", name)
	default:
		return fmt.Sprintf("%s 本次处理失败，系统会在下一条消息时重新尝试。", name)
	}
}

func shouldRedirectClaudeImageGeneration(agentName, text string) bool {
	if !strings.EqualFold(strings.TrimSpace(agentName), "claude") {
		return false
	}
	return isLikelyImageGenerationRequest(text)
}

// Only image generation gets a text receipt for a slow turn.
func processingNoticeFor(message string) string {
	if isLikelyImageGenerationRequest(message) {
		return imageGenerationNotice
	}
	return ""
}

// isLikelyImageGenerationRequest detects image creation prompts for notices and Claude routing.
func isLikelyImageGenerationRequest(text string) bool {
	normalized := strings.ToLower(strings.TrimSpace(text))
	exclusions := []string{
		"分析图片", "识别图片", "描述图片", "图片是怎么生成", "如何生成图片",
	}
	for _, phrase := range exclusions {
		if strings.Contains(normalized, phrase) {
			return false
		}
	}
	if strings.Contains(normalized, "生图") {
		return true
	}
	imageNouns := []string{
		"图", "照片", "海报", "插画", "插图", "头像", "壁纸",
		"表情包", "漫画", "封面", "图标", "logo", "配图", "banner",
	}
	generationVerbs := []string{"生成", "做一", "做个", "设计", "创作", "制作", "绘制"}
	for _, noun := range imageNouns {
		if !strings.Contains(normalized, noun) {
			continue
		}
		for _, verb := range generationVerbs {
			if strings.Contains(normalized, verb) {
				return true
			}
		}
	}
	drawPhrases := []string{
		"帮我画", "给我画", "画一张", "画一幅", "画个", "画一下",
		"出一张图", "来一张图", "弄一张图", "整一张图", "配一张图",
	}
	for _, phrase := range drawPhrases {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	hasEnglishVerb := strings.Contains(normalized, "generate") ||
		strings.Contains(normalized, "create") ||
		strings.Contains(normalized, "draw")
	hasEnglishImage := strings.Contains(normalized, "image") ||
		strings.Contains(normalized, "picture") ||
		strings.Contains(normalized, "photo") ||
		strings.Contains(normalized, "illustration")
	return hasEnglishVerb && hasEnglishImage
}

func claudeImageGenerationReply() string {
	return "Claude 当前不支持生成图片。请发送 /codex 切换到 Codex，然后重新发送生图需求。"
}

func (h *Handler) tryBeginChat(userID string) (time.Duration, bool) {
	now := time.Now()
	value, loaded := h.activeChats.LoadOrStore(userID, now)
	if !loaded {
		return 0, true
	}
	started, ok := value.(time.Time)
	if !ok {
		return 0, false
	}
	return now.Sub(started), false
}

func (h *Handler) endChat(userID string) {
	h.activeChats.Delete(userID)
}

// sendToNamedAgent sends the message to a specific agent and replies.
func (h *Handler) sendToNamedAgent(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, name, message, clientID string) {
	wait, ok := h.tryBeginChat(chatKey(client, msg.FromUserID))
	if !ok {
		log.Printf("[handler] agent %q is busy for %s, sending busy notice", name, msg.FromUserID)
		SendTextReply(ctx, client, msg.FromUserID, agentBusyReply(wait), msg.ContextToken, clientID)
		return
	}
	defer h.endChat(chatKey(client, msg.FromUserID))

	if shouldRedirectClaudeImageGeneration(name, message) {
		SendTextReply(ctx, client, msg.FromUserID, claudeImageGenerationReply(), msg.ContextToken, clientID)
		return
	}

	ctx, stopFeedback := startReplyFeedback(ctx, client, msg.FromUserID, msg.ContextToken, processingNoticeFor(message))
	defer stopFeedback()

	message = h.withPendingMediaContext(client, msg.FromUserID, message, name == defaultNonOwnerAgentName)
	ag, agErr := h.getAgent(ctx, name)
	if agErr != nil {
		log.Printf("[handler] agent %q not available: %v", name, agErr)
		reply := agentFailureReply(name, agErr)
		finishProcessingNotice(ctx)
		SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID)
		return
	}

	reply, elapsed, err := h.chatWithAgent(ctx, client, ag, name, msg.FromUserID, message)
	if err != nil {
		reply = agentFailureReply(name, err)
	}
	h.sendReplyWithMedia(ctx, client, msg, name, reply, clientID, elapsed)
}

// broadcastToAgents sends the message to multiple agents in parallel.
// Each reply is sent as a separate message with the agent name prefix.
func (h *Handler) broadcastToAgents(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, names []string, message string) {
	wait, ok := h.tryBeginChat(chatKey(client, msg.FromUserID))
	if !ok {
		log.Printf("[handler] broadcast is busy for %s, sending busy notice", msg.FromUserID)
		SendTextReply(ctx, client, msg.FromUserID, agentBusyReply(wait), msg.ContextToken, NewClientID())
		return
	}
	defer h.endChat(chatKey(client, msg.FromUserID))

	ctx, stopFeedback := startReplyFeedback(ctx, client, msg.FromUserID, msg.ContextToken, processingNoticeFor(message))
	defer stopFeedback()

	message = h.withPendingMediaContext(client, msg.FromUserID, message, slices.Contains(names, defaultNonOwnerAgentName))
	type result struct {
		name    string
		reply   string
		elapsed time.Duration
	}

	ch := make(chan result, len(names))

	for _, name := range names {
		go func(n string) {
			ag, err := h.getAgent(ctx, n)
			if err != nil {
				ch <- result{name: n, reply: agentFailureReply(n, err)}
				return
			}
			reply, elapsed, err := h.chatWithAgent(ctx, client, ag, n, msg.FromUserID, message)
			if err != nil {
				ch <- result{name: n, reply: agentFailureReply(n, err)}
				return
			}
			ch <- result{name: n, reply: reply, elapsed: elapsed}
		}(name)
	}

	// Send replies as they arrive
	for i := range names {
		r := <-ch
		reply := fmt.Sprintf("[%s] %s", r.name, r.reply)
		clientID := NewClientID()
		h.sendReplyWithMedia(ctx, client, msg, r.name, reply, clientID, r.elapsed)
		if i < len(names)-1 {
			refreshReplyTyping(ctx)
		}
	}
}

// sendReplyWithMedia sends a text reply and any extracted image URLs.
func (h *Handler) sendReplyWithMedia(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, agentName, reply, clientID string, elapsed time.Duration) {
	finishProcessingNotice(ctx)
	shared := agentName == defaultNonOwnerAgentName
	attachmentPaths := extractLocalAttachmentPaths(reply, !shared)
	var allowedRoots []string
	if len(attachmentPaths) > 0 {
		allowedRoots = h.allowedAttachmentRoots(agentName, msg.FromUserID)
	}

	var sentPaths []string
	var failedPaths []string
	for _, attachmentPath := range attachmentPaths {
		var err error
		if shared {
			var data []byte
			data, err = readSharedAttachment(attachmentPath, allowedRoots)
			if err == nil {
				err = sendMediaData(ctx, client, msg.FromUserID, filepath.Base(attachmentPath), attachmentPath, data, inferContentType(attachmentPath), msg.ContextToken)
			}
		} else if isAllowedAttachmentPath(attachmentPath, allowedRoots) {
			err = SendMediaFromPath(ctx, client, msg.FromUserID, attachmentPath, msg.ContextToken)
		} else {
			err = os.ErrPermission
		}
		if err != nil {
			log.Printf("[handler] failed to send attachment to %s: %v", msg.FromUserID, err)
			failedPaths = append(failedPaths, attachmentPath)
			continue
		}
		sentPaths = append(sentPaths, attachmentPath)
	}

	reply = rewriteReplyWithAttachmentResults(reply, sentPaths, failedPaths)

	if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, clientID, ReplyMeta{Agent: agentName, ElapsedMS: elapsed.Milliseconds(), RawMarkdown: true}); err != nil {
		log.Printf("[handler] failed to send reply to %s: %v", msg.FromUserID, err)
	}

	// Shared replies keep remote URLs in the text. Fetching them using the
	// bridge's network access would defeat the agent's network restrictions.
	if shared {
		return
	}
	for _, imgURL := range ExtractImageURLs(reply) {
		if err := SendMediaFromURL(ctx, client, msg.FromUserID, imgURL, msg.ContextToken); err != nil {
			log.Printf("[handler] failed to send image to %s: %v", msg.FromUserID, err)
		}
	}
}

func (h *Handler) allowedAttachmentRoots(agentName, userID string) []string {
	h.mu.RLock()
	agentDir := h.agentWorkDirs[agentName]
	codexHome := h.agentCodexHomes[agentName]
	ag := h.agents[agentName]
	h.mu.RUnlock()

	if agentName == defaultNonOwnerAgentName {
		roots := []string{userSandboxDir(userID)}
		if provider, ok := ag.(interface{ GeneratedImagesDir(string) string }); ok && codexHome != "" {
			dir := provider.GeneratedImagesDir(userID)
			if dir != "" && filepath.Dir(dir) == filepath.Join(codexHome, "generated_images") {
				roots = append(roots, dir)
			}
		}
		return roots
	}
	roots := []string{defaultAttachmentWorkspace(), defaultCodexGeneratedImagesRoot()}
	if agentDir != "" {
		roots = append(roots, agentDir)
	}
	if codexHome != "" {
		roots = append(roots, filepath.Join(codexHome, "generated_images"))
	}

	return roots
}

// prepareConversation applies the selected agent's scope before it can open a session.
func (h *Handler) prepareConversation(ag agent.Agent, agentName, userID string) error {
	if pa, ok := ag.(agent.PolicyAwareAgent); ok {
		policy := h.conversationPolicy(userID, agentName)
		if policy.Level != agent.SandboxFullAccess && policy.Cwd == "" {
			return fmt.Errorf("private workspace unavailable")
		}
		pa.SetConversationPolicy(userID, policy)
	} else if agentName == defaultNonOwnerAgentName {
		return fmt.Errorf("shared agent does not support workspace permissions")
	}
	if pa, ok := ag.(agent.PersonaAwareAgent); ok {
		pa.SetPersonaOverride(userID, h.personaOverrideForUser(userID, agentName))
	}
	return nil
}

// chatWithAgent runs a prepared conversation and resolves any quoted message.
func (h *Handler) chatWithAgent(ctx context.Context, client *ilink.Client, ag agent.Agent, agentName, userID, message string) (string, time.Duration, error) {
	if err := h.prepareConversation(ag, agentName, userID); err != nil {
		return "", 0, err
	}

	info := ag.Info()
	log.Printf("[handler] dispatching to agent (%s) for %s", info, userID)

	start := time.Now()
	reply, err := ag.Chat(ctx, userID, withQuotedContext(ctx, client, userID, message))
	elapsed := time.Since(start)

	if err != nil {
		log.Printf("[handler] agent error (%s, elapsed=%s): %v", info, elapsed, err)
		return "", elapsed, err
	}

	log.Printf("[handler] agent replied (%s, elapsed=%s): %q", info, elapsed, truncate(reply, 100))
	return reply, elapsed, nil
}

// The shared Codex instance also uses a private, read-only directory for owners.
func (h *Handler) conversationPolicy(userID, agentName string) agent.ConversationPolicy {
	owner := config.IsOwner(userID)
	if owner && agentName != defaultNonOwnerAgentName {
		return agent.ConversationPolicy{Level: agent.SandboxFullAccess}
	}

	h.mu.RLock()
	perm, ok := h.permissions[userID]
	h.mu.RUnlock()

	level := agent.SandboxReadOnly
	if !owner && ok && perm.Level == config.PermissionWorkspaceWrite {
		level = agent.SandboxWorkspaceWrite
	}
	dir := userSandboxDir(userID)
	return agent.ConversationPolicy{Level: level, Cwd: dir, WritableRoots: []string{dir}}
}

// sanitizeUserIDForPath turns an externally-supplied WeChat user ID into a
// safe directory name: keep only [A-Za-z0-9_-], cap the length, and append a
// hash suffix so two IDs that collide after sanitization stay separate.
func sanitizeUserIDForPath(userID string) string {
	var b strings.Builder
	for _, r := range userID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	clean := b.String()
	if len(clean) > 80 {
		clean = clean[:80]
	}
	sum := sha256.Sum256([]byte(userID))
	return clean + "-" + hex.EncodeToString(sum[:4])
}

// userSandboxDir returns (and lazily creates) the private directory a
// non-owner user's agent conversations are confined to.
func userSandboxDir(userID string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, ".weclaw", "workspaces", sanitizeUserIDForPath(userID))
	root, err := openPrivateRoot(dir, true)
	if err != nil {
		log.Printf("[handler] private workspace unavailable: %v", err)
		return ""
	}
	root.Close()
	return dir
}

// dailyLimit returns the configured per-day message cap for a non-owner user.
// Callers must hold h.mu (RLock or Lock).
func (h *Handler) dailyLimit(userID string) int {
	if perm, ok := h.permissions[userID]; ok && perm.DailyLimit > 0 {
		return perm.DailyLimit
	}
	return config.DefaultDailyMessageLimit
}

// consumeQuota reports whether userID may send one more message today,
// incrementing its counter if so. Owners are never limited. The counter is
// in-memory only and resets whenever the local date changes.
func (h *Handler) consumeQuota(userID string) bool {
	owner := config.IsOwner(userID)
	today := time.Now().Format("2006-01-02")

	var limit int
	if !owner {
		h.mu.RLock()
		limit = h.dailyLimit(userID)
		h.mu.RUnlock()
	}

	h.usageMu.Lock()
	defer h.usageMu.Unlock()
	u, ok := h.usage[userID]
	if !ok || u.date != today {
		u = &dailyUsage{date: today}
		h.usage[userID] = u
	}
	// Owners are still counted (for the permissions page's "today's usage"
	// display) but never blocked, regardless of count.
	if !owner && u.count >= limit {
		return false
	}
	u.count++
	return true
}

func quotaExceededReply() string {
	return "今日额度已用完，请明天再试。"
}

// switchUserAgent selects an agent for one user and persists that selection.
// nonOwner must be true when the caller is a non-owner user: the internal
// agent name (e.g. "codex-shared") must never appear in a reply a non-owner
// can see, and for non-owner this switch is message-level only — selectedAgent
// always pins non-owner to h.nonOwnerAgent regardless of what's stored here
// (see nonOwnerSwitchTarget's doc comment) — so the reply must not imply a
// persistent, user-scoped setting the way the owner's reply does.
func (h *Handler) switchUserAgent(ctx context.Context, userID, name string, nonOwner bool) string {
	ag, err := h.getAgent(ctx, name)
	if err != nil {
		log.Printf("[handler] failed to switch %s to %q: %v", userID, name, err)
		return agentFailureReply(name, err)
	}

	h.mu.Lock()
	old := h.defaultName
	if selected, ok := h.userAgents[userID]; ok {
		old = selected
	}
	h.userAgents[userID] = name
	h.agents[name] = ag
	h.mu.Unlock()

	if h.saveUserAgent != nil {
		if err := h.saveUserAgent(userID, name); err != nil {
			log.Printf("[handler] failed to save agent %q for %s: %v", name, userID, err)
		} else {
			log.Printf("[handler] saved agent %q for %s", name, userID)
		}
	}

	info := ag.Info()
	log.Printf("[handler] switched agent for %s: %s -> %s (%s)", userID, old, name, info)

	if nonOwner {
		display := name
		if display == defaultNonOwnerAgentName {
			display = "codex"
		}
		return fmt.Sprintf("已切换到 %s，仅对这条消息生效。", display)
	}
	return fmt.Sprintf("已切换到 %s，仅对当前微信用户生效。", name)
}

// resetDefaultSession resets the session for the agent selected by this user.
func (h *Handler) resetDefaultSession(ctx context.Context, userID string) string {
	name, ag, selected := h.selectedAgent(userID)
	if ag == nil && selected {
		var err error
		ag, err = h.getAgent(ctx, name)
		if err != nil {
			return agentFailureReply(name, err)
		}
	}
	if ag == nil {
		return "No agent running."
	}
	if err := h.prepareConversation(ag, name, userID); err != nil {
		return agentFailureReply(name, err)
	}
	displayName := ag.Info().Name
	sessionID, err := ag.ResetSession(ctx, userID)
	if err != nil {
		log.Printf("[handler] reset session failed for %s: %v", userID, err)
		return agentFailureReply(name, err)
	}
	if sessionID != "" {
		return fmt.Sprintf("已创建新的%s会话\n%s", displayName, sessionID)
	}
	return fmt.Sprintf("已创建新的%s会话", displayName)
}

// handleCwd updates the working directory of agents that use the owner workspace.
func (h *Handler) handleCwd(trimmed, userID string) string {
	arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "/cwd"))
	if arg == "" {
		// No path provided — show cwd info for this user's selected agent.
		name, ag, _ := h.selectedAgent(userID)
		if ag == nil {
			return fmt.Sprintf("agent: %s (not started)", name)
		}
		info := ag.Info()
		return fmt.Sprintf("cwd: (check agent config)\nagent: %s", info.Name)
	}

	// Expand ~ to home directory
	if arg == "~" {
		home, err := os.UserHomeDir()
		if err == nil {
			arg = home
		}
	} else if strings.HasPrefix(arg, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			arg = filepath.Join(home, arg[2:])
		}
	}

	// Resolve to absolute path
	absPath, err := filepath.Abs(arg)
	if err != nil {
		return fmt.Sprintf("Invalid path: %v", err)
	}

	// Verify directory exists
	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Sprintf("Path not found: %s", absPath)
	}
	if !info.IsDir() {
		return fmt.Sprintf("Not a directory: %s", absPath)
	}

	// The shared agent always starts in its dedicated directory.
	h.mu.RLock()
	agents := make(map[string]agent.Agent, len(h.agents))
	for name, ag := range h.agents {
		if name != defaultNonOwnerAgentName {
			agents[name] = ag
		}
	}
	h.mu.RUnlock()

	for name, ag := range agents {
		ag.SetCwd(absPath)
		log.Printf("[handler] updated cwd for agent %s: %s", name, absPath)
	}

	h.mu.Lock()
	for name := range agents {
		h.agentWorkDirs[name] = absPath
	}
	h.mu.Unlock()

	return fmt.Sprintf("cwd: %s", absPath)
}

// buildStatus returns a short status string showing this user's selected agent.
func (h *Handler) buildStatus(userID string, owner bool) string {
	h.mu.RLock()
	name := h.defaultName
	if selected, ok := h.userAgents[userID]; ok {
		name = selected
	}
	ag := h.agents[name]
	if !owner {
		perm, hasPerm := h.permissions[userID]
		limit := h.dailyLimit(userID)
		h.mu.RUnlock()
		return h.buildNonOwnerStatus(userID, ag, perm, hasPerm, limit)
	}
	defer h.mu.RUnlock()

	if name == "" {
		return "agent: none (echo mode)"
	}
	if ag == nil {
		return fmt.Sprintf("agent: %s (not started)", name)
	}
	info := ag.Info()
	return fmt.Sprintf("agent: %s\ntype: %s\nmodel: %s", name, info.Type, info.Model)
}

// buildNonOwnerStatus reports only what a non-owner user is allowed to see:
// the model name, their permission tier, and today's remaining quota — never
// internal agent type/command details or the fact that switching exists.
func (h *Handler) buildNonOwnerStatus(userID string, ag agent.Agent, perm config.UserPermission, hasPerm bool, limit int) string {
	model := "未知"
	if ag != nil {
		if m := ag.Info().Model; m != "" {
			model = m
		}
	}

	levelLabel := "只读"
	if hasPerm && perm.Level == config.PermissionWorkspaceWrite {
		levelLabel = "可读写"
	}

	today := time.Now().Format("2006-01-02")
	h.usageMu.Lock()
	used := 0
	if u, ok := h.usage[userID]; ok && u.date == today {
		used = u.count
	}
	h.usageMu.Unlock()
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}

	return fmt.Sprintf("模型: %s\n权限: %s\n今日剩余次数: %d/%d", model, levelLabel, remaining, limit)
}

func buildHelpText(owner bool) string {
	if !owner {
		return `Available commands:
/new or /clear - Start a new session
/info - Show current agent info
/help - Show this help message`
	}
	return `Available commands:
@agent or /agent - Switch agent for the current WeChat user
@agent msg or /agent msg - Send to a specific agent
@a @b msg - Broadcast to multiple agents
/clear - Start a new chat session
/new [dir] - Open a new iTerm2 window and enter terminal mode
/ls - List iTerm2 sessions, then reply with a number within 60 seconds
/use N - Switch to iTerm2 session N
/close N - Close iTerm2 session N
/codex /claude /agy - Launch in terminal mode (/codex /claude switch agent in chat mode)
/snap /key /exit - Screen capture, special keys, exit terminal mode
/cwd /path - Switch workspace directory
/info - Show current agent info
/help - Show this help message

Aliases: /cc(claude) /cx(codex) /cs(cursor) /km(kimi) /gm(gemini) /oc(openclaw) /ocd(opencode) /pi(pi) /cp(copilot) /dr(droid) /if(iflow) /kr(kiro) /qw(qwen)`
}

func extractText(msg ilink.WeixinMessage) string {
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeText && item.TextItem != nil {
			return item.TextItem.Text
		}
	}
	return ""
}

func logMessageMeta(botID string, msg ilink.WeixinMessage) {
	var itemTypes []string
	var fileName string
	var fileLen string
	var voicePlaytime int
	for _, item := range msg.ItemList {
		itemTypes = append(itemTypes, itemTypeName(item.Type))
		if item.Type == ilink.ItemTypeFile && item.FileItem != nil {
			fileName = item.FileItem.FileName
			fileLen = item.FileItem.Len
		}
		if item.Type == ilink.ItemTypeVoice && item.VoiceItem != nil {
			voicePlaytime = item.VoiceItem.Playtime
		}
	}
	log.Printf("[handler] meta bot=%s message_id=%d from=%s to=%s type=%s state=%s items=%s context=%s file_name=%q file_len=%q voice_playtime=%d",
		botID,
		msg.MessageID,
		msg.FromUserID,
		msg.ToUserID,
		messageTypeName(msg.MessageType),
		messageStateName(msg.MessageState),
		strings.Join(itemTypes, ","),
		shortToken(msg.ContextToken),
		fileName,
		fileLen,
		voicePlaytime,
	)
}

func messageTypeName(t int) string {
	switch t {
	case ilink.MessageTypeUser:
		return "user"
	case ilink.MessageTypeBot:
		return "bot"
	default:
		return fmt.Sprintf("%d", t)
	}
}

func messageStateName(state int) string {
	switch state {
	case ilink.MessageStateNew:
		return "new"
	case ilink.MessageStateGenerating:
		return "generating"
	case ilink.MessageStateFinish:
		return "finish"
	default:
		return fmt.Sprintf("%d", state)
	}
}

func itemTypeName(t int) string {
	switch t {
	case ilink.ItemTypeText:
		return "text"
	case ilink.ItemTypeImage:
		return "image"
	case ilink.ItemTypeVoice:
		return "voice"
	case ilink.ItemTypeFile:
		return "file"
	case ilink.ItemTypeVideo:
		return "video"
	default:
		return fmt.Sprintf("%d", t)
	}
}

func shortToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 14 {
		return token
	}
	return token[:6] + "..." + token[len(token)-6:]
}

func extractImage(msg ilink.WeixinMessage) *ilink.ImageItem {
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeImage && item.ImageItem != nil {
			return item.ImageItem
		}
	}
	return nil
}

func extractImages(msg ilink.WeixinMessage) []*ilink.ImageItem {
	var images []*ilink.ImageItem
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeImage && item.ImageItem != nil {
			images = append(images, item.ImageItem)
		}
	}
	return images
}

func extractVideo(msg ilink.WeixinMessage) *ilink.VideoItem {
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeVideo && item.VideoItem != nil {
			return item.VideoItem
		}
	}
	return nil
}

func extractFile(msg ilink.WeixinMessage) *ilink.FileItem {
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeFile && item.FileItem != nil {
			return item.FileItem
		}
	}
	return nil
}

func extractVoiceText(msg ilink.WeixinMessage) string {
	for _, item := range msg.ItemList {
		if item.Type == ilink.ItemTypeVoice && item.VoiceItem != nil && item.VoiceItem.Text != "" {
			return item.VoiceItem.Text
		}
	}
	return ""
}

// handleImageMessage downloads an image and forwards it to the agent for processing.
func (h *Handler) handleImageMessage(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, img *ilink.ImageItem) {
	if img == nil {
		return
	}
	h.handleImagesMessage(ctx, client, msg, []*ilink.ImageItem{img}, "", nil)
}

func (h *Handler) handleImagesMessage(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, images []*ilink.ImageItem, text string, sourceMsgs []ilink.WeixinMessage) (string, bool) {
	clientID := NewClientID()
	botID := client.BotID()
	log.Printf("[handler] bot=%s received %d image(s) from %s, downloading...", botID, len(images), msg.FromUserID)

	ctx, stopFeedback := startTyping(ctx, client, msg.FromUserID, msg.ContextToken, typingRefreshInterval)
	defer stopFeedback()

	var downloaded []*agent.ImageInput
	failedCount := 0
	for i, img := range images {
		if img == nil {
			failedCount++
			continue
		}
		data, err := downloadInboundImage(ctx, img)
		if err != nil {
			log.Printf("[handler] bot=%s failed to download image[%d] from %s: %v", botID, i, msg.FromUserID, err)
			failedCount++
			continue
		}

		mimeType := detectImageMime(data)
		log.Printf("[handler] bot=%s downloaded image[%d] from %s (%d bytes, %s)", botID, i, msg.FromUserID, len(data), mimeType)

		srcMsg := msg
		if i < len(sourceMsgs) {
			srcMsg = sourceMsgs[i]
		}
		if savedPath, err := saveInboundImage(defaultInboundImageDir(), msg.FromUserID, data); err != nil {
			log.Printf("[handler] bot=%s failed to save inbound image[%d] from %s: %v", botID, i, msg.FromUserID, err)
		} else {
			persistInboundMedia(botID, srcMsg, "image", filepath.Base(savedPath), savedPath, int64(len(data)))
		}

		if h.saveDir != "" {
			go h.handleImageSave(ctx, client, srcMsg, data)
		}

		downloaded = append(downloaded, &agent.ImageInput{
			MimeType: mimeType,
			Data:     data,
		})
	}

	if len(downloaded) == 0 {
		if text == "" {
			return "", true
		}
		if failedCount > 0 {
			return fmt.Sprintf("%s\n[注：同批次另有 %d 张图片下载失败]", text, failedCount), false
		}
		return text, false
	}

	h.contextTokens.Store(msg.FromUserID, msg.ContextToken)

	if !h.consumeQuota(msg.FromUserID) {
		finishProcessingNotice(ctx)
		if err := SendTextReply(ctx, client, msg.FromUserID, quotaExceededReply(), msg.ContextToken, clientID); err != nil {
			log.Printf("[handler] failed to send quota reply to %s: %v", msg.FromUserID, err)
		}
		return "", true
	}

	wait, ok := h.tryBeginChat(chatKey(client, msg.FromUserID))
	if !ok {
		log.Printf("[handler] image handling is busy for %s, sending busy notice", msg.FromUserID)
		finishProcessingNotice(ctx)
		SendTextReply(ctx, client, msg.FromUserID, agentBusyReply(wait), msg.ContextToken, clientID)
		return "", true
	}
	defer h.endChat(chatKey(client, msg.FromUserID))

	agentName, ag, selected := h.selectedAgent(msg.FromUserID)
	var err error
	if ag == nil && selected {
		ag, err = h.getAgent(ctx, agentName)
		if err != nil {
			log.Printf("[handler] bot=%s selected agent %q not available for image from %s: %v", botID, agentName, msg.FromUserID, err)
			finishProcessingNotice(ctx)
			SendTextReply(ctx, client, msg.FromUserID, agentFailureReply(agentName, err), msg.ContextToken, clientID)
			return "", true
		}
	}
	if ag == nil {
		log.Printf("[handler] bot=%s no agent ready, sending recovery notice for image from %s", botID, msg.FromUserID)
		finishProcessingNotice(ctx)
		SendTextReply(ctx, client, msg.FromUserID, agentRecoveringReply(), msg.ContextToken, clientID)
		return "", true
	}

	var prompt string
	if text != "" {
		prompt = withQuotedContext(ctx, client, msg.FromUserID, text)
		prompt = h.withPendingMediaContext(client, msg.FromUserID, prompt, agentName == defaultNonOwnerAgentName)
	} else if len(downloaded) == 1 && failedCount == 0 {
		prompt = "请识别并描述这张图片的内容。"
	} else {
		prompt = fmt.Sprintf("请按顺序识别并综合分析这 %d 张图片的内容。", len(downloaded))
	}
	if failedCount > 0 {
		prompt += fmt.Sprintf("\n[注：同批次另有 %d 张图片下载失败]", failedCount)
	}

	var reply string
	var elapsed time.Duration
	if len(downloaded) > 1 {
		if multiAg, ok := ag.(agent.MultiImageChatAgent); ok {
			if err := h.prepareConversation(ag, agentName, msg.FromUserID); err != nil {
				log.Printf("[handler] refused multi-image turn: %v", err)
				finishProcessingNotice(ctx)
				SendTextReply(ctx, client, msg.FromUserID, agentFailureReply(agentName, err), msg.ContextToken, clientID)
				return "", true
			}
			log.Printf("[handler] bot=%s sending %d images to agent via ChatWithImages for %s", botID, len(downloaded), msg.FromUserID)
			start := time.Now()
			reply, err = multiAg.ChatWithImages(ctx, msg.FromUserID, prompt, downloaded)
			elapsed = time.Since(start)
		} else if imgAgent, ok := ag.(agent.ImageChatAgent); ok {
			if err := h.prepareConversation(ag, agentName, msg.FromUserID); err != nil {
				log.Printf("[handler] refused image turn: %v", err)
				finishProcessingNotice(ctx)
				SendTextReply(ctx, client, msg.FromUserID, agentFailureReply(agentName, err), msg.ContextToken, clientID)
				return "", true
			}
			fallbackPrompt := fmt.Sprintf("%s\n[注：当前 agent 仅支持单图，已附上第 1 张，其余 %d 张未能传入]", prompt, len(downloaded)-1)
			log.Printf("[handler] bot=%s agent lacks MultiImageChatAgent, sending first image via ChatWithImage for %s", botID, msg.FromUserID)
			start := time.Now()
			reply, err = imgAgent.ChatWithImage(ctx, msg.FromUserID, fallbackPrompt, downloaded[0])
			elapsed = time.Since(start)
		} else {
			reply, elapsed, err = h.chatWithAgent(ctx, client, ag, agentName, msg.FromUserID, fmt.Sprintf("[用户发送了 %d 张图片，但当前 agent 不支持图片处理]", len(downloaded)))
		}
	} else if imgAgent, ok := ag.(agent.ImageChatAgent); ok {
		if err := h.prepareConversation(ag, agentName, msg.FromUserID); err != nil {
			log.Printf("[handler] refused image turn: %v", err)
			finishProcessingNotice(ctx)
			SendTextReply(ctx, client, msg.FromUserID, agentFailureReply(agentName, err), msg.ContextToken, clientID)
			return "", true
		}
		log.Printf("[handler] bot=%s sending image to agent via ChatWithImage for %s", botID, msg.FromUserID)
		start := time.Now()
		reply, err = imgAgent.ChatWithImage(ctx, msg.FromUserID, prompt, downloaded[0])
		elapsed = time.Since(start)
	} else {
		reply, elapsed, err = h.chatWithAgent(ctx, client, ag, agentName, msg.FromUserID, "[用户发送了一张图片，但当前 agent 不支持图片处理]")
	}
	if err != nil {
		reply = agentFailureReply(agentName, err)
	}

	h.sendReplyWithMedia(ctx, client, msg, agentName, reply, clientID, elapsed)
	return "", true
}

func (h *Handler) handleStoredMediaMessage(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, kind, fileName string, media *ilink.MediaInfo) {
	botID := client.BotID()
	log.Printf("[handler] bot=%s received %s from %s, downloading...", botID, kind, msg.FromUserID)

	if media == nil || (media.FullURL == "" && media.EncryptQueryParam == "") {
		log.Printf("[handler] bot=%s %s has no media info from %s", botID, kind, msg.FromUserID)
		return
	}
	data, err := DownloadMediaFromCDN(ctx, media, "")
	if err != nil {
		log.Printf("[handler] bot=%s failed to download %s from %s: %v", botID, kind, msg.FromUserID, err)
		return
	}

	contentType := inferInboundMediaContentType(kind, fileName)
	path, err := saveInboundMedia(defaultInboundMediaDir(kind), msg.FromUserID, kind, fileName, data, contentType)
	if err != nil {
		log.Printf("[handler] bot=%s failed to save inbound %s from %s: %v", botID, kind, msg.FromUserID, err)
		return
	}
	persistInboundMedia(botID, msg, kind, safeInboundMediaName(fileName, kind, contentType), path, int64(len(data)))

	h.contextTokens.Store(msg.FromUserID, msg.ContextToken)
	h.addPendingMedia(client, msg.FromUserID, pendingMedia{Kind: kind, Name: safeInboundMediaName(fileName, kind, contentType), Path: path})
	log.Printf("[handler] queued inbound %s from %s for next text instruction: %s", kind, msg.FromUserID, path)
}

func (h *Handler) addPendingMedia(client *ilink.Client, userID string, media pendingMedia) {
	key := chatKey(client, userID)
	value, _ := h.pendingMedia.LoadOrStore(key, []pendingMedia{})
	items := append(value.([]pendingMedia), media)
	h.pendingMedia.Store(key, items)
}

func (h *Handler) withPendingMediaContext(client *ilink.Client, userID, text string, shared bool) string {
	value, ok := h.pendingMedia.LoadAndDelete(chatKey(client, userID))
	if !ok {
		return text
	}
	items, ok := value.([]pendingMedia)
	if !ok || len(items) == 0 {
		return text
	}

	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\n用户刚才发送的附件如下，请只在本次需求需要时使用：\n")
	for _, item := range items {
		b.WriteString("- ")
		b.WriteString(mediaKindLabel(item.Kind))
		if item.Name != "" {
			b.WriteString("：")
			b.WriteString(item.Name)
		}
		path := item.Path
		if shared {
			var err error
			path, err = stageSharedInbound(userID, item)
			if err != nil {
				log.Printf("[handler] stage shared inbound: %v", err)
				b.WriteString("（无法放入当前工作目录）\n")
				continue
			}
		}
		b.WriteString("\n  本机路径：")
		b.WriteString(path)
		b.WriteByte('\n')
	}
	return b.String()
}

func saveInboundImage(dir, userID string, data []byte) (string, error) {
	pattern := time.Now().Format("20060102-150405.000") + "-" + safeFileToken(userID) + "-*" + detectImageExt(data)
	return writeUniqueMedia(dir, pattern, data)
}

func downloadInboundImage(ctx context.Context, img *ilink.ImageItem) ([]byte, error) {
	if img.URL != "" {
		data, _, err := downloadFile(ctx, img.URL)
		return data, err
	}
	if img.Media != nil && (img.Media.FullURL != "" || img.Media.EncryptQueryParam != "") {
		return DownloadMediaFromCDN(ctx, img.Media, img.AESKey)
	}
	return nil, errors.New("图片缺少下载地址")
}

func saveInboundMedia(dir, userID, kind, fileName string, data []byte, contentType string) (string, error) {
	ts := time.Now().Format("20060102-150405")
	name := safeInboundMediaName(fileName, kind, contentType)
	path, err := writeUniqueMedia(dir, fmt.Sprintf("%s-%s-*-%s", ts, safeFileToken(userID), name), data)
	if err == nil {
		log.Printf("[handler] saved inbound %s from %s to %s (%d bytes)", kind, userID, path, len(data))
	}
	return path, err
}

func writeUniqueMedia(dir, pattern string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	filePath := file.Name()
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		os.Remove(filePath)
		return "", errors.Join(err, closeErr)
	}
	return filePath, nil
}

func safeInboundMediaName(fileName, kind, contentType string) string {
	name := filepath.Base(strings.TrimSpace(fileName))
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = kind + inboundMediaExt(kind, contentType)
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name = strings.Trim(b.String(), "._")
	if name == "" {
		name = kind + inboundMediaExt(kind, contentType)
	}
	if filepath.Ext(name) == "" {
		name += inboundMediaExt(kind, contentType)
	}
	return name
}

func inferInboundMediaContentType(kind, fileName string) string {
	if fileName != "" {
		return inferContentType(fileName)
	}
	if kind == "video" {
		return "video/mp4"
	}
	return "application/octet-stream"
}

func inboundMediaExt(kind, contentType string) string {
	if contentType != "" {
		if ext := extensionByContentType(contentType); ext != "" {
			return ext
		}
	}
	if kind == "video" {
		return ".mp4"
	}
	return ".bin"
}

func extensionByContentType(contentType string) string {
	switch strings.ToLower(strings.Split(contentType, ";")[0]) {
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	}
	return ""
}

func mediaKindLabel(kind string) string {
	switch kind {
	case "video":
		return "视频"
	case "file":
		return "文件"
	default:
		return "媒体文件"
	}
}

func safeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	token := b.String()
	if len(token) > 24 {
		return token[len(token)-24:]
	}
	if token == "" {
		return "unknown"
	}
	return token
}

func detectImageMime(data []byte) string {
	if len(data) < 4 {
		return "image/jpeg"
	}
	if data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
		return "image/png"
	}
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg"
	}
	if data[0] == 0x47 && data[1] == 0x49 && data[2] == 0x46 {
		return "image/gif"
	}
	if len(data) >= 12 && data[0] == 0x52 && data[1] == 0x49 && data[8] == 0x57 && data[9] == 0x45 {
		return "image/webp"
	}
	return "image/jpeg"
}

func (h *Handler) archiveImage(data []byte) (string, error) {
	pattern := time.Now().Format("20060102-150405.000") + "-*" + detectImageExt(data)
	path, err := writeUniqueMedia(h.saveDir, pattern, data)
	if err != nil {
		return "", err
	}
	sidecar := fmt.Sprintf("---\nid: %s\n---\n", uuid.New().String())
	if err := os.WriteFile(path+".sidecar.md", []byte(sidecar), 0o644); err != nil {
		log.Printf("[handler] failed to write sidecar: %v", err)
	}
	return path, nil
}

func (h *Handler) handleImageSave(ctx context.Context, client *ilink.Client, msg ilink.WeixinMessage, data []byte) {
	path, err := h.archiveImage(data)
	reply := "Saved: " + filepath.Base(path)
	if err != nil {
		reply = fmt.Sprintf("Failed to save image: %v", err)
	}
	if err := SendTextReply(ctx, client, msg.FromUserID, reply, msg.ContextToken, NewClientID()); err != nil {
		log.Printf("[handler] failed to send image save reply: %v", err)
	}
}

func detectImageExt(data []byte) string {
	if len(data) < 4 {
		return ".bin"
	}
	// PNG: 89 50 4E 47
	if data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
		return ".png"
	}
	// JPEG: FF D8 FF
	if data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return ".jpg"
	}
	// GIF: 47 49 46
	if data[0] == 0x47 && data[1] == 0x49 && data[2] == 0x46 {
		return ".gif"
	}
	// WebP: 52 49 46 46 ... 57 45 42 50
	if len(data) >= 12 && data[0] == 0x52 && data[1] == 0x49 && data[8] == 0x57 && data[9] == 0x45 {
		return ".webp"
	}
	// BMP: 42 4D
	if data[0] == 0x42 && data[1] == 0x4D {
		return ".bmp"
	}
	return ".jpg" // default to jpg for WeChat images
}
