package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/vault"
)

type fakeInlineSecret struct {
	username string
	lastText string
	lastRows [][]inlinebot.Button
}

func (f *fakeInlineSecret) Configured() bool { return true }
func (f *fakeInlineSecret) EnsureUsername(ctx context.Context) (string, error) {
	return f.username, nil
}
func (f *fakeInlineSecret) PrepareInline(accountID string, chatID int64, text string, rows [][]inlinebot.Button) (string, error) {
	f.lastText = text
	f.lastRows = rows
	return "q:testtoken", nil
}
func (f *fakeInlineSecret) CancelInline(token string) {}
func (f *fakeInlineSecret) SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]inlinebot.Button) (int, error) {
	f.lastText = text
	f.lastRows = rows
	return 42, nil
}

func TestRequestSecretInputTool(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	box, err := secrets.NewBox([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	vsvc := vault.New(st, box)

	// Verify tool is in coreToolNames
	foundCore := false
	for _, n := range coreToolNames {
		if n == "request_secret_input" {
			foundCore = true
			break
		}
	}
	if !foundCore {
		t.Fatal("request_secret_input missing from coreToolNames")
	}

	fi := &fakeInlineSecret{username: "cogc_choice_helper_bot"}
	d := &Deps{
		Store:         st,
		Vault:         vsvc,
		InlineButtons: fi,
	}
	tc := core.ToolContext{
		AccountID: "acct1",
		ChatID:    12345,
		ChatType:  "private",
		Initiator: "operator",
	}

	var spec Spec
	for _, s := range Catalog() {
		if s.Name == "request_secret_input" {
			spec = s
			break
		}
	}
	if spec.Name == "" {
		t.Fatal("request_secret_input not found in Catalog")
	}

	// Without public_base_url, returns clear guidance (no error crash)
	out, err := spec.Run(context.Background(), d, tc, json.RawMessage(`{"site":"surfercloud.com","kind":"login"}`))
	if err != nil || !strings.Contains(out, "public_base_url") {
		t.Fatalf("expected public_base_url notice, got out=%q err=%v", out, err)
	}

	// With public_base_url, creates token and sends URL button via helper bot
	_ = st.SetSetting("public_base_url", "https://agent.pp888.win")
	out, err = spec.Run(context.Background(), d, tc, json.RawMessage(`{"site":"surfercloud.com","label":"SurferCloud","kind":"login","username":"ogyb@tutamail.com","prompt":"請輸入登入密碼"}`))
	if err != nil {
		t.Fatalf("request_secret_input failed: %v", err)
	}
	if !strings.Contains(out, "surfercloud.com") {
		t.Fatalf("unexpected output: %q", out)
	}
	if len(fi.lastRows) != 1 || len(fi.lastRows[0]) != 1 {
		t.Fatalf("expected 1 inline button, got %+v", fi.lastRows)
	}
	gotURL := fi.lastRows[0][0].URL
	if !strings.HasPrefix(gotURL, "https://agent.pp888.win/tg-miniapp/secret?token=") {
		t.Fatalf("unexpected direct URL: %q", gotURL)
	}

	// With helper_bot_app_short_name, uses Direct Link Mini App URL
	_ = st.SetSetting("helper_bot_app_short_name", "vault")
	_, err = spec.Run(context.Background(), d, tc, json.RawMessage(`{"site":"cloudflare","kind":"api_key"}`))
	if err != nil {
		t.Fatalf("request_secret_input with short name failed: %v", err)
	}
	gotURL = fi.lastRows[0][0].URL
	if !strings.HasPrefix(gotURL, "https://t.me/cogc_choice_helper_bot/vault?startapp=") {
		t.Fatalf("unexpected Direct Link Mini App URL: %q", gotURL)
	}
}
