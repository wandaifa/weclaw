package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/fastclaw-ai/weclaw/api"
	"github.com/fastclaw-ai/weclaw/terminal"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{Use: "codex-hook", Short: "Handle a Codex lifecycle event for a WeChat turn", Args: cobra.NoArgs, SilenceUsage: true, RunE: runCodexHook})
}

func runCodexHook(cmd *cobra.Command, _ []string) error {
	path, err := terminal.DefaultStatePath()
	if err != nil {
		return err
	}
	event, err := terminal.CodexHookNotification(path, cmd.InOrStdin())
	if err != nil || event == nil {
		return err
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, "http://127.0.0.1:18011"+api.TerminalResultPath, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local WeClaw callback: %s", resp.Status)
	}
	return nil
}
