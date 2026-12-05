package config

import (
	"encoding/json"
	"testing"
	"testing/fstest"
)

func TestAgentConfigUnmarshalEnv(t *testing.T) {
	var cfg Config
	data := []byte(`{
		"agents": {
			"claude": {
				"type": "cli",
				"command": "claude",
				"env": {
					"ANTHROPIC_API_KEY": "test-key",
					"EMPTY": ""
				}
			}
		}
	}`)

	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}

	ag, ok := cfg.Agents["claude"]
	if !ok {
		t.Fatalf("expected claude agent config")
	}
	if got := ag.Env["ANTHROPIC_API_KEY"]; got != "test-key" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want %q", got, "test-key")
	}
	if got, ok := ag.Env["EMPTY"]; !ok || got != "" {
		t.Fatalf("EMPTY = %q, present=%v; want empty string present", got, ok)
	}
}

func TestAgentConfigMarshalEnvRoundTrip(t *testing.T) {
	cfg := Config{
		Agents: map[string]AgentConfig{
			"claude": {
				Type:    "cli",
				Command: "claude",
				Env: map[string]string{
					"ANTHROPIC_API_KEY": "test-key",
					"EMPTY":             "",
				},
			},
		},
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}

	got := decoded.Agents["claude"].Env
	if got["ANTHROPIC_API_KEY"] != "test-key" || got["EMPTY"] != "" {
		t.Fatalf("round-trip env = %#v", got)
	}
}

func TestAgentConfigWithoutEnvStillLoads(t *testing.T) {
	var cfg Config
	data := []byte(`{
		"agents": {
			"claude": {
				"type": "cli",
				"command": "claude"
			}
		}
	}`)

	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal config without env: %v", err)
	}

	if cfg.Agents["claude"].Env != nil {
		t.Fatalf("Env = %#v, want nil", cfg.Agents["claude"].Env)
	}
}

func TestDefaultConfigInitializesMaps(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Agents == nil {
		t.Fatal("DefaultConfig() Agents = nil, want initialized map")
	}
	if cfg.UserAgents == nil {
		t.Fatal("DefaultConfig() UserAgents = nil, want initialized map")
	}
}

func TestConfigUserAgentsRoundTrip(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UserAgents["user-1"] = "claude"

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if got := decoded.UserAgents["user-1"]; got != "claude" {
		t.Fatalf("UserAgents[user-1] = %q, want claude", got)
	}
}

func TestProjectProgressConfigRoundTrip(t *testing.T) {
	cfg := Config{ProjectProgress: ProjectProgressConfig{
		SnapshotPath:   "/tmp/project-progress.json",
		AllowedUserIDs: []string{"owner", "zhang"},
		MaxAgeHours:    36,
	}}
	data, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.ProjectProgress.SnapshotPath != cfg.ProjectProgress.SnapshotPath || len(out.ProjectProgress.AllowedUserIDs) != 2 || out.ProjectProgress.MaxAgeHours != 36 {
		t.Fatalf("project progress = %+v, want %+v", out.ProjectProgress, cfg.ProjectProgress)
	}
}

func TestLoadEnvOverridesTopLevelOnly(t *testing.T) {
	t.Setenv("WECLAW_DEFAULT_AGENT", "codex")
	t.Setenv("WECLAW_API_ADDR", "127.0.0.1:18011")

	cfg := DefaultConfig()
	cfg.Agents["claude"] = AgentConfig{
		Type: "cli",
		Env: map[string]string{
			"KEEP": "value",
		},
	}

	loadEnv(cfg)

	if cfg.DefaultAgent != "codex" {
		t.Fatalf("DefaultAgent = %q, want %q", cfg.DefaultAgent, "codex")
	}
	if cfg.APIAddr != "127.0.0.1:18011" {
		t.Fatalf("APIAddr = %q, want %q", cfg.APIAddr, "127.0.0.1:18011")
	}
	if got := cfg.Agents["claude"].Env["KEEP"]; got != "value" {
		t.Fatalf("agent env = %q, want preserved value", got)
	}
}

func TestUserPermissionsRoundTrip(t *testing.T) {
	cfg := Config{
		UserPermissions: map[string]UserPermission{
			"someone@im.wechat": {Level: PermissionWorkspaceWrite, DailyLimit: 20, Blocked: true},
		},
	}
	data, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	perm, ok := out.UserPermissions["someone@im.wechat"]
	if !ok {
		t.Fatal("expected someone@im.wechat to round-trip")
	}
	if perm.Level != PermissionWorkspaceWrite || perm.DailyLimit != 20 || !perm.Blocked {
		t.Fatalf("perm = %+v, want workspace_write/20/blocked", perm)
	}
}

func TestParsePermissionLevel(t *testing.T) {
	if _, err := ParsePermissionLevel("read_only"); err != nil {
		t.Fatalf("read_only should be valid: %v", err)
	}
	if _, err := ParsePermissionLevel("workspace_write"); err != nil {
		t.Fatalf("workspace_write should be valid: %v", err)
	}
	if _, err := ParsePermissionLevel("full_access"); err == nil {
		t.Fatal("full_access should be rejected — it is reserved for the hardcoded owner, not settable via config")
	}
	if _, err := ParsePermissionLevel("nonsense"); err == nil {
		t.Fatal("unknown level should be rejected")
	}
}

func TestParseAccessMode(t *testing.T) {
	for _, valid := range []string{"public", "allowlist", "owner_only"} {
		if _, err := ParseAccessMode(valid); err != nil {
			t.Fatalf("%q should be valid: %v", valid, err)
		}
	}
	if _, err := ParseAccessMode("nonsense"); err == nil {
		t.Fatal("unknown access mode should be rejected")
	}
}

func TestAccessModeOrDefault(t *testing.T) {
	if got := AccessMode("").OrDefault(); got != AccessPublic {
		t.Fatalf("empty AccessMode.OrDefault() = %q, want public (legacy config files predate access_mode)", got)
	}
	if got := AccessOwnerOnly.OrDefault(); got != AccessOwnerOnly {
		t.Fatalf("AccessOwnerOnly.OrDefault() = %q, want unchanged", got)
	}
}

func TestAccessModeRoundTrip(t *testing.T) {
	cfg := Config{AccessMode: AccessAllowlist}
	data, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.AccessMode != AccessAllowlist {
		t.Fatalf("AccessMode = %q, want allowlist", out.AccessMode)
	}
}

func TestBuildOwnerSelection(t *testing.T) {
	const original = "original@im.wechat"
	const local = "local-user@im.wechat"
	files := fstest.MapFS{"owner_id.default": &fstest.MapFile{Data: []byte(original + "\n")}}
	if got := compiledOwnerID(files); got != original {
		t.Fatalf("default owner %q", got)
	}
	files["owner_id.local"] = &fstest.MapFile{Data: []byte(local + "\n")}
	if got := compiledOwnerID(files); got != local {
		t.Fatalf("local owner %q", got)
	}
	for _, invalid := range []string{"", "opWlc", local + "\n" + original} {
		t.Run("invalid local ID", func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid local owner silently accepted")
				}
			}()
			files["owner_id.local"] = &fstest.MapFile{Data: []byte(invalid)}
			compiledOwnerID(files)
		})
	}
}

func TestIsOwner(t *testing.T) {
	for _, id := range OwnerUserIDs() {
		if !IsOwner(id) {
			t.Fatalf("IsOwner(%q) = false, want true", id)
		}
	}
	if IsOwner("random-stranger@im.wechat") {
		t.Fatal("IsOwner should reject arbitrary IDs")
	}
	if IsOwner("") {
		t.Fatal("IsOwner should reject empty string")
	}
	if len(OwnerUserIDs()) != 1 {
		t.Fatalf("OwnerUserIDs() len = %d, want 1", len(OwnerUserIDs()))
	}
}

func TestConfigUserPersonasRoundTrip(t *testing.T) {
	cfg := Config{
		DefaultPersona: "default",
		UserPersonas: map[string]string{
			"someone@im.wechat": "vip",
		},
		Agents: map[string]AgentConfig{},
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}

	if decoded.DefaultPersona != "default" {
		t.Fatalf("DefaultPersona = %q, want %q", decoded.DefaultPersona, "default")
	}
	if decoded.UserPersonas["someone@im.wechat"] != "vip" {
		t.Fatalf("UserPersonas[someone] = %q, want %q", decoded.UserPersonas["someone@im.wechat"], "vip")
	}
}

func TestConfigWithoutPersonaFieldsStillLoads(t *testing.T) {
	var cfg Config
	data := []byte(`{"agents":{}}`)
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if cfg.DefaultPersona != "" {
		t.Fatalf("DefaultPersona = %q, want empty for legacy config", cfg.DefaultPersona)
	}
	if cfg.UserPersonas != nil {
		t.Fatalf("UserPersonas = %#v, want nil before Load() normalizes it", cfg.UserPersonas)
	}
}

func TestAgentConfigModelReasoningEffortRoundTrip(t *testing.T) {
	cfg := Config{
		Agents: map[string]AgentConfig{
			"codex-shared": {Type: "acp", Command: "codex", ModelReasoningEffort: "low"},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}
	if got := decoded.Agents["codex-shared"].ModelReasoningEffort; got != "low" {
		t.Fatalf("ModelReasoningEffort = %q, want %q", got, "low")
	}
}

func TestNonOwnerRoutingFieldsRoundTripAndDefaultToZeroValue(t *testing.T) {
	var cfg Config
	data := []byte(`{"agents":{}}`)
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal legacy config: %v", err)
	}
	if cfg.NonOwnerDefaultAgent != "" {
		t.Fatalf("NonOwnerDefaultAgent = %q, want empty for legacy config", cfg.NonOwnerDefaultAgent)
	}
	if cfg.AllowNonOwnerAgentSwitch {
		t.Fatal("AllowNonOwnerAgentSwitch = true, want false for legacy config")
	}

	cfg2 := Config{NonOwnerDefaultAgent: "codex-shared", AllowNonOwnerAgentSwitch: true, Agents: map[string]AgentConfig{}}
	data2, err := json.Marshal(cfg2)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded2 Config
	if err := json.Unmarshal(data2, &decoded2); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}
	if decoded2.NonOwnerDefaultAgent != "codex-shared" || !decoded2.AllowNonOwnerAgentSwitch {
		t.Fatalf("round-trip = %+v, want NonOwnerDefaultAgent=codex-shared AllowNonOwnerAgentSwitch=true", decoded2)
	}
}
