package ilink

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	qrCodePath                = "/ilink/bot/get_bot_qrcode?bot_type=3"
	qrStatusPath              = "/ilink/bot/get_qrcode_status?qrcode="
	statusWait                = "wait"
	statusScanned             = "scaned"
	statusConfirmed           = "confirmed"
	statusExpired             = "expired"
	statusScanedRedirect      = "scaned_but_redirect"
	statusNeedVerifyCode      = "need_verifycode"
	statusConfirmedNeedVerify = "confirmed_but_need_verifycode"
	statusVerifyCodeBlocked   = "verify_code_blocked"
	statusBindedRedirect      = "binded_redirect"
)

var (
	// ErrAlreadyConnected indicates the scanned bot is already bound to this host.
	ErrAlreadyConnected = errors.New("bot is already connected")
	// ErrVerifyCodeBlocked indicates too many failed PIN verification attempts.
	ErrVerifyCodeBlocked = errors.New("verification code blocked")
	// ErrQRExpired indicates the login QR code expired before confirmation.
	ErrQRExpired = errors.New("QR code expired")
)

// QRLoginOptions configures QR code creation for WeChat login.
type QRLoginOptions struct {
	BaseURL     string
	VerifyPin   bool
	LocalTokens []string // nil => auto-load up to 10 newest tokens from ~/.weclaw/accounts
	HTTPClient  *http.Client
}

// PollQROptions configures QR login status polling.
type PollQROptions struct {
	BaseURL          string
	HTTPClient       *http.Client
	OnStatus         func(status string)
	PromptVerifyCode func(ctx context.Context, isRetry bool) (string, error)
}

// StatusNeedsVerifyCode reports whether the QR status asks for a phone PIN code.
func StatusNeedsVerifyCode(status string) bool {
	return strings.Contains(status, "need_verifycode")
}

// FetchQRCode retrieves a new QR code for login.
func FetchQRCode(ctx context.Context) (*QRCodeResponse, error) {
	return FetchQRCodeWithOptions(ctx, QRLoginOptions{})
}

type qrCodeRequest struct {
	LocalTokenList      []string `json:"local_token_list"`
	BotSpamBusinessData string   `json:"bot_spam_business_data,omitempty"`
}

// FetchQRCodeWithOptions retrieves a new QR code using the v2/v3 POST protocol.
func FetchQRCodeWithOptions(ctx context.Context, opts QRLoginOptions) (*QRCodeResponse, error) {
	c := NewUnauthenticatedClient()
	if opts.HTTPClient != nil {
		c.httpClient = opts.HTTPClient
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	tokens := opts.LocalTokens
	if tokens == nil {
		tokens = loadLocalBotTokens(10)
	} else {
		copied := make([]string, 0, len(tokens))
		for _, tok := range tokens {
			if t := strings.TrimSpace(tok); t != "" {
				copied = append(copied, t)
			}
		}
		tokens = copied
	}
	if tokens == nil {
		tokens = []string{}
	}

	reqBody := qrCodeRequest{
		LocalTokenList: tokens,
	}
	if opts.VerifyPin {
		reqBody.BotSpamBusinessData = encodeVerifyPinBusinessData()
	}

	var resp QRCodeResponse
	if err := c.doPostURL(ctx, baseURL+qrCodePath, qrCodePath, reqBody, &resp); err != nil {
		return nil, fmt.Errorf("fetch QR code: %w", err)
	}
	return &resp, nil
}

func encodeVerifyPinBusinessData() string {
	payload, _ := json.Marshal(struct {
		VerifyPin int `json:"verify_pin"`
	}{VerifyPin: 1})
	return base64.StdEncoding.EncodeToString(payload)
}

func loadLocalBotTokens(limit int) []string {
	if limit <= 0 {
		return []string{}
	}
	dir, err := AccountsDir()
	if err != nil {
		return []string{}
	}
	return loadLocalBotTokensAt(dir, limit)
}

func loadLocalBotTokensAt(dir string, limit int) []string {
	if limit <= 0 {
		return []string{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	type tokenEntry struct {
		token   string
		modTime time.Time
	}
	var found []tokenEntry
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(dir, e.Name()))
		if readErr != nil {
			continue
		}
		var creds Credentials
		if json.Unmarshal(data, &creds) == nil {
			if tok := strings.TrimSpace(creds.BotToken); tok != "" {
				found = append(found, tokenEntry{token: tok, modTime: info.ModTime()})
			}
		}
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].modTime.After(found[j].modTime)
	})
	if len(found) > limit {
		found = found[:limit]
	}
	tokens := make([]string, 0, len(found))
	for _, item := range found {
		tokens = append(tokens, item.token)
	}
	return tokens
}

// PollQRStatus polls for QR code scan status until confirmed or expired.
// It calls onStatus for each status change so the caller can display progress.
func PollQRStatus(ctx context.Context, qrcode string, onStatus func(status string)) (*Credentials, error) {
	return PollQRStatusWithOptions(ctx, qrcode, PollQROptions{OnStatus: onStatus})
}

// PollQRStatusWithOptions polls QR scan status, supporting IDC redirects,
// phone PIN verification, and already-connected notifications.
func PollQRStatusWithOptions(ctx context.Context, qrcode string, opts PollQROptions) (*Credentials, error) {
	c := NewUnauthenticatedClient()
	if opts.HTTPClient != nil {
		c.httpClient = opts.HTTPClient
	}
	currentBaseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if currentBaseURL == "" {
		currentBaseURL = defaultBaseURL
	}

	var pendingVerifyCode string

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		pollURL := currentBaseURL + qrStatusPath + url.QueryEscape(qrcode)
		if pendingVerifyCode != "" {
			pollURL += "&verify_code=" + url.QueryEscape(pendingVerifyCode)
		}

		pollCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
		var resp QRStatusResponse
		err := c.doGet(pollCtx, pollURL, &resp)
		cancel()

		if err != nil {
			// Timeout is normal for long-poll, retry
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}

		if opts.OnStatus != nil {
			opts.OnStatus(resp.Status)
		}

		if StatusNeedsVerifyCode(resp.Status) {
			if opts.PromptVerifyCode == nil {
				return nil, fmt.Errorf("verification code required (status=%s) but no input handler available", resp.Status)
			}
			code, promptErr := opts.PromptVerifyCode(ctx, pendingVerifyCode != "")
			if promptErr != nil {
				return nil, promptErr
			}
			pendingVerifyCode = strings.TrimSpace(code)
			continue
		}

		switch resp.Status {
		case statusConfirmed:
			if resp.ILinkBotID == "" {
				return nil, fmt.Errorf("login confirmed but server omitted ilink_bot_id")
			}
			creds := &Credentials{
				BotToken:    resp.BotToken,
				ILinkBotID:  resp.ILinkBotID,
				BaseURL:     resp.BaseURL,
				ILinkUserID: resp.ILinkUserID,
			}
			return creds, nil
		case statusExpired:
			return nil, ErrQRExpired
		case statusVerifyCodeBlocked:
			return nil, ErrVerifyCodeBlocked
		case statusBindedRedirect:
			return nil, ErrAlreadyConnected
		case statusScanedRedirect:
			if host, ok := sanitizeRedirectHost(resp.RedirectHost); ok {
				currentBaseURL = "https://" + host
			}
		case statusScanned:
			pendingVerifyCode = ""
		case statusWait:
			// Continue polling
		default:
			// Unknown status, continue
		}
	}
}

func sanitizeRedirectHost(raw string) (string, bool) {
	host := strings.TrimSpace(raw)
	if host == "" || strings.ContainsAny(host, "/?#@ \t\r\n") || strings.Contains(host, "://") {
		return "", false
	}
	return host, true
}

// AccountsDir returns the directory where account credentials are stored.
func AccountsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".weclaw", "accounts"), nil
}

// NormalizeAccountID converts raw bot ID to filesystem-safe format.
func NormalizeAccountID(raw string) string {
	s := raw
	for _, ch := range []string{"@", ".", ":"} {
		s = filepath.Clean(s)
		s = replaceAll(s, ch, "-")
	}
	return s
}

func replaceAll(s, old, new string) string {
	for {
		i := indexOf(s, old)
		if i < 0 {
			return s
		}
		s = s[:i] + new + s[i+len(old):]
	}
}

func indexOf(s, sub string) int {
	for i := range s {
		if i+len(sub) <= len(s) && s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// SaveCredentials saves credentials to disk under ~/.weclaw/accounts/{id}.json.
func SaveCredentials(creds *Credentials) error {
	dir, err := AccountsDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create accounts dir: %w", err)
	}

	id := NormalizeAccountID(creds.ILinkBotID)
	path := filepath.Join(dir, id+".json")

	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}

	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	return nil
}

// Account describes a saved Bot credential and its local loading state.
// Tokens are intentionally not exposed by this type.
type Account struct {
	BotID       string
	ILinkUserID string
	Disabled    bool
}

// DisabledAccountPath returns the local marker path used to keep a Bot from
// being loaded. The credential itself is never removed by disabling an account.
func DisabledAccountPath(botID string) (string, error) {
	dir, err := AccountsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, NormalizeAccountID(botID)+".disabled"), nil
}

// SetAccountDisabled changes only the local loading marker for a saved Bot.
func SetAccountDisabled(botID string, disabled bool) error {
	if botID == "" {
		return fmt.Errorf("bot ID is required")
	}
	path, err := DisabledAccountPath(botID)
	if err != nil {
		return err
	}
	if disabled {
		if err := os.WriteFile(path, []byte("disabled\n"), 0o600); err != nil {
			return fmt.Errorf("disable account: %w", err)
		}
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("enable account: %w", err)
	}
	return nil
}

// LoadAccounts returns every saved account, including locally disabled ones.
func LoadAccounts() ([]Account, error) {
	dir, err := AccountsDir()
	if err != nil {
		return nil, err
	}
	return loadAccountsAt(dir)
}

// LoadAllCredentials loads all saved account credentials.
func LoadAllCredentials() ([]*Credentials, error) {
	dir, err := AccountsDir()
	if err != nil {
		return nil, err
	}
	return loadCredentialsAt(dir)
}

func loadCredentialsAt(dir string) ([]*Credentials, error) {
	accounts, err := loadAccountsWithCredentialsAt(dir)
	if err != nil {
		return nil, err
	}
	result := make([]*Credentials, 0, len(accounts))
	for _, account := range accounts {
		if !account.Disabled {
			result = append(result, account.credentials)
		}
	}
	return result, nil
}

type accountWithCredentials struct {
	Account
	credentials *Credentials
}

func loadAccountsAt(dir string) ([]Account, error) {
	accounts, err := loadAccountsWithCredentialsAt(dir)
	if err != nil {
		return nil, err
	}
	result := make([]Account, 0, len(accounts))
	for _, account := range accounts {
		result = append(result, account.Account)
	}
	return result, nil
}

func loadAccountsWithCredentialsAt(dir string) ([]accountWithCredentials, error) {

	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read accounts dir: %w", err)
	}

	var result []accountWithCredentials
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var creds Credentials
		if json.Unmarshal(data, &creds) == nil && creds.BotToken != "" && creds.ILinkBotID != "" {
			disabledPath := filepath.Join(dir, NormalizeAccountID(creds.ILinkBotID)+".disabled")
			_, disabledErr := os.Stat(disabledPath)
			result = append(result, accountWithCredentials{
				Account:     Account{BotID: creds.ILinkBotID, ILinkUserID: creds.ILinkUserID, Disabled: disabledErr == nil},
				credentials: &creds,
			})
		}
	}
	return result, nil
}

// CredentialsPath returns the path for display purposes.
func CredentialsPath() (string, error) {
	return AccountsDir()
}

// DeletedAccount records that an account's credentials were permanently
// removed. It never stores the bot token — this is a one-way tombstone
// for display purposes, not a restore point.
type DeletedAccount struct {
	BotID       string `json:"bot_id"`
	ILinkUserID string `json:"ilink_user_id"`
	RemovedAt   string `json:"removed_at"`
}

// RemoveAccount permanently deletes a Bot's saved credentials. The account
// must already be disabled (see SetAccountDisabled) or this returns an
// error without touching any file. A token-free tombstone recording the
// bot_id, scanning user, and removal time is written before the credential
// file is deleted, so removal can be shown in a "deleted accounts" list —
// but the credential itself is gone for good; there is no restore path.
func RemoveAccount(botID string) error {
	dir, err := AccountsDir()
	if err != nil {
		return err
	}
	return removeAccountAt(dir, botID)
}

func removeAccountAt(dir, botID string) error {
	if botID == "" {
		return fmt.Errorf("bot ID is required")
	}
	id := NormalizeAccountID(botID)
	credPath := filepath.Join(dir, id+".json")
	disabledPath := filepath.Join(dir, id+".disabled")

	data, err := os.ReadFile(credPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("bot_id %q is not saved locally", botID)
		}
		return fmt.Errorf("read credentials: %w", err)
	}
	if _, err := os.Stat(disabledPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("account must be disabled before it can be removed")
		}
		return fmt.Errorf("check disabled marker: %w", err)
	}

	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return fmt.Errorf("parse credentials: %w", err)
	}

	deletedDir := filepath.Join(dir, "deleted")
	if err := os.MkdirAll(deletedDir, 0o700); err != nil {
		return fmt.Errorf("create deleted accounts dir: %w", err)
	}
	tombstone := DeletedAccount{
		BotID:       creds.ILinkBotID,
		ILinkUserID: creds.ILinkUserID,
		RemovedAt:   time.Now().UTC().Format(time.RFC3339),
	}
	tombstoneData, err := json.MarshalIndent(tombstone, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tombstone: %w", err)
	}
	if err := os.WriteFile(filepath.Join(deletedDir, id+".json"), tombstoneData, 0o600); err != nil {
		return fmt.Errorf("write tombstone: %w", err)
	}

	// Delete credential file and disabled marker
	if err := os.Remove(credPath); err != nil {
		return fmt.Errorf("remove credentials: %w", err)
	}
	if err := os.Remove(disabledPath); err != nil {
		return fmt.Errorf("remove disabled marker: %w", err)
	}
	return nil
}

// LoadDeletedAccounts returns every tombstone recorded by RemoveAccount.
func LoadDeletedAccounts() ([]DeletedAccount, error) {
	dir, err := AccountsDir()
	if err != nil {
		return nil, err
	}
	return loadDeletedAccountsAt(filepath.Join(dir, "deleted"))
}

func loadDeletedAccountsAt(dir string) ([]DeletedAccount, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read deleted accounts dir: %w", err)
	}
	var result []DeletedAccount
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var rec DeletedAccount
		if json.Unmarshal(data, &rec) == nil && rec.BotID != "" {
			result = append(result, rec)
		}
	}
	return result, nil
}
