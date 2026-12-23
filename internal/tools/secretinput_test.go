package tools

import (
	"context"
	"encoding/json"
	"errors"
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
	br := &secretBridge{}
	d := &Deps{
		Store:         st,
		Vault:         vsvc,
		InlineButtons: fi,
		Bridge:        br,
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

// secretBridge is a fake account bridge that supports inline mode.
type secretBridge struct {
	fakeBridge
	inlineErr   error
	textErr     error
	inlineCalls int
	inlineChat  int64
	texts       []string
	textChats   []int64
}

func (b *secretBridge) SendInlineBot(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) error {
	b.inlineCalls++
	b.inlineChat = chatID
	return b.inlineErr
}

func (b *secretBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.texts = append(b.texts, text)
	b.textChats = append(b.textChats, chatID)
	return 7, b.textErr
}

// countingSecret counts helper-bot direct sends.
type countingSecret struct {
	fakeInlineSecret
	directSends int
}

func (c *countingSecret) SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]inlinebot.Button) (int, error) {
	c.directSends++
	return c.fakeInlineSecret.SendButtons(ctx, accountID, chatID, text, rows)
}

func secretSpec(t *testing.T) Spec {
	t.Helper()
	for _, s := range Catalog() {
		if s.Name == "request_secret_input" {
			return s
		}
	}
	t.Fatal("request_secret_input not found")
	return Spec{}
}

func newSecretDeps(t *testing.T) (*Deps, *countingSecret, *vault.Service) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secrets.NewBox([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New(st, box)
	fi := &countingSecret{fakeInlineSecret: fakeInlineSecret{username: "cogc_choice_helper_bot"}}
	_ = st.SetSetting("public_base_url", "https://agent.kzm.pw")
	_ = st.SetSetting("helper_bot_app_short_name", "vault")
	return &Deps{Store: st, Vault: v, InlineButtons: fi}, fi, v
}

func TestSecretInputInlineButtonInSameChatWithBackupLink(t *testing.T) {
	d, fi, v := newSecretDeps(t)
	br := &secretBridge{}
	d.Bridge = br
	tc := core.ToolContext{AccountID: "acct1", ChatID: 7818297399, ChatType: "private"}
	out, err := secretSpec(t).Run(context.Background(), d, tc, json.RawMessage(`{"site":"surfercloud.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	if br.inlineCalls != 1 || br.inlineChat != 7818297399 {
		t.Fatalf("inline calls=%d chat=%d", br.inlineCalls, br.inlineChat)
	}
	if fi.directSends != 0 || len(br.texts) != 0 {
		t.Fatalf("unexpected fallback: direct=%d texts=%d", fi.directSends, len(br.texts))
	}
	if !strings.Contains(out, "這個聊天室") {
		t.Fatalf("result should say the button is in this chat: %q", out)
	}
	u := fi.lastRows[0][0].URL
	tok := strings.TrimPrefix(u, "https://t.me/cogc_choice_helper_bot/vault?startapp=")
	if len(tok) != 32 {
		t.Fatalf("startapp token length %d, want 32", len(tok))
	}
	if _, err := v.GetSecretInputByToken(tok); err != nil {
		t.Fatalf("token not resolvable: %v", err)
	}
	if !strings.Contains(fi.lastText, u) {
		t.Fatalf("message text should contain backup link: %q", fi.lastText)
	}
}

func TestSecretInputInlineFailureFallsBackToSameChatLink(t *testing.T) {
	d, fi, _ := newSecretDeps(t)
	br := &secretBridge{inlineErr: errors.New("boom")}
	d.Bridge = br
	tc := core.ToolContext{AccountID: "acct1", ChatID: 7818297399, ChatType: "private"}
	if _, err := secretSpec(t).Run(context.Background(), d, tc, json.RawMessage(`{"site":"surfercloud.com"}`)); err != nil {
		t.Fatal(err)
	}
	if fi.directSends != 0 {
		t.Fatalf("must not deliver via helper bot DM in private chat, direct sends=%d", fi.directSends)
	}
	if len(br.texts) != 1 || br.textChats[0] != 7818297399 || !strings.Contains(br.texts[0], "https://t.me/cogc_choice_helper_bot/vault?startapp=") {
		t.Fatalf("expected fallback link in same chat, got chats=%v texts=%v", br.textChats, br.texts)
	}
	var n int
	_ = d.Store.DB().QueryRow("SELECT COUNT(*) FROM app_logs WHERE message LIKE 'request_secret_input: inline-mode button failed%'").Scan(&n)
	if n != 1 {
		t.Fatalf("expected inline failure to be logged, got %d", n)
	}
}
