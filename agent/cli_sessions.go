package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
)

type persistedCLISession struct {
	SessionID  string `json:"session_id"`
	PolicyHash string `json:"policy_hash,omitempty"`
}

func claudePolicyHash(systemPrompt string, extraArgs []string, override PersonaOverride) string {
	payload := struct {
		SystemPrompt   string   `json:"system_prompt"`
		ExtraArgs      []string `json:"extra_args,omitempty"`
		SafeMode       bool     `json:"safe_mode"`
		FullToolAccess bool     `json:"full_tool_access"`
		OverridePrompt string   `json:"override_prompt"`
	}{
		SystemPrompt:   systemPrompt,
		ExtraArgs:      extraArgs,
		SafeMode:       override.SafeMode,
		FullToolAccess: override.FullToolAccess,
		OverridePrompt: override.SystemPrompt,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isMissingSessionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no conversation found") ||
		strings.Contains(msg, "session not found") ||
		strings.Contains(msg, "could not find session") ||
		strings.Contains(msg, "invalid session")
}

// loadSessions loads persisted session mappings for this agent from disk.
// Called once during construction before the agent is shared across goroutines.
func (a *CLIAgent) loadSessions() {
	if a.sessionsPath == "" {
		return
	}
	data, err := os.ReadFile(a.sessionsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[cli] failed to read sessions file %s: %v", a.sessionsPath, err)
		}
		return
	}
	var all map[string]map[string]persistedCLISession
	if err := json.Unmarshal(data, &all); err != nil {
		log.Printf("[cli] failed to parse sessions file %s: %v", a.sessionsPath, err)
		return
	}
	if m, ok := all[a.name]; ok && len(m) > 0 {
		for convID, entry := range m {
			if entry.SessionID != "" {
				a.sessions[convID] = entry
			}
		}
		if len(a.sessions) > 0 {
			log.Printf("[cli] loaded %d persisted session(s) for %s", len(a.sessions), a.name)
		}
	}
}

// saveSessions atomically persists this agent's session mappings while
// preserving other agents' entries in the same file.
// Must be called while a.mu is held.
func (a *CLIAgent) saveSessions() {
	if a.sessionsPath == "" {
		return
	}
	dir := filepath.Dir(a.sessionsPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[cli] failed to create sessions dir %s: %v", dir, err)
		return
	}

	var all map[string]map[string]persistedCLISession
	if data, err := os.ReadFile(a.sessionsPath); err == nil {
		if err := json.Unmarshal(data, &all); err != nil {
			log.Printf("[cli] sessions file %s is corrupt, refusing to overwrite: %v", a.sessionsPath, err)
			return
		}
	} else if !os.IsNotExist(err) {
		log.Printf("[cli] failed to read sessions file %s before save: %v", a.sessionsPath, err)
		return
	}
	if all == nil {
		all = make(map[string]map[string]persistedCLISession)
	}

	if len(a.sessions) == 0 {
		delete(all, a.name)
	} else {
		snap := make(map[string]persistedCLISession, len(a.sessions))
		for k, v := range a.sessions {
			if v.SessionID != "" {
				snap[k] = v
			}
		}
		if len(snap) == 0 {
			delete(all, a.name)
		} else {
			all[a.name] = snap
		}
	}

	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		log.Printf("[cli] failed to marshal sessions: %v", err)
		return
	}

	tmp, err := os.CreateTemp(dir, ".sessions-*.tmp")
	if err != nil {
		log.Printf("[cli] failed to create sessions temp file: %v", err)
		return
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		log.Printf("[cli] failed to chmod sessions temp file: %v", err)
		return
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		log.Printf("[cli] failed to write sessions temp file: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		log.Printf("[cli] failed to close sessions temp file: %v", err)
		return
	}
	if err := os.Rename(tmpPath, a.sessionsPath); err != nil {
		os.Remove(tmpPath)
		log.Printf("[cli] failed to rename sessions file: %v", err)
	}
}
