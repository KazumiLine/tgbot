package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"tgagent/internal/core"
	"tgagent/internal/vault"
)

// Encrypted website credential vault tools. Plaintext passwords and
// TOTP codes are never returned to the model, never put in tool
// output, and therefore never reach audit_logs.

// vaultAllowed: only full-access runs (operator private chat,
// full-access chats, full-access scheduled routines) may see or use
// saved website logins. Group members / non-full-access requests
// cannot even enumerate them.
func vaultAllowed(tc core.ToolContext) bool {
	return tc.FullAccess
}

// browserHooks are the browser operations used by
// browser_fill_credential (overridable in tests).
type browserHooks struct {
	location func(d *Deps) (string, error)
	fill     func(d *Deps, selector, value string) error
}

// vaultBrowserFill clears the input matching selector and types value
// into it with real key events (works with React-style controlled
// inputs). The secret only travels as CDP input text, never inside an
// evaluated script and never in tool output.
func vaultBrowserFill(d *Deps, selector, value string) error {
	sel := chromedp.CSS(selector)
	if err := browserDo(d,
		chromedp.WaitVisible(sel),
		chromedp.Focus(sel),
		chromedp.SetValue(sel, ""),
	); err != nil {
		return fmt.Errorf("selector not found or not fillable: %s", selector)
	}
	if err := browserDo(d, chromedp.SendKeys(sel, value)); err != nil {
		return fmt.Errorf("could not type into %s", selector)
	}
	return nil
}

var browserOps = browserHooks{
	location: func(d *Deps) (string, error) { return browserGet(d, chromedp.Location()) },
	fill:     vaultBrowserFill,
}

func vaultSpecs() []Spec {
	return []Spec{
		{Name: "vault_list", Category: CatBrowser, ReadOnly: true,
			Desc: "List saved website logins from the encrypted password vault (id, label, domain, login_url, username, has_password, has_totp, notes). Never returns passwords or TOTP codes. Full-access only. Use browser_fill_credential to fill a login into the browser.",
			Schema: objSchema(`"query":` + strProp("optional search text (label, domain, username, notes)") +
				`,"domain":` + strProp("optional domain or URL to filter by, e.g. eastx.ai")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Vault == nil {
					return "", fmt.Errorf("vault unavailable")
				}
				if !vaultAllowed(tc) {
					return "", fmt.Errorf("vault_list 僅限完整權限（full-access）對話使用")
				}
				cs, err := d.Vault.List(tc.AccountID, false, argStr(args, "query"), argStr(args, "domain"))
				if err != nil {
					return "", err
				}
				type item struct {
					ID          string `json:"id"`
					Label       string `json:"label"`
					Domain      string `json:"domain"`
					LoginURL    string `json:"login_url"`
					Username    string `json:"username"`
					HasPassword bool   `json:"has_password"`
					HasTOTP     bool   `json:"has_totp"`
					Notes       string `json:"notes"`
					Shared      bool   `json:"shared"`
				}
				out := make([]item, 0, len(cs))
				for _, c := range cs {
					out = append(out, item{c.ID, c.Label, c.Domain, c.LoginURL, c.Username, c.HasPassword, c.HasTOTP, c.Notes, c.AccountID == ""})
				}
				return jsonOut(map[string]any{"credentials": out, "count": len(out)})
			}},
		{Name: "browser_fill_credential", Category: CatBrowser,
			Desc: "Fill a saved vault credential (username, password, or current 6-digit TOTP code) directly into a browser input. The backend first checks that the current page's domain matches the credential's domain, then decrypts and types the value itself. The secret is never returned. Full-access only. Never ask the user for passwords in chat.",
			Schema: objSchema(`"credential_id":`+strProp("credential id from vault_list")+
				`,"selector":`+strProp("CSS selector of the input to fill, e.g. #password")+
				`,"field":{"type":"string","enum":["username","password","totp"],"description":"which value to fill"}`,
				"credential_id", "selector", "field"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Vault == nil {
					return "", fmt.Errorf("vault unavailable")
				}
				if !vaultAllowed(tc) || tc.ReadOnly {
					return "", fmt.Errorf("browser_fill_credential 僅限完整權限（full-access）對話使用")
				}
				id := strings.TrimSpace(argStr(args, "credential_id"))
				selector := strings.TrimSpace(argStr(args, "selector"))
				field := strings.ToLower(strings.TrimSpace(argStr(args, "field")))
				if id == "" || selector == "" {
					return "", fmt.Errorf("credential_id and selector are required")
				}
				if field != "username" && field != "password" && field != "totp" {
					return "", fmt.Errorf("field must be username, password or totp")
				}
				cred, err := d.Vault.GetForAccount(id, tc.AccountID)
				if err != nil {
					return "", fmt.Errorf("credential not found: %s", id)
				}
				// Verify the live page BEFORE decrypting anything.
				pageURL, err := browserOps.location(d)
				if err != nil {
					return "", fmt.Errorf("cannot read current browser URL: %v", err)
				}
				host, ok := vault.MatchDomain(pageURL, cred.Domain)
				if !ok {
					shown := host
					if shown == "" {
						shown = "(no http(s) host)"
					}
					return "", fmt.Errorf("domain mismatch: current page %s does not match credential domain %s", shown, cred.Domain)
				}
				value, _, err := d.Vault.SecretFor(id, tc.AccountID, field, time.Now())
				if err != nil {
					return "", err
				}
				if err := browserOps.fill(d, selector, value); err != nil {
					// Do not wrap errors that might echo page state with the value.
					msg := err.Error()
					if value != "" && strings.Contains(msg, value) {
						msg = "browser fill error"
					}
					return "", fmt.Errorf("could not fill %s into %s: %s", field, selector, msg)
				}
				return jsonOut(map[string]any{"ok": true, "filled": field, "selector": selector, "host": host})
			}},
	}
}
