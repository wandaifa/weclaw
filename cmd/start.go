package cmd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/api"
	"github.com/fastclaw-ai/weclaw/config"
	"github.com/fastclaw-ai/weclaw/ilink"
	"github.com/fastclaw-ai/weclaw/messaging"
	"github.com/fastclaw-ai/weclaw/persona"
	"github.com/fastclaw-ai/weclaw/store"
	"github.com/fastclaw-ai/weclaw/terminal"
	"github.com/mdp/qrterminal/v3"
	"github.com/spf13/cobra"
)

var (
	foregroundFlag bool
	apiAddrFlag    string
)

func init() {
	startCmd.Flags().BoolVarP(&foregroundFlag, "foreground", "f", false, "Run in foreground (default is background)")
	startCmd.Flags().StringVar(&apiAddrFlag, "api-addr", "", "API server listen address (default 127.0.0.1:18011)")
	rootCmd.AddCommand(startCmd)
}

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the WeChat message bridge (auto-login if needed)",
	RunE:  runStart,
}

func runStart(cmd *cobra.Command, args []string) error {
	if !foregroundFlag {
		// Check if login is needed — if so, do it in foreground first, then daemon
		accounts, _ := ilink.LoadAllCredentials()
		if len(accounts) == 0 {
			fmt.Println("No WeChat accounts found, starting login...")
			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			_, err := doLogin(ctx)
			cancel()
			if err != nil {
				return fmt.Errorf("login failed: %w", err)
			}
		}
		if launchAgentInstalled() {
			return startLaunchAgent()
		}
		return runDaemon()
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := writePid(os.Getpid()); err != nil {
		log.Printf("Warning: failed to write pid file: %v", err)
	} else {
		defer os.Remove(pidFile())
	}

	// Load all accounts
	accounts, err := ilink.LoadAllCredentials()
	if err != nil {
		return fmt.Errorf("failed to load credentials: %w", err)
	}

	// No accounts — trigger login
	if len(accounts) == 0 {
		log.Println("No WeChat accounts found, starting login...")
		creds, err := doLogin(ctx)
		if err != nil {
			return fmt.Errorf("login failed: %w", err)
		}
		accounts = append(accounts, creds)
	}

	// Load config and auto-detect agents
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	if config.DetectAndConfigure(cfg) {
		if err := config.Save(cfg); err != nil {
			log.Printf("Warning: failed to save auto-detected config: %v", err)
		} else {
			path, _ := config.ConfigPath()
			log.Printf("Auto-detected agents saved to %s", path)
		}
	}

	// Log all available agents
	if len(cfg.Agents) > 0 {
		names := make([]string, 0, len(cfg.Agents))
		for name := range cfg.Agents {
			names = append(names, name)
		}
		log.Printf("Available agents: %v (default: %s)", names, cfg.DefaultAgent)
	}

	// Open message persistence. Best-effort: a failure here logs and
	// continues without it rather than blocking the whole bridge from starting.
	dbPath, err := store.DefaultPath()
	if err != nil {
		log.Printf("Warning: could not resolve message store path: %v", err)
	} else if msgStore, err := store.Open(dbPath); err != nil {
		log.Printf("Warning: failed to open message store at %s: %v", dbPath, err)
	} else {
		messaging.SetMessageStore(msgStore)
		defer msgStore.Close()
		log.Printf("Message store ready: %s", dbPath)
	}

	// Create handler with an agent factory for on-demand agent creation
	var configMu sync.Mutex

	// Daily media cleanup: runs once at startup, then every 24h. Best-effort
	// and non-blocking — a failure here must never stop message handling.
	go func() {
		runCleanup := func() {
			configMu.Lock()
			days := cfg.MediaRetention.WithDefaults().Days
			configMu.Unlock()
			deleted, err := messaging.CleanupExpiredMedia(days)
			if err != nil {
				log.Printf("[media-cleanup] completed with errors, deleted %d file(s): %v", deleted, err)
			} else if deleted > 0 {
				log.Printf("[media-cleanup] deleted %d expired media file(s) (retention: %d days)", deleted, days)
			}
		}
		runCleanup()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCleanup()
			}
		}
	}()
	personaDir, err := persona.Dir()
	if err != nil {
		return fmt.Errorf("resolve personas dir: %w", err)
	}
	if err := persona.EnsureDefault(personaDir); err != nil {
		return fmt.Errorf("seed default persona: %w", err)
	}
	realCodexHome := os.Getenv("CODEX_HOME")
	if realCodexHome == "" {
		if home, err := os.UserHomeDir(); err == nil {
			realCodexHome = filepath.Join(home, ".codex")
		}
	}
	codexSharedHome, err := ensureCodexSharedHome(realCodexHome)
	if err != nil {
		return fmt.Errorf("set up codex-shared home: %w", err)
	}
	log.Printf("codex-shared isolated home ready: %s", codexSharedHome)
	handler := messaging.NewHandler(
		func(ctx context.Context, name string) agent.Agent {
			return createAgentByName(ctx, cfg, name)
		},
		func(userID, name string) error {
			configMu.Lock()
			defer configMu.Unlock()
			if cfg.UserAgents == nil {
				cfg.UserAgents = make(map[string]string)
			}
			cfg.UserAgents[userID] = name
			return config.Save(cfg)
		},
	)
	if err := handler.SetMergeSettings(messageMergeSettings(cfg.MessageMerge.WithDefaults())); err != nil {
		return fmt.Errorf("invalid message merge settings: %w", err)
	}
	handler.SetUserAgents(cfg.UserAgents)
	handler.SetUserPermissions(cfg.UserPermissions)
	handler.SetAccessMode(cfg.AccessMode)
	projectProgressUsers := make(map[string]struct{}, len(cfg.ProjectProgress.AllowedUserIDs))
	for _, userID := range cfg.ProjectProgress.AllowedUserIDs {
		projectProgressUsers[userID] = struct{}{}
	}
	projectProgressMaxAge := time.Duration(cfg.ProjectProgress.MaxAgeHours) * time.Hour
	handler.SetProjectProgress(messaging.ProjectProgressSettings{
		SnapshotPath:   cfg.ProjectProgress.SnapshotPath,
		AllowedUserIDs: projectProgressUsers,
		MaxAge:         projectProgressMaxAge,
	})
	handler.SetPersonaDir(personaDir)
	handler.SetDefaultPersona(cfg.DefaultPersona)
	handler.SetUserPersonas(cfg.UserPersonas)
	nonOwnerDefaultAgent := cfg.NonOwnerDefaultAgent
	if nonOwnerDefaultAgent != "" && nonOwnerDefaultAgent != "claude" && nonOwnerDefaultAgent != "codex-shared" {
		log.Printf("Warning: config non_owner_default_agent must be \"claude\" or \"codex-shared\", got %q; falling back to default", nonOwnerDefaultAgent)
		nonOwnerDefaultAgent = ""
	}
	handler.SetNonOwnerDefaultAgent(nonOwnerDefaultAgent)
	handler.SetAllowNonOwnerAgentSwitch(cfg.AllowNonOwnerAgentSwitch)

	terminalStatePath, err := terminal.DefaultStatePath()
	if err != nil {
		return fmt.Errorf("resolve terminal state path: %w", err)
	}
	terminalMgr := terminal.NewManager(terminal.NewBridgeClient(""), terminalStatePath)
	handler.SetTerminalManager(terminalMgr)

	// Populate agent metas for /status
	var metas []messaging.AgentMeta
	workDirs := make(map[string]string, len(cfg.Agents))
	codexHomes := make(map[string]string, len(cfg.Agents))
	for name, agCfg := range cfg.Agents {
		command := agCfg.Command
		if agCfg.Type == "http" {
			command = agCfg.Endpoint
		}
		metas = append(metas, messaging.AgentMeta{
			Name:    name,
			Type:    agCfg.Type,
			Command: command,
			Model:   agCfg.Model,
		})
		if agCfg.Cwd != "" {
			workDirs[name] = agCfg.Cwd
		}
		if agCfg.Type == "acp" {
			if home := agCfg.Env["CODEX_HOME"]; home != "" {
				codexHomes[name] = home
			}
		}
	}
	handler.SetAgentMetas(metas)
	handler.SetAgentWorkDirs(workDirs)
	handler.SetAgentCodexHomes(codexHomes)

	// Load custom aliases from agent configs
	handler.SetCustomAliases(config.BuildAliasMap(cfg.Agents))

	// Set save directory for images/files if configured
	if cfg.SaveDir != "" {
		handler.SetSaveDir(cfg.SaveDir)
		log.Printf("Image save directory: %s", cfg.SaveDir)
	}

	// Start default agent initialization in background so monitors can start immediately
	go func() {
		if cfg.DefaultAgent == "" {
			log.Println("No default agent configured, staying in echo mode")
			return
		}
		for attempt := 1; ; attempt++ {
			log.Printf("Initializing default agent %q in background (attempt %d)...", cfg.DefaultAgent, attempt)
			ag := createAgentByName(ctx, cfg, cfg.DefaultAgent)
			if ag != nil {
				handler.SetDefaultAgent(cfg.DefaultAgent, ag)
				return
			}
			log.Printf("Failed to initialize default agent %q, will retry in 30s", cfg.DefaultAgent)

			timer := time.NewTimer(30 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()

	// Start account monitors and expose hot reload through the local API.
	log.Printf("Starting message bridge for %d account(s)...", len(accounts))
	accountManager := newAccountManager(ctx, handler)
	initialAccounts, err := accountManager.Reload(accounts)
	if err != nil {
		return fmt.Errorf("start account monitors: %w", err)
	}

	// Resolve API addr: flag > env/config > default
	apiAddr := cfg.APIAddr // already includes env override from loadEnv
	if apiAddrFlag != "" {
		apiAddr = apiAddrFlag
	}
	apiServer := api.NewServer(initialAccounts.Clients, apiAddr)
	apiServer.SetMessageMergeProvider(func() api.MessageMergeSettings {
		return apiMessageMergeSettings(handler.MergeSettings())
	})
	apiServer.SetMessageMergeController(func(_ context.Context, settings api.MessageMergeSettings) (api.MessageMergeSettings, error) {
		merge := messaging.MergeSettings{
			IdleDelay:   time.Duration(settings.IdleSeconds) * time.Second,
			MaxWait:     time.Duration(settings.MaxWaitSeconds) * time.Second,
			MaxMessages: settings.MaxMessages,
			MaxChars:    settings.MaxChars,
		}
		if err := handler.SetMergeSettings(merge); err != nil {
			return api.MessageMergeSettings{}, err
		}
		configMu.Lock()
		defer configMu.Unlock()
		cfg.MessageMerge = config.MessageMergeConfig{
			IdleSeconds: settings.IdleSeconds, MaxWaitSeconds: settings.MaxWaitSeconds,
			MaxMessages: settings.MaxMessages, MaxChars: settings.MaxChars,
		}
		if err := config.Save(cfg); err != nil {
			return api.MessageMergeSettings{}, err
		}
		return apiMessageMergeSettings(handler.MergeSettings()), nil
	})
	apiServer.SetMediaRetentionProvider(func() api.MediaRetentionSettings {
		configMu.Lock()
		defer configMu.Unlock()
		return api.MediaRetentionSettings{Days: cfg.MediaRetention.WithDefaults().Days}
	})
	apiServer.SetMediaRetentionController(func(_ context.Context, settings api.MediaRetentionSettings) (api.MediaRetentionSettings, error) {
		configMu.Lock()
		defer configMu.Unlock()
		cfg.MediaRetention = config.MediaRetentionConfig{Days: settings.Days}
		if err := config.Save(cfg); err != nil {
			return api.MediaRetentionSettings{}, err
		}
		return api.MediaRetentionSettings{Days: cfg.MediaRetention.Days}, nil
	})
	apiServer.SetAccessModeProvider(func() api.AccessModeSettings {
		return api.AccessModeSettings{Mode: string(handler.AccessMode())}
	})
	apiServer.SetAccessModeController(func(_ context.Context, settings api.AccessModeSettings) (api.AccessModeSettings, error) {
		mode, err := config.ParseAccessMode(settings.Mode)
		if err != nil {
			return api.AccessModeSettings{}, err
		}
		configMu.Lock()
		cfg.AccessMode = mode
		saveErr := config.Save(cfg)
		configMu.Unlock()
		if saveErr != nil {
			return api.AccessModeSettings{}, saveErr
		}
		handler.SetAccessMode(mode)
		return api.AccessModeSettings{Mode: string(mode)}, nil
	})
	apiServer.SetNonOwnerRoutingProvider(func() api.NonOwnerRoutingSettings {
		defaultAgent := handler.NonOwnerDefaultAgent()
		if defaultAgent == "" {
			defaultAgent = "codex-shared"
		}
		return api.NonOwnerRoutingSettings{DefaultAgent: defaultAgent, AllowSwitch: handler.AllowNonOwnerAgentSwitch()}
	})
	apiServer.SetNonOwnerRoutingController(func(_ context.Context, settings api.NonOwnerRoutingSettings) (api.NonOwnerRoutingSettings, error) {
		if settings.DefaultAgent != "claude" && settings.DefaultAgent != "codex-shared" {
			return api.NonOwnerRoutingSettings{}, fmt.Errorf("default_agent must be \"claude\" or \"codex-shared\", got %q", settings.DefaultAgent)
		}
		configMu.Lock()
		cfg.NonOwnerDefaultAgent = settings.DefaultAgent
		cfg.AllowNonOwnerAgentSwitch = settings.AllowSwitch
		saveErr := config.Save(cfg)
		configMu.Unlock()
		if saveErr != nil {
			return api.NonOwnerRoutingSettings{}, saveErr
		}
		handler.SetNonOwnerDefaultAgent(settings.DefaultAgent)
		handler.SetAllowNonOwnerAgentSwitch(settings.AllowSwitch)
		return settings, nil
	})
	// modelConfigurableAgents lists every agent name the 18022 admin panel can
	// change the model/reasoning-effort for. codex is owner-only;
	// codex-shared is the isolated instance non-owner defaults to, and claude
	// is the one real claude instance shared by owner and (when switched to)
	// non-owner alike -- changing it here affects both.
	modelConfigurableAgents := []string{"codex", "codex-shared", "claude"}
	validReasoningEfforts := map[string]bool{"": true, "none": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true, "ultra": true}
	apiServer.SetAgentModelProvider(func() api.AgentModelSettingsResponse {
		configMu.Lock()
		defer configMu.Unlock()
		agents := make(map[string]api.AgentModelSettings, len(modelConfigurableAgents))
		for _, name := range modelConfigurableAgents {
			agCfg := cfg.Agents[name]
			agents[name] = api.AgentModelSettings{Model: agCfg.Model, ModelReasoningEffort: agCfg.ModelReasoningEffort}
		}
		return api.AgentModelSettingsResponse{Agents: agents}
	})
	apiServer.SetAgentModelController(func(_ context.Context, req api.AgentModelUpdateRequest) (api.AgentModelSettingsResponse, error) {
		isConfigurable := false
		for _, name := range modelConfigurableAgents {
			if req.Agent == name {
				isConfigurable = true
				break
			}
		}
		if !isConfigurable {
			return api.AgentModelSettingsResponse{}, fmt.Errorf("agent must be one of %v, got %q", modelConfigurableAgents, req.Agent)
		}
		if req.Agent == "claude" && req.ModelReasoningEffort != "" {
			return api.AgentModelSettingsResponse{}, fmt.Errorf("claude has no model_reasoning_effort concept, must be empty")
		}
		if !validReasoningEfforts[req.ModelReasoningEffort] {
			return api.AgentModelSettingsResponse{}, fmt.Errorf("model_reasoning_effort must be one of none/low/medium/high/xhigh/max/ultra (or empty), got %q", req.ModelReasoningEffort)
		}
		configMu.Lock()
		agCfg, ok := cfg.Agents[req.Agent]
		if !ok {
			configMu.Unlock()
			return api.AgentModelSettingsResponse{}, fmt.Errorf("agent %q is not configured", req.Agent)
		}
		agCfg.Model = req.Model
		agCfg.ModelReasoningEffort = req.ModelReasoningEffort
		cfg.Agents[req.Agent] = agCfg
		saveErr := config.Save(cfg)
		configMu.Unlock()
		if saveErr != nil {
			return api.AgentModelSettingsResponse{}, saveErr
		}
		if err := handler.SetAgentModelConfig(req.Agent, req.Model, req.ModelReasoningEffort); err != nil {
			return api.AgentModelSettingsResponse{}, err
		}
		agents := make(map[string]api.AgentModelSettings, len(modelConfigurableAgents))
		configMu.Lock()
		for _, name := range modelConfigurableAgents {
			agCfg := cfg.Agents[name]
			agents[name] = api.AgentModelSettings{Model: agCfg.Model, ModelReasoningEffort: agCfg.ModelReasoningEffort}
		}
		configMu.Unlock()
		return api.AgentModelSettingsResponse{Agents: agents}, nil
	})
	apiServer.SetPermissionsProvider(func() []api.UserPermissionInfo {
		infos := make([]api.UserPermissionInfo, 0)
		for _, ownerID := range config.OwnerUserIDs() {
			infos = append(infos, api.UserPermissionInfo{UserID: ownerID, Level: "full_access", IsOwner: true})
		}
		for _, perm := range handler.PermissionsSnapshot() {
			infos = append(infos, api.UserPermissionInfo{
				UserID: perm.UserID, Level: string(perm.Level), DailyLimit: perm.DailyLimit, Blocked: perm.Blocked,
				Persona: perm.Persona,
			})
		}
		return infos
	})
	apiServer.SetPermissionController(func(_ context.Context, req api.PermissionSetRequest) (api.UserPermissionInfo, error) {
		if config.IsOwner(req.UserID) {
			return api.UserPermissionInfo{}, fmt.Errorf("cannot set permission for the owner")
		}
		level, err := config.ParsePermissionLevel(req.Level)
		if err != nil {
			return api.UserPermissionInfo{}, err
		}

		configMu.Lock()
		if cfg.UserPermissions == nil {
			cfg.UserPermissions = make(map[string]config.UserPermission)
		}
		// Preserve any existing Blocked flag: saving level/quota here must
		// never clobber a block set through the separate block endpoint.
		blocked := cfg.UserPermissions[req.UserID].Blocked
		perm := config.UserPermission{Level: level, DailyLimit: req.DailyLimit, Blocked: blocked}
		cfg.UserPermissions[req.UserID] = perm
		saveErr := config.Save(cfg)
		userPersona := cfg.UserPersonas[req.UserID]
		configMu.Unlock()
		if saveErr != nil {
			return api.UserPermissionInfo{}, saveErr
		}

		handler.SetUserPermission(req.UserID, perm)
		return api.UserPermissionInfo{UserID: req.UserID, Level: string(level), DailyLimit: req.DailyLimit, Blocked: blocked, Persona: userPersona}, nil
	})
	apiServer.SetPermissionBlockController(func(_ context.Context, req api.PermissionBlockRequest) (api.UserPermissionInfo, error) {
		if config.IsOwner(req.UserID) {
			return api.UserPermissionInfo{}, fmt.Errorf("cannot block the owner")
		}

		configMu.Lock()
		if cfg.UserPermissions == nil {
			cfg.UserPermissions = make(map[string]config.UserPermission)
		}
		perm := cfg.UserPermissions[req.UserID]
		if perm.Level == "" {
			perm.Level = config.PermissionReadOnly
		}
		perm.Blocked = req.Blocked
		cfg.UserPermissions[req.UserID] = perm
		saveErr := config.Save(cfg)
		configMu.Unlock()
		if saveErr != nil {
			return api.UserPermissionInfo{}, saveErr
		}

		handler.SetUserPermission(req.UserID, perm)
		return api.UserPermissionInfo{UserID: req.UserID, Level: string(perm.Level), DailyLimit: perm.DailyLimit, Blocked: perm.Blocked}, nil
	})
	apiServer.SetPersonasProvider(func() ([]api.PersonaInfo, error) {
		list, err := persona.List(personaDir)
		if err != nil {
			return nil, err
		}
		infos := make([]api.PersonaInfo, 0, len(list))
		for _, p := range list {
			infos = append(infos, api.PersonaInfo{Name: p.Name, Text: p.Text})
		}
		return infos, nil
	})
	apiServer.SetPersonaSaveController(func(_ context.Context, req api.PersonaSaveRequest) (api.PersonaInfo, error) {
		if err := persona.Save(personaDir, req.Name, req.Text); err != nil {
			return api.PersonaInfo{}, err
		}
		return api.PersonaInfo{Name: req.Name, Text: req.Text}, nil
	})
	apiServer.SetPersonaDeleteController(func(_ context.Context, req api.PersonaDeleteRequest) error {
		return persona.Delete(personaDir, req.Name)
	})
	apiServer.SetPermissionPersonaController(func(_ context.Context, req api.PermissionPersonaRequest) (api.UserPermissionInfo, error) {
		if config.IsOwner(req.UserID) {
			return api.UserPermissionInfo{}, fmt.Errorf("cannot set persona for the owner")
		}
		configMu.Lock()
		if cfg.UserPersonas == nil {
			cfg.UserPersonas = make(map[string]string)
		}
		if req.Persona == "" {
			delete(cfg.UserPersonas, req.UserID)
		} else {
			cfg.UserPersonas[req.UserID] = req.Persona
		}
		saveErr := config.Save(cfg)
		existing := cfg.UserPermissions[req.UserID]
		configMu.Unlock()
		if saveErr != nil {
			return api.UserPermissionInfo{}, saveErr
		}

		handler.SetUserPersona(req.UserID, req.Persona)
		return api.UserPermissionInfo{
			UserID: req.UserID, Level: string(existing.Level), DailyLimit: existing.DailyLimit,
			Blocked: existing.Blocked, Persona: req.Persona,
		}, nil
	})
	apiServer.SetUsageProvider(func() []api.UsageInfo {
		entries := handler.UsageSnapshot()
		usage := make([]api.UsageInfo, 0, len(entries))
		for _, e := range entries {
			usage = append(usage, api.UsageInfo{UserID: e.UserID, Date: e.Date, Count: e.Count, Limit: e.Limit})
		}
		return usage
	})
	apiServer.SetAccountStatusProvider(func() []api.AccountStatus {
		saved, err := ilink.LoadAccounts()
		if err != nil {
			return accountManager.Statuses()
		}
		loaded := make(map[string]string)
		for _, status := range accountManager.Statuses() {
			loaded[status.BotID] = status.Status
		}
		statuses := make([]api.AccountStatus, 0, len(saved))
		for _, account := range saved {
			status := loaded[account.BotID]
			if account.Disabled {
				status = "disabled"
			} else if status == "" {
				status = "starting"
			}
			statuses = append(statuses, api.AccountStatus{BotID: account.BotID, ILinkUserID: account.ILinkUserID, Status: status})
		}
		return statuses
	})
	apiServer.SetAccountStateController(func(ctx context.Context, botID string, disabled bool) (api.AccountReloadResult, error) {
		accounts, err := ilink.LoadAccounts()
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		found := false
		for _, account := range accounts {
			if account.BotID == botID {
				found = true
				break
			}
		}
		if !found {
			return api.AccountReloadResult{}, fmt.Errorf("bot_id %q is not saved locally", botID)
		}
		if err := ilink.SetAccountDisabled(botID, disabled); err != nil {
			return api.AccountReloadResult{}, err
		}
		credentials, err := ilink.LoadAllCredentials()
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		result, err := accountManager.Reload(credentials)
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		return api.AccountReloadResult{Clients: result.Clients, Added: result.Added, Replaced: result.Replaced}, nil
	})
	apiServer.SetAccountRemoveController(func(ctx context.Context, botID string) (api.AccountReloadResult, error) {
		if err := ilink.RemoveAccount(botID); err != nil {
			return api.AccountReloadResult{}, err
		}
		credentials, err := ilink.LoadAllCredentials()
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		result, err := accountManager.Reload(credentials)
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		return api.AccountReloadResult{Clients: result.Clients, Added: result.Added, Replaced: result.Replaced}, nil
	})
	apiServer.SetDeletedAccountsProvider(ilink.LoadDeletedAccounts)
	apiServer.SetAccountReloader(func(context.Context) (api.AccountReloadResult, error) {
		credentials, err := ilink.LoadAllCredentials()
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		result, err := accountManager.Reload(credentials)
		if err != nil {
			return api.AccountReloadResult{}, err
		}
		return api.AccountReloadResult{
			Clients:  result.Clients,
			Added:    result.Added,
			Replaced: result.Replaced,
		}, nil
	})
	apiServer.SetTerminalResultController(terminalResultController(ctx, terminalMgr, accountManager.clients))
	go func() {
		if err := apiServer.Run(ctx); err != nil {
			log.Printf("API server error: %v", err)
		}
	}()

	accountManager.Wait()
	handler.WaitForDrain(5 * time.Second)
	log.Println("All monitors stopped")
	return nil
}

func terminalResultController(serviceCtx context.Context, terminalMgr *terminal.Manager, currentClients func() []*ilink.Client) api.TerminalResultController {
	sendTerminalText := func(ctx context.Context, clients []*ilink.Client, botID, userID, text string) error {
		client, err := ilink.SelectClient(clients, botID)
		if err != nil {
			return err
		}
		contextToken, tokenErr := messaging.LatestInboundContextToken(ctx, client.BotID(), userID)
		if tokenErr != nil {
			log.Printf("[terminal] load owner reply context failed: %v", tokenErr)
			contextToken = ""
		}
		return messaging.SendTextReply(ctx, client, userID, text, contextToken, "", messaging.ReplyMeta{Agent: "terminal", RawMarkdown: true})
	}
	sendNotice := func(ctx context.Context, botID, userID, text string) error {
		return sendTerminalText(ctx, currentClients(), botID, userID, text)
	}
	go terminalMgr.RunCodexReminders(serviceCtx, sendNotice)
	return func(ctx context.Context, clients []*ilink.Client, req terminal.ResultNotification) (string, error) {
		if req.Source == "codex" {
			queued := terminalMgr.QueueCodexStop(serviceCtx, req, func(ctx context.Context, botID, userID string) error {
				err := sendTerminalText(ctx, clients, botID, userID, messaging.FormatTerminalResult(req))
				if err == nil {
					log.Printf("[terminal] reply sent time_ms=%d request=%.8s", time.Now().UnixMilli(), req.RequestID)
				}
				return err
			})
			if queued {
				return "accepted", nil
			}
			return "ignored", nil
		}
		if req.Source == "codex-submit" || req.Source == "codex-cancel" {
			accepted, err := terminalMgr.HandleCodexInput(serviceCtx, req, sendNotice)
			if err != nil {
				return "", err
			}
			if accepted {
				return "accepted", nil
			}
			return "ignored", nil
		}
		botID, userID, ok := terminalMgr.LookupBoundOwner(req.SessionID)
		if !ok {
			return "ignored", nil
		}
		return "sent", sendTerminalText(ctx, clients, botID, userID, messaging.FormatTerminalResult(req))
	}
}

// runMonitorWithRestart runs a monitor with automatic restart on failure.
func runMonitorWithRestart(ctx context.Context, creds *ilink.Credentials, handler *messaging.Handler, setStatus func(string)) {
	const maxRestartDelay = 30 * time.Second
	restartDelay := 3 * time.Second

	for {
		log.Printf("[%s] Starting monitor...", creds.ILinkBotID)
		setStatus("active")

		client := ilink.NewClient(creds)
		monitor, err := ilink.NewMonitor(client, handler.HandleMessage)
		if err != nil {
			log.Printf("[%s] Failed to create monitor: %v", creds.ILinkBotID, err)
		} else {
			err = monitor.Run(ctx)
		}

		// If context is cancelled, exit
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ilink.ErrSessionExpired) {
			setStatus("expired")
			log.Printf("[%s] Monitor stopped because its WeChat session expired; other accounts remain online.", creds.ILinkBotID)
			return
		}

		log.Printf("[%s] Monitor stopped: %v, restarting in %s", creds.ILinkBotID, err, restartDelay)
		select {
		case <-time.After(restartDelay):
		case <-ctx.Done():
			return
		}

		// Exponential backoff for restarts, capped
		restartDelay *= 2
		if restartDelay > maxRestartDelay {
			restartDelay = maxRestartDelay
		}
	}
}

func messageMergeSettings(cfg config.MessageMergeConfig) messaging.MergeSettings {
	return messaging.MergeSettings{
		IdleDelay:   time.Duration(cfg.IdleSeconds) * time.Second,
		MaxWait:     time.Duration(cfg.MaxWaitSeconds) * time.Second,
		MaxMessages: cfg.MaxMessages,
		MaxChars:    cfg.MaxChars,
	}
}

func apiMessageMergeSettings(settings messaging.MergeSettings) api.MessageMergeSettings {
	return api.MessageMergeSettings{
		IdleSeconds: int(settings.IdleDelay / time.Second), MaxWaitSeconds: int(settings.MaxWait / time.Second),
		MaxMessages: settings.MaxMessages, MaxChars: settings.MaxChars,
	}
}

// createAgentByName creates and starts an agent by its config name.
// Returns nil if the agent is not configured or fails to start.
func createAgentByName(ctx context.Context, cfg *config.Config, name string) agent.Agent {
	agCfg, ok := cfg.Agents[name]
	if !ok {
		log.Printf("[agent] %q not found in config", name)
		return nil
	}

	restricted := name == "codex-shared"
	if restricted {
		sharedHome := filepath.Join(weclawDir(), "codex-shared-home")
		var err error
		agCfg, err = sharedCodexConfig(agCfg, sharedHome)
		if err != nil {
			log.Printf("[agent] cannot start isolated codex-shared: %v", err)
			return nil
		}
	}

	switch agCfg.Type {
	case "acp":
		ag := agent.NewACPAgent(agent.ACPAgentConfig{
			RestrictToWorkspace:  restricted,
			Command:              agCfg.Command,
			Args:                 agCfg.Args,
			Cwd:                  agCfg.Cwd,
			Env:                  agCfg.Env,
			Model:                agCfg.Model,
			ModelReasoningEffort: agCfg.ModelReasoningEffort,
			SystemPrompt:         agCfg.SystemPrompt,
		})
		if err := ag.Start(ctx); err != nil {
			log.Printf("[agent] failed to start ACP agent %q: %v", name, err)
			return nil
		}
		log.Printf("[agent] started ACP agent: %s (command=%s, type=%s, model=%s)", name, agCfg.Command, agCfg.Type, agCfg.Model)
		return ag
	case "cli":
		ag := agent.NewCLIAgent(agent.CLIAgentConfig{
			Name:         name,
			Command:      agCfg.Command,
			Args:         agCfg.Args,
			Cwd:          agCfg.Cwd,
			Env:          agCfg.Env,
			Model:        agCfg.Model,
			SystemPrompt: agCfg.SystemPrompt,
			SessionsPath: filepath.Join(weclawDir(), "sessions.json"),
		})
		log.Printf("[agent] created CLI agent: %s (command=%s, type=%s, model=%s)", name, agCfg.Command, agCfg.Type, agCfg.Model)
		return ag
	case "http":
		if agCfg.Endpoint == "" {
			log.Printf("[agent] HTTP agent %q has no endpoint", name)
			return nil
		}
		ag := agent.NewHTTPAgent(agent.HTTPAgentConfig{
			Endpoint:     agCfg.Endpoint,
			APIKey:       agCfg.APIKey,
			Headers:      agCfg.Headers,
			Model:        agCfg.Model,
			SystemPrompt: agCfg.SystemPrompt,
			MaxHistory:   agCfg.MaxHistory,
		})
		log.Printf("[agent] created HTTP agent: %s (endpoint=%s, model=%s)", name, agCfg.Endpoint, agCfg.Model)
		return ag
	default:
		log.Printf("[agent] unknown type %q for %q", agCfg.Type, name)
		return nil
	}
}

// doLogin runs the interactive QR login flow and returns credentials.
func doLogin(ctx context.Context) (*ilink.Credentials, error) {
	return doLoginWithOptions(ctx, resolveLoginVerifyPin(false))
}

func resolveLoginVerifyPin(flag bool) bool {
	if flag {
		return true
	}
	v := strings.TrimSpace(strings.ToLower(os.Getenv("WECLAW_VERIFY_PIN")))
	return v == "1" || v == "true"
}

func doLoginWithOptions(ctx context.Context, verifyPin bool) (*ilink.Credentials, error) {
	const maxQRRefreshCount = 3

	for attempt := 1; attempt <= maxQRRefreshCount; attempt++ {
		if attempt == 1 {
			fmt.Println("Fetching QR code...")
		} else {
			fmt.Printf("\nRefreshing QR code (%d/%d)...\n", attempt, maxQRRefreshCount)
		}
		qr, err := ilink.FetchQRCodeWithOptions(ctx, ilink.QRLoginOptions{
			VerifyPin: verifyPin,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to fetch QR code: %w", err)
		}

		displayLoginQR(qr.QRCodeImgContent)

		lastStatus := ""
		creds, err := ilink.PollQRStatusWithOptions(ctx, qr.QRCode, ilink.PollQROptions{
			OnStatus: func(status string) {
				if status == lastStatus {
					return
				}
				lastStatus = status
				switch status {
				case "scaned", "scaned_but_redirect":
					fmt.Println("QR code scanned! Please confirm on your phone.")
				case "confirmed":
					fmt.Println("Login confirmed!")
				case "expired":
					fmt.Println("QR code expired.")
				case "verify_code_blocked":
					fmt.Println("Too many incorrect PIN attempts.")
				case "binded_redirect":
					fmt.Println("This bot is already connected to WeClaw; keeping existing credentials.")
				}
			},
			PromptVerifyCode: promptLoginVerifyCode,
		})
		if err == nil {
			if err := ilink.SaveCredentials(creds); err != nil {
				return nil, fmt.Errorf("failed to save credentials: %w", err)
			}
			if err := ilink.MarkLoginWelcomePending(creds.ILinkBotID, creds.ILinkUserID); err != nil {
				log.Printf("Failed to prepare login welcome for %s: %v", creds.ILinkBotID, err)
			} else {
				fmt.Println("Welcome message will be sent after your first message to the bot.")
			}

			dir, _ := ilink.CredentialsPath()
			fmt.Printf("\nLogin successful! Credentials saved to %s\n", dir)
			fmt.Printf("Bot ID: %s\n\n", creds.ILinkBotID)
			return creds, nil
		}
		if errors.Is(err, ilink.ErrAlreadyConnected) {
			return nil, err
		}
		if errors.Is(err, ilink.ErrQRExpired) || errors.Is(err, ilink.ErrVerifyCodeBlocked) {
			if attempt < maxQRRefreshCount {
				continue
			}
			return nil, fmt.Errorf("login stopped after %d QR attempts: %w", maxQRRefreshCount, err)
		}
		return nil, err
	}
	return nil, fmt.Errorf("QR login failed")
}

func displayLoginQR(qrContent string) {
	fmt.Println("\nScan this QR code with WeChat:")
	fmt.Println()
	qrterminal.GenerateWithConfig(qrContent, qrterminal.Config{
		Level:          qrterminal.L,
		Writer:         os.Stdout,
		HalfBlocks:     true,
		BlackChar:      qrterminal.BLACK_BLACK,
		WhiteBlackChar: qrterminal.WHITE_BLACK,
		WhiteChar:      qrterminal.WHITE_WHITE,
		BlackWhiteChar: qrterminal.BLACK_WHITE,
		QuietZone:      1,
	})
	fmt.Printf("\nQR URL: %s\n", qrContent)
	fmt.Println("\nWaiting for scan...")
}

func promptLoginVerifyCode(ctx context.Context, isRetry bool) (string, error) {
	if isRetry {
		fmt.Print("数字不匹配，请重新输入：")
	} else {
		fmt.Print("输入手机微信显示的数字，以继续连接：")
	}
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		var buf strings.Builder
		b := make([]byte, 1)
		for {
			n, err := os.Stdin.Read(b)
			if n > 0 {
				if b[0] == '\n' {
					ch <- lineResult{line: strings.TrimSpace(buf.String())}
					return
				}
				if b[0] != '\r' {
					buf.WriteByte(b[0])
				}
			}
			if err != nil {
				if buf.Len() > 0 {
					ch <- lineResult{line: strings.TrimSpace(buf.String())}
					return
				}
				ch <- lineResult{err: err}
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		return res.line, res.err
	}
}

// --- Daemon mode ---

func weclawDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".weclaw")
}

func pidFile() string {
	return filepath.Join(weclawDir(), "weclaw.pid")
}

func logFile() string {
	return filepath.Join(weclawDir(), "weclaw.log")
}

func writePid(pid int) error {
	if err := os.MkdirAll(weclawDir(), 0o700); err != nil {
		return fmt.Errorf("create weclaw dir: %w", err)
	}
	return os.WriteFile(pidFile(), []byte(fmt.Sprintf("%d", pid)), 0o644)
}

// runDaemon spawns weclaw start (without --daemon) as a background process.
func runDaemon() error {
	if launchAgentInstalled() {
		return startLaunchAgent()
	}
	// Kill any existing weclaw processes before starting a new one
	stopAllWeclaw()

	// Ensure log directory exists
	if err := os.MkdirAll(weclawDir(), 0o700); err != nil {
		return fmt.Errorf("create weclaw dir: %w", err)
	}

	// Open log file
	lf, err := os.OpenFile(logFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}

	// Re-exec ourselves without --daemon
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find executable: %w", err)
	}

	cmd := exec.Command(exe, "start", "-f")
	cmd.Stdout = lf
	cmd.Stderr = lf
	setSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		lf.Close()
		return fmt.Errorf("start daemon: %w", err)
	}

	// Save PID
	pid := cmd.Process.Pid
	if err := writePid(pid); err != nil {
		_ = cmd.Process.Kill()
		lf.Close()
		return err
	}

	// Detach — don't wait
	cmd.Process.Release()
	lf.Close()

	fmt.Printf("weclaw started in background (pid=%d)\n", pid)
	fmt.Printf("Log: %s\n", logFile())
	fmt.Printf("Stop: weclaw stop\n")
	return nil
}

func readPid() (int, error) {
	data, err := os.ReadFile(pidFile())
	if err != nil {
		return 0, err
	}
	var pid int
	if _, err := fmt.Sscanf(string(data), "%d", &pid); err != nil {
		return 0, err
	}
	return pid, nil
}

func processExists(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 checks if process exists without killing it
	return p.Signal(syscall.Signal(0)) == nil
}

// stopAllWeclaw kills all running weclaw processes (by PID file and by process scan).
func stopAllWeclaw() {
	// 1. Kill by PID file
	if pid, err := readPid(); err == nil && processExists(pid) {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Signal(syscall.SIGTERM)
		}
	}
	os.Remove(pidFile())

	// 2. Kill any remaining weclaw processes by scanning
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Use pkill to kill all processes matching the executable path
	_ = exec.Command("pkill", "-f", exe+" start").Run()
	time.Sleep(500 * time.Millisecond)
}
