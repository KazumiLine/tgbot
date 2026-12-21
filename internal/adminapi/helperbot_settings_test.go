package adminapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestHelperBotTokenSettingsSaveMaskAndClear(t *testing.T) {
	s, h := testServer(t)
	rec0, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	var cookie *http.Cookie
	for _, c := range rec0.Result().Cookies() {
		if c.Name == "tgagent_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	changed := 0
	s.OnSettingsChanged = func() { changed++ }
	s.HelperBotUsername = func() string { return "helper_bot" }

	const tok = "123456789:AAHsecretTOKENvalue"
	rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]any{"helper_bot_token": tok}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("put status %d: %s", rec.Code, rec.Body.String())
	}
	if changed != 1 {
		t.Fatalf("OnSettingsChanged called %d times", changed)
	}
	enc := s.Store.GetSetting("helper_bot_token_enc")
	if enc == "" || strings.Contains(enc, "secretTOKEN") {
		t.Fatalf("token not stored encrypted: %q", enc)
	}
	if dec, err := s.Secrets.DecryptString(enc); err != nil || dec != tok {
		t.Fatalf("decrypt mismatch: %q %v", dec, err)
	}

	rec, out := doReq(t, h, "GET", "/api/settings", nil, cookie)
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "secretTOKEN") || strings.Contains(rec.Body.String(), tok) {
		t.Fatalf("GET /api/settings leaked token: %s", rec.Body.String())
	}
	if out["helper_bot_token_set"] != true || out["helper_bot_username"] != "helper_bot" {
		t.Fatalf("settings flags: %v", out)
	}
	if _, ok := out["helper_bot_token"]; ok {
		t.Fatal("raw helper_bot_token key present in GET")
	}

	// Blank keeps the existing token.
	_, _ = doReq(t, h, "PUT", "/api/settings", map[string]any{"helper_bot_token": ""}, cookie)
	if s.Store.GetSetting("helper_bot_token_enc") != enc {
		t.Fatal("blank token changed stored value")
	}

	// "-" clears.
	_, _ = doReq(t, h, "PUT", "/api/settings", map[string]any{"helper_bot_token": "-"}, cookie)
	if s.Store.GetSetting("helper_bot_token_enc") != "" {
		t.Fatal("token not cleared")
	}
	_, out = doReq(t, h, "GET", "/api/settings", nil, cookie)
	if out["helper_bot_token_set"] != false {
		t.Fatalf("helper_bot_token_set after clear: %v", out["helper_bot_token_set"])
	}
	if changed != 3 {
		t.Fatalf("OnSettingsChanged calls %d", changed)
	}
}
