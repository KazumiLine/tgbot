package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
	"tgagent/internal/vault"
)

type fakeBrowser struct {
	url    string
	filled map[string]string
	calls  int
}

func setupVaultTools(t *testing.T, pageURL string) (*Deps, *vault.Service, *fakeBrowser, func()) {
	t.Helper()
	st := testStore(t)
	box, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	v := vault.New(st, box)
	fb := &fakeBrowser{url: pageURL, filled: map[string]string{}}
	old := browserOps
	browserOps = browserHooks{
		location: func(d *Deps) (string, error) { return fb.url, nil },
		fill: func(d *Deps, selector, value string) error {
			fb.calls++
			fb.filled[selector] = value
			return nil
		},
	}
	return &Deps{Store: st, Vault: v}, v, fb, func() { browserOps = old }
}

func sp(s string) *string { return &s }

func auditDump(t *testing.T, d *Deps) string {
	t.Helper()
	rows, err := d.Store.DB().Query("SELECT tool,args,result,error FROM audit_logs")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var a, c, r, e string
		_ = rows.Scan(&a, &c, &r, &e)
		fmt.Fprintf(&b, "%s|%s|%s|%s\n", a, c, r, e)
	}
	return b.String()
}

func fillArgs(id, sel, field string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"credential_id": id, "selector": sel, "field": field})
	return b
}

func TestVaultToolsPermissionsAndNoLeak(t *testing.T) {
	d, v, fb, restore := setupVaultTools(t, "https://app.eastx.ai/login")
	defer restore()
	ctx := context.Background()
	run := func(name string, tc core.ToolContext, args json.RawMessage) (string, error) {
		return Execute(ctx, d, tc, specByName(t, name), args)
	}
	const pw = "VaultPW-DoNotLeak-42"
	const totpSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	c, err := v.Create(vault.Input{Label: sp("EastX"), Domain: sp("eastx.ai"), Username: sp("bob"), Password: sp(pw), TOTPSecret: sp(totpSecret)})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := v.Create(vault.Input{AccountID: sp("other"), Domain: sp("eastx.ai"), Password: sp("other-secret")})

	opDM := core.ToolContext{AccountID: "a1", ChatType: "private", Initiator: "operator", FullAccess: true, RunID: "1"}
	routine := core.ToolContext{AccountID: "a1", ChatType: "private", Initiator: "routine", FullAccess: true, RunID: "2"}
	member := core.ToolContext{AccountID: "a1", ChatType: "supergroup", Initiator: "member", RunID: "3"}
	memberOp := core.ToolContext{AccountID: "a1", ChatType: "supergroup", Initiator: "operator", RunID: "4"} // operator but not full access
	proactive := core.ToolContext{AccountID: "a1", Initiator: "proactive", ReadOnly: true, FullAccess: true, RunID: "5"}

	for _, tc := range []core.ToolContext{opDM, routine} {
		out, err := run("vault_list", tc, json.RawMessage("{}"))
		if err != nil || !strings.Contains(out, c.ID) || !strings.Contains(out, "\"has_password\":true") || !strings.Contains(out, "\"has_totp\":true") {
			t.Fatalf("vault_list %s: %q %v", tc.Initiator, out, err)
		}
		if strings.Contains(out, other.ID) || strings.Contains(out, pw) || strings.Contains(out, totpSecret) || strings.Contains(out, "_enc") {
			t.Fatalf("vault_list leaked or crossed accounts: %q", out)
		}
	}
	for _, tc := range []core.ToolContext{member, memberOp} {
		if out, err := run("vault_list", tc, json.RawMessage("{}")); err == nil {
			t.Errorf("non-full-access %s/%s listed vault: %q", tc.Initiator, tc.ChatType, out)
		}
		if _, err := run("browser_fill_credential", tc, fillArgs(c.ID, "#p", "password")); err == nil {
			t.Errorf("non-full-access %s filled credential", tc.Initiator)
		}
	}
	if _, err := run("browser_fill_credential", proactive, fillArgs(c.ID, "#p", "password")); err == nil {
		t.Error("read-only run filled credential")
	}
	if fb.calls != 0 {
		t.Fatalf("browser filled despite denial: %d", fb.calls)
	}

	for _, f := range []struct{ field, sel string }{{"username", "#user"}, {"password", "#password"}, {"totp", "#otp"}} {
		out, err := run("browser_fill_credential", opDM, fillArgs(c.ID, f.sel, f.field))
		if err != nil || !strings.Contains(out, "\"ok\":true") || !strings.Contains(out, "\"host\":\"app.eastx.ai\"") {
			t.Fatalf("fill %s: %q %v", f.field, out, err)
		}
		if strings.Contains(out, pw) || (f.field == "totp" && strings.Contains(out, fb.filled["#otp"])) {
			t.Fatalf("fill output leaked: %q", out)
		}
	}
	if fb.filled["#user"] != "bob" || fb.filled["#password"] != pw {
		t.Fatalf("filled values wrong: %v", fb.filled)
	}
	want, _ := vault.GenerateTOTP(totpSecret, time.Now())
	wantPrev, _ := vault.GenerateTOTP(totpSecret, time.Now().Add(-30*time.Second))
	if fb.filled["#otp"] != want && fb.filled["#otp"] != wantPrev {
		t.Fatalf("totp filled %q want %q", fb.filled["#otp"], want)
	}

	if _, err := run("browser_fill_credential", routine, fillArgs(other.ID, "#p", "password")); err == nil {
		t.Error("used another account's credential")
	}
	if _, err := run("browser_fill_credential", opDM, fillArgs(c.ID, "#p", "all")); err == nil {
		t.Error("invalid field accepted")
	}

	dump := auditDump(t, d)
	for _, secret := range []string{pw, totpSecret, "other-secret", fb.filled["#otp"]} {
		if secret != "" && strings.Contains(dump, secret) {
			t.Errorf("audit_logs contain secret %q:\n%s", secret, dump)
		}
	}
	if !strings.Contains(dump, "browser_fill_credential") {
		t.Error("audit missing fill calls")
	}
}

func TestVaultFillDomainMismatch(t *testing.T) {
	d, v, fb, restore := setupVaultTools(t, "")
	defer restore()
	ctx := context.Background()
	c, _ := v.Create(vault.Input{Domain: sp("eastx.ai"), Username: sp("bob"), Password: sp("pw-mismatch")})
	op := core.ToolContext{AccountID: "a1", ChatType: "private", Initiator: "operator", FullAccess: true, RunID: "m"}
	for i, page := range []string{"https://evil-eastx.ai/login", "https://eastx.ai.evil.com/", "javascript:alert(1)", "data:text/html,x", "file:///etc/passwd", "about:blank", ""} {
		fb.url = page
		_, err := Execute(ctx, d, op, specByName(t, "browser_fill_credential"), fillArgs(c.ID, fmt.Sprintf("#p%d", i), "password"))
		if err == nil || !strings.Contains(err.Error(), "domain mismatch") {
			t.Errorf("page %q: err=%v", page, err)
		}
	}
	if fb.calls != 0 {
		t.Fatalf("filled on mismatched domain: %v", fb.filled)
	}
	if dump := auditDump(t, d); strings.Contains(dump, "pw-mismatch") {
		t.Error("audit leaked password")
	}
}

// TestVaultFillRealBrowser drives a real headless Chrome against a local
// login page served as http://localhost:<port>.
func TestVaultFillRealBrowser(t *testing.T) {
	if findChromium() == "" {
		t.Skip("no chromium")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body><form><input id=\"user\"><input id=\"password\" type=\"password\"><input id=\"otp\"></form></body></html>")
	}))
	defer srv.Close()
	st := testStore(t)
	box, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	v := vault.New(st, box)
	dir, _ := os.MkdirTemp("", "vault-browser-*")
	defer os.RemoveAll(dir)
	d := &Deps{Store: st, Vault: v, BrowserDir: dir}
	ctx := context.Background()
	op := core.ToolContext{AccountID: "a1", ChatType: "private", Initiator: "operator", FullAccess: true, RunID: "rb"}

	pw := "P@ss\"w0rd'\\<>&e"
	c, _ := v.Create(vault.Input{Domain: sp("localhost"), Username: sp("alice"), Password: sp(pw), TOTPSecret: sp("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")})
	nav := func(u string) {
		if _, err := Execute(ctx, d, op, specByName(t, "browser_navigate"), json.RawMessage(fmt.Sprintf("{\"url\":%q}", u))); err != nil {
			t.Fatal(err)
		}
	}
	nav(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/login")
	for _, f := range []struct{ field, sel string }{{"username", "#user"}, {"password", "#password"}, {"totp", "#otp"}} {
		out, err := Execute(ctx, d, op, specByName(t, "browser_fill_credential"), fillArgs(c.ID, f.sel, f.field))
		if err != nil || !strings.Contains(out, "\"host\":\"localhost\"") || strings.Contains(out, pw) {
			t.Fatalf("fill %s: %q %v", f.field, out, err)
		}
	}
	readVal := func(sel string) string {
		s, err := browserGet(d, chromedpValue(sel))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := readVal("#user"); got != "alice" {
		t.Errorf("user=%q", got)
	}
	if got := readVal("#password"); got != pw {
		t.Errorf("password field mismatch (len got %d want %d)", len(got), len(pw))
	}
	if got := readVal("#otp"); len(got) != 6 {
		t.Errorf("otp=%q", got)
	}
	_, _ = Execute(ctx, d, op, specByName(t, "browser_fill_credential"), fillArgs(c.ID, "#password", "password"))
	if got := readVal("#password"); got != pw {
		t.Errorf("refill appended: len %d want %d", len(got), len(pw))
	}
	if _, err := Execute(ctx, d, op, specByName(t, "browser_fill_credential"), fillArgs(c.ID, "#nope", "password")); err == nil || strings.Contains(err.Error(), pw) {
		t.Errorf("missing selector err=%v", err)
	}
	nav(srv.URL + "/login")
	if _, err := Execute(ctx, d, op, specByName(t, "browser_fill_credential"), fillArgs(c.ID, "#otp", "password")); err == nil || !strings.Contains(err.Error(), "domain mismatch") {
		t.Errorf("127.0.0.1 should mismatch localhost: %v", err)
	}
	if got := readVal("#password"); got != "" {
		t.Errorf("password filled on mismatched host")
	}
	if dump := auditDump(t, d); strings.Contains(dump, pw) {
		t.Error("audit leaked password")
	}
}
