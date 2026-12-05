package cmd

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fastclaw-ai/weclaw/agent"
	"github.com/fastclaw-ai/weclaw/config"
)

// codexSharedConfigTOML is deliberately minimal: this is NOT a copy of the
// owner's real ~/.codex/config.toml (that would defeat the isolation this
// whole feature exists for -- see docs/superpowers/specs/
// 2026-07-24-codex-user-isolation-design.md). network_access=true is the
// one setting that's functionally required (image generation needs it);
// everything else uses codex's own defaults, and model/reasoning-effort
// tier is controlled separately via the codex-shared agent's own config.json
// entry (ACPAgentConfig.Model/ModelReasoningEffort), not this file.
const codexSharedConfigTOML = `[sandbox_workspace_write]
network_access = true
`

// ensureCodexSharedHome creates (idempotently) the isolated CODEX_HOME used
// by the codex-shared agent under ~/.weclaw/codex-shared-home, and returns
// its path. realCodexHome is the owner's real CODEX_HOME (normally
// ~/.codex) -- only auth.json is symlinked from there, so login stays in
// sync with token rotation while AGENTS.md/memories/config.toml stay fully
// isolated.
func ensureCodexSharedHome(realCodexHome string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	sharedHome := filepath.Join(home, ".weclaw", "codex-shared-home")
	return ensureCodexSharedHomeAt(sharedHome, realCodexHome)
}

// ensureCodexSharedHomeAt is ensureCodexSharedHome with an explicit target
// path, split out so tests don't have to touch the real home directory.
func ensureCodexSharedHomeAt(sharedHome, realCodexHome string) (string, error) {
	if err := os.MkdirAll(sharedHome, 0o700); err != nil {
		return "", fmt.Errorf("create codex-shared home: %w", err)
	}

	authLink := filepath.Join(sharedHome, "auth.json")
	realAuth := filepath.Join(realCodexHome, "auth.json")
	if _, err := os.Lstat(authLink); os.IsNotExist(err) {
		if _, statErr := os.Stat(realAuth); statErr == nil {
			if linkErr := os.Symlink(realAuth, authLink); linkErr != nil {
				return "", fmt.Errorf("symlink auth.json: %w", linkErr)
			}
		}
		// If realAuth doesn't exist yet (fresh install, not logged in),
		// skip silently -- codex-shared just won't be authenticated until
		// the owner logs in and this function runs again on next restart.
	} else if err != nil {
		return "", fmt.Errorf("check existing auth.json symlink: %w", err)
	}

	configPath := filepath.Join(sharedHome, "config.toml")
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		if err := os.WriteFile(configPath, []byte(codexSharedConfigTOML), 0o644); err != nil {
			return "", fmt.Errorf("write codex-shared config.toml: %w", err)
		}
	} else if err != nil {
		return "", fmt.Errorf("check existing config.toml: %w", err)
	}

	return sharedHome, nil
}

// sharedCodexConfig is used only for the separately registered shared app-server.
func sharedCodexConfig(cfg config.AgentConfig, sharedHome string) (config.AgentConfig, error) {
	if cfg.Type != "acp" || !slices.Contains(cfg.Args, "app-server") {
		return cfg, fmt.Errorf("codex-shared requires the Codex app-server")
	}
	home, err := filepath.EvalSymlinks(sharedHome)
	if err != nil || filepath.Clean(cfg.Env["CODEX_HOME"]) != filepath.Clean(sharedHome) || home != sharedHome {
		return cfg, fmt.Errorf("codex-shared requires its dedicated CODEX_HOME")
	}
	command, err := exec.LookPath(cfg.Command)
	if err != nil {
		return cfg, err
	}
	// macOS sandbox helpers must re-execute the real binary, not the Homebrew symlink.
	command, err = filepath.Abs(command)
	if err != nil {
		return cfg, err
	}
	command, err = filepath.EvalSymlinks(command)
	if err != nil {
		return cfg, err
	}
	base := strings.ToLower(filepath.Base(command))
	if base != "codex" && base != "codex.exe" {
		return cfg, fmt.Errorf("unsupported codex-shared executable: %s", command)
	}

	cfg.Cwd = filepath.Join(home, "bootstrap")
	if err := os.MkdirAll(cfg.Cwd, 0700); err != nil {
		return cfg, err
	}
	if real, err := filepath.EvalSymlinks(cfg.Cwd); err != nil || real != cfg.Cwd {
		return cfg, fmt.Errorf("invalid codex-shared startup directory")
	}
	cfg.Command = command
	cfg.Env = maps.Clone(cfg.Env)
	cfg.Env["HOME"] = home
	cfg.Args = slices.Clone(cfg.Args)
	cfg.Args = append(cfg.Args, "-c", "default_permissions="+strconv.Quote(agent.SharedReadOnlyProfile))
	// A dedicated HOME hides personal skills. Connected apps and plugins use
	// account credentials independently of the filesystem sandbox.
	cfg.Args = append(cfg.Args, "--disable", "apps", "--disable", "plugins",
		"--disable", "remote_plugin", "--disable", "computer_use",
		"-c", "shell_environment_policy.inherit=\"core\"")
	runtimeFiles := []string{command}
	for _, name := range []string{"codex-exec-server", "codex-code-mode-host"} {
		path := filepath.Join(filepath.Dir(command), name+filepath.Ext(base))
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			runtimeFiles = append(runtimeFiles, path)
		}
	}
	// Paths are individual program files. Their installation directory is not a read grant.
	rules := []string{`":minimal"="read"`}
	for _, binary := range runtimeFiles {
		rules = append(rules, strconv.Quote(binary)+`="read"`)
	}
	for _, profile := range []struct{ name, access string }{
		{agent.SharedReadOnlyProfile, "read"}, {agent.SharedWorkspaceWriteProfile, "write"},
	} {
		roots := `":workspace_roots"={"."=` + strconv.Quote(profile.access) + `,".git"="read",".codex"="deny",".agents"="deny"}`
		cfg.Args = append(cfg.Args, "-c", "permissions."+profile.name+".filesystem={"+strings.Join(rules, ",")+","+roots+"}",
			"-c", "permissions."+profile.name+".network.enabled=false")
	}
	return cfg, nil
}
