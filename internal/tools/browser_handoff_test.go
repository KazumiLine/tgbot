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
	"tgagent/internal/store"
)

type fakeHandoffInline struct {
	configured bool
	username   string
	sendErr    error
	calls      int
	lastChat   int64
	lastAcct   string
	lastText   string
	lastRows   [][]inlinebot.Button
}

func (f *fakeHandoffInline) Configured() bool { return f.configured }
func (f *fakeHandoffInline) EnsureUsername(ctx context.Context) (string, error) {
	return f.username, nil
}
func (f *fakeHandoffInline) PrepareInline(accountID string, chatID int64, text string, rows [][]inlinebot.Button) (string, error) {
	return "q:test", nil
}
func (f *fakeHandoffInline) CancelInline(token string) {}
func (f *fakeHandoffInline) SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]inlinebot.Button) (int, error) {
	f.calls++
	f.lastAcct, f.lastChat, f.lastText, f.lastRows = accountID, chatID, text, rows
	if f.sendErr != nil {
		return 0, f.sendErr
	}
	return 7, nil
}

func handoffSpec(t *testing.T) Spec {
	t.Helper()
	for _, s := range Catalog() {
		if s.Name == "browser_handoff" {
			return s
		}
	}
	t.Fatal("browser_handoff not found in Catalog")
	return Spec{}
}

func handoffStore(t *testing.T, operatorID int64) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.DB().Exec(`INSERT INTO accounts(id,operator_user_id,created_at,updated_at) VALUES('acct1',?,'t','t')`, operatorID); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestBrowserHandoffCatalogAndSelection(t *testing.T) {
	spec := handoffSpec(t)
	if spec.Category != CatBrowser {
		t.Fatalf("category = %q, want %q", spec.Category, CatBrowser)
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(spec.Schema), &schema); err != nil {
		t.Fatalf("schema invalid: %v\n%s", err, spec.Schema)
	}
	req, _ := schema["required"].([]any)
	if len(req) != 1 || req[0] != "reason" {
		t.Fatalf("required = %v, want [reason]", schema["required"])
	}
	for _, kw := range []string{"login", "password", "2FA", "CAPTCHA", "Cloudflare", "take over"} {
		if !strings.Contains(spec.Desc, kw) {
			t.Errorf("description missing %q", kw)
		}
	}
	found := false
	for _, n := range coreToolNames {
		if n == "browser_handoff" {
			found = true
		}
	}
	if !found {
		t.Fatal("browser_handoff missing from coreToolNames")
	}

	// Visible to full-access chats, hidden from restricted chats (same as browser_*).
	full := core.ToolContext{AccountID: "acct1", Initiator: "person", FullAccess: true}
	if !hasSpec(visibleSpecs(full, Catalog()), "browser_handoff") {
		t.Fatal("browser_handoff not visible in full-access chat")
	}
	restricted := core.ToolContext{AccountID: "acct1", Initiator: "person"}
	if hasSpec(visibleSpecs(restricted, Catalog()), "browser_handoff") {
		t.Fatal("browser_handoff should follow browser category gating")
	}

	// Narrowed catalog with an unrelated query still loads browser_handoff.
	d := &Deps{ToolThreshold: 1, ToolSelector: func(string, []Spec) []string { return []string{"browser_navigate"} }}
	loaded := BuildToolsForQuery(d, full, "今天天氣如何")
	names := map[string]bool{}
	for _, tl := range loaded {
		info, err := tl.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		names[info.Name] = true
	}
	if !names["browser_handoff"] {
		t.Fatalf("browser_handoff not loaded in narrowed catalog: %v", names)
	}
}

func hasSpec(specs []Spec, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}

func TestBrowserHandoffPushesWebAppButton(t *testing.T) {
	st := handoffStore(t, 7818297399)
	_ = st.SetSetting("public_base_url", "https://agent.kzm.pw/")
	fi := &fakeHandoffInline{configured: true, username: "cogc_choice_helper_bot"}
	d := &Deps{Store: st, InlineButtons: fi, BrowserDir: t.TempDir()}
	tc := core.ToolContext{AccountID: "acct1", ChatID: 7818297399, ChatType: "private", Initiator: "person", FullAccess: true}

	out, err := Execute(context.Background(), d, tc, handoffSpec(t),
		json.RawMessage(`{"reason":"captcha","message":"請完成 Cloudflare 真人驗證並登入後台，完成後回覆我即可繼續"}`))
	if err != nil {
		t.Fatalf("browser_handoff: %v", err)
	}
	if fi.calls != 1 || fi.lastChat != 7818297399 || fi.lastAcct != "acct1" {
		t.Fatalf("SendButtons calls=%d chat=%d acct=%q", fi.calls, fi.lastChat, fi.lastAcct)
	}
	if len(fi.lastRows) != 1 || len(fi.lastRows[0]) != 1 {
		t.Fatalf("rows = %+v", fi.lastRows)
	}
	b := fi.lastRows[0][0]
	if b.Label != "🌐 開啟機器人瀏覽器" || b.WebAppURL != "https://agent.kzm.pw/miniapp/browser" || b.URL != "" {
		t.Fatalf("button = %+v", b)
	}
	if !strings.Contains(fi.lastText, "captcha") || !strings.Contains(fi.lastText, "Cloudflare 真人驗證") {
		t.Fatalf("prompt = %q", fi.lastText)
	}
	for _, want := range []string{"@cogc_choice_helper_bot", "🌐 開啟機器人瀏覽器", "等管理員回覆完成"} {
		if !strings.Contains(out, want) {
			t.Errorf("result missing %q: %s", want, out)
		}
	}
}

func TestBrowserHandoffFallbackWhenDMFails(t *testing.T) {
	st := handoffStore(t, 7818297399)
	_ = st.SetSetting("public_base_url", "https://agent.kzm.pw")
	fi := &fakeHandoffInline{configured: true, username: "cogc_choice_helper_bot",
		sendErr: errors.New("telegram sendMessage: 403 Forbidden: bot can't initiate conversation with a user")}
	d := &Deps{Store: st, InlineButtons: fi, BrowserDir: t.TempDir()}
	tc := core.ToolContext{AccountID: "acct1", ChatID: -100123, ChatType: "group", Initiator: "person", FullAccess: true}

	out, err := Execute(context.Background(), d, tc, handoffSpec(t), json.RawMessage(`{"reason":"login"}`))
	if err != nil {
		t.Fatalf("fallback must not error: %v", err)
	}
	for _, want := range []string{"尚未能直接推播到 @cogc_choice_helper_bot", "/browser", "完成後再回覆繼續"} {
		if !strings.Contains(out, want) {
			t.Errorf("fallback missing %q: %s", want, out)
		}
	}

	// Helper bot not configured at all: same graceful fallback.
	d.InlineButtons = nil
	out, err = Execute(context.Background(), d, tc, handoffSpec(t), json.RawMessage(`{"reason":"2fa"}`))
	if err != nil || !strings.Contains(out, "/browser") {
		t.Fatalf("unconfigured helper bot: out=%q err=%v", out, err)
	}
}

func TestBrowserHandoffMissingConfig(t *testing.T) {
	st := handoffStore(t, 0)
	fi := &fakeHandoffInline{configured: true, username: "cogc_choice_helper_bot"}
	d := &Deps{Store: st, InlineButtons: fi, BrowserDir: t.TempDir()}
	tc := core.ToolContext{AccountID: "acct1", ChatID: 1, Initiator: "person", FullAccess: true}
	spec := handoffSpec(t)

	out, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"reason":"login"}`))
	if err != nil || !strings.Contains(out, "public_base_url") {
		t.Fatalf("missing base url: out=%q err=%v", out, err)
	}
	_ = st.SetSetting("public_base_url", "https://agent.kzm.pw")
	_, err = Execute(context.Background(), d, tc, spec, json.RawMessage(`{"reason":"login"}`))
	if err == nil || !strings.Contains(err.Error(), "operator_user_id") {
		t.Fatalf("missing operator: err=%v", err)
	}
	_, err = Execute(context.Background(), d, tc, spec, json.RawMessage(`{"message":"x"}`))
	if err == nil || !strings.Contains(err.Error(), "reason") {
		t.Fatalf("missing reason: err=%v", err)
	}
	if fi.calls != 0 {
		t.Fatalf("SendButtons called %d times on config errors", fi.calls)
	}
}
