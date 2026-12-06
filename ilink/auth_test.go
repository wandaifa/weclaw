package ilink

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadCredentialsAtSkipsDisabledAccounts(t *testing.T) {
	dir := t.TempDir()
	writeCredentialsFixture(t, dir, Credentials{BotToken: "token-1", ILinkBotID: "enabled@im.bot", ILinkUserID: "scanner-1@im.wechat"})
	writeCredentialsFixture(t, dir, Credentials{BotToken: "token-2", ILinkBotID: "disabled@im.bot", ILinkUserID: "scanner-2@im.wechat"})
	if err := os.WriteFile(filepath.Join(dir, NormalizeAccountID("disabled@im.bot")+".disabled"), []byte("disabled\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	accounts, err := loadAccountsAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	byBot := make(map[string]Account, len(accounts))
	for _, account := range accounts {
		byBot[account.BotID] = account
	}
	if len(accounts) != 2 || byBot["enabled@im.bot"].Disabled || !byBot["disabled@im.bot"].Disabled {
		t.Fatalf("accounts = %+v, want enabled and disabled accounts", accounts)
	}

	credentials, err := loadCredentialsAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(credentials) != 1 || credentials[0].ILinkBotID != "enabled@im.bot" {
		t.Fatalf("loaded credentials = %+v, want only enabled account", credentials)
	}
}

func writeCredentialsFixture(t *testing.T, dir string, creds Credentials) {
	t.Helper()
	data, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	// Use normalized bot ID for filename to match production behavior
	filename := NormalizeAccountID(creds.ILinkBotID) + ".json"
	if err := os.WriteFile(filepath.Join(dir, filename), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveAccountRequiresDisabledFirst(t *testing.T) {
	dir := t.TempDir()
	writeCredentialsFixture(t, dir, Credentials{BotToken: "token-1", ILinkBotID: "active@im.bot", ILinkUserID: "scanner@im.wechat"})

	if err := removeAccountAt(dir, "active@im.bot"); err == nil {
		t.Fatal("expected error when account is not disabled")
	}
	if _, err := os.Stat(filepath.Join(dir, NormalizeAccountID("active@im.bot")+".json")); err != nil {
		t.Fatalf("credential file should still exist: %v", err)
	}
}

func TestRemoveAccountErrorsWhenNotFound(t *testing.T) {
	dir := t.TempDir()
	if err := removeAccountAt(dir, "missing@im.bot"); err == nil {
		t.Fatal("expected error for a bot_id with no saved credentials")
	}
}

func TestRemoveAccountDeletesFilesAndWritesTombstone(t *testing.T) {
	dir := t.TempDir()
	writeCredentialsFixture(t, dir, Credentials{BotToken: "super-secret-token", ILinkBotID: "gone@im.bot", ILinkUserID: "scanner@im.wechat"})
	id := NormalizeAccountID("gone@im.bot")
	if err := os.WriteFile(filepath.Join(dir, id+".disabled"), []byte("disabled\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := removeAccountAt(dir, "gone@im.bot"); err != nil {
		t.Fatalf("removeAccountAt failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Fatalf("credential file should be gone, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".disabled")); !os.IsNotExist(err) {
		t.Fatalf("disabled marker should be gone, stat err = %v", err)
	}

	tombstonePath := filepath.Join(dir, "deleted", id+".json")
	data, err := os.ReadFile(tombstonePath)
	if err != nil {
		t.Fatalf("tombstone should exist: %v", err)
	}
	if strings.Contains(string(data), "super-secret-token") {
		t.Fatal("tombstone must never contain the bot token")
	}
	var tombstone DeletedAccount
	if err := json.Unmarshal(data, &tombstone); err != nil {
		t.Fatal(err)
	}
	if tombstone.BotID != "gone@im.bot" || tombstone.ILinkUserID != "scanner@im.wechat" || tombstone.RemovedAt == "" {
		t.Fatalf("tombstone = %+v, want populated bot_id/ilink_user_id/removed_at", tombstone)
	}
}

func TestLoadDeletedAccountsAtReturnsTombstones(t *testing.T) {
	dir := t.TempDir()
	deletedDir := filepath.Join(dir, "deleted")
	if err := os.MkdirAll(deletedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, rec DeletedAccount) {
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deletedDir, name+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one", DeletedAccount{BotID: "one@im.bot", ILinkUserID: "u1@im.wechat", RemovedAt: "2026-07-22T10:00:00Z"})
	write("two", DeletedAccount{BotID: "two@im.bot", ILinkUserID: "u2@im.wechat", RemovedAt: "2026-07-22T11:00:00Z"})

	records, err := loadDeletedAccountsAt(deletedDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("records = %+v, want 2", records)
	}
}

func TestLoadDeletedAccountsAtHandlesMissingDir(t *testing.T) {
	records, err := loadDeletedAccountsAt(filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatal(err)
	}
	if records != nil {
		t.Fatalf("records = %+v, want nil for a directory that was never created", records)
	}
}

func TestFetchQRCodeWithOptionsPostsTokensAndVerifyPin(t *testing.T) {
	var seenMethod, seenPath, seenBody string
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.RequestURI()
		seenAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.Write([]byte(`{"qrcode":"qr-1","qrcode_img_content":"https://example.com/qr"}`))
	}))
	defer srv.Close()

	resp, err := FetchQRCodeWithOptions(context.Background(), QRLoginOptions{
		BaseURL:     srv.URL,
		VerifyPin:   true,
		LocalTokens: []string{"tok-a", "tok-b"},
	})
	if err != nil {
		t.Fatalf("FetchQRCodeWithOptions: %v", err)
	}
	if resp.QRCode != "qr-1" {
		t.Fatalf("QRCode = %q, want qr-1", resp.QRCode)
	}
	if seenMethod != http.MethodPost || seenPath != "/ilink/bot/get_bot_qrcode?bot_type=3" {
		t.Fatalf("request = %s %s", seenMethod, seenPath)
	}
	if seenAuth != "" {
		t.Fatalf("unexpected Authorization header on unauthenticated request: %q", seenAuth)
	}
	var payload qrCodeRequest
	if err := json.Unmarshal([]byte(seenBody), &payload); err != nil {
		t.Fatalf("unmarshal body: %v (%s)", err, seenBody)
	}
	if !reflect.DeepEqual(payload.LocalTokenList, []string{"tok-a", "tok-b"}) {
		t.Fatalf("local_token_list = %#v", payload.LocalTokenList)
	}
	rawBiz, err := base64.StdEncoding.DecodeString(payload.BotSpamBusinessData)
	if err != nil || string(rawBiz) != `{"verify_pin":1}` {
		t.Fatalf("bot_spam_business_data = %q (decoded %q, err %v)", payload.BotSpamBusinessData, rawBiz, err)
	}
}

func TestPollQRStatusWithOptionsVerifyCodeAndRedirect(t *testing.T) {
	var redirectCalls int
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectCalls++
		verifyCode := r.URL.Query().Get("verify_code")
		switch {
		case redirectCalls == 1:
			w.Write([]byte(`{"status":"need_verifycode"}`))
		case redirectCalls == 2 && verifyCode == "1234":
			w.Write([]byte(`{"status":"confirmed_but_need_verifycode"}`))
		case redirectCalls == 3 && verifyCode == "5678":
			w.Write([]byte(`{"status":"confirmed","bot_token":"bt","ilink_bot_id":"bot@im.bot","ilink_user_id":"owner@im.wechat","baseurl":"https://example.com"}`))
		default:
			t.Fatalf("unexpected redirect poll #%d verify_code=%q", redirectCalls, verifyCode)
		}
	}))
	defer redirectSrv.Close()

	// Point primary server's redirect_host at our local test server by rewriting transport.
	redirectHost := strings.TrimPrefix(redirectSrv.URL, "http://")
	primaryCalls := 0
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls++
		json.NewEncoder(w).Encode(QRStatusResponse{
			Status:       "scaned_but_redirect",
			RedirectHost: redirectHost,
		})
	}))
	defer primarySrv.Close()

	httpClient := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			if clone.URL.Scheme == "https" && clone.URL.Host == redirectHost {
				clone.URL.Scheme = "http"
			}
			return http.DefaultTransport.RoundTrip(clone)
		}),
	}

	var retries []bool
	creds, err := PollQRStatusWithOptions(context.Background(), "qr-code", PollQROptions{
		BaseURL:    primarySrv.URL,
		HTTPClient: httpClient,
		PromptVerifyCode: func(_ context.Context, isRetry bool) (string, error) {
			retries = append(retries, isRetry)
			if !isRetry {
				return "1234", nil
			}
			return "5678", nil
		},
	})
	if err != nil {
		t.Fatalf("PollQRStatusWithOptions: %v", err)
	}
	if primaryCalls != 1 || redirectCalls != 3 {
		t.Fatalf("calls = primary:%d redirect:%d, want 1 and 3", primaryCalls, redirectCalls)
	}
	if !reflect.DeepEqual(retries, []bool{false, true}) {
		t.Fatalf("retries = %v, want [false true]", retries)
	}
	if creds.ILinkBotID != "bot@im.bot" || creds.BotToken != "bt" {
		t.Fatalf("creds = %+v", creds)
	}
}

func TestPollQRStatusWithOptionsTerminalStatuses(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   error
	}{
		{status: "binded_redirect", want: ErrAlreadyConnected},
		{status: "verify_code_blocked", want: ErrVerifyCodeBlocked},
		{status: "expired", want: ErrQRExpired},
	} {
		t.Run(tc.status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(QRStatusResponse{Status: tc.status})
			}))
			defer srv.Close()

			_, err := PollQRStatusWithOptions(context.Background(), "qr", PollQROptions{BaseURL: srv.URL})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got err=%v, want %v", err, tc.want)
			}
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
