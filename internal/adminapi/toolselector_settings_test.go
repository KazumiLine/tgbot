package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func loginCookieTS(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	cs := rec.Result().Cookies()
	if len(cs) == 0 {
		t.Fatal("no cookie")
	}
	return cs[0]
}

func listJSON(t *testing.T, h http.Handler, path string, c *http.Cookie) []map[string]any {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func findID(rows []map[string]any, id string) map[string]any {
	for _, r := range rows {
		if r["id"] == id {
			return r
		}
	}
	return nil
}

func TestToolSelectorAndThinkingSettingsRoundTrip(t *testing.T) {
	_, h := testServer(t)
	c := loginCookieTS(t, h)

	// Profile without thinking field defaults to on (1).
	rec, out := doReq(t, h, "POST", "/api/model-profiles", map[string]any{"name": "eastx", "provider": "openai", "model": "ds"}, c)
	if rec.Code != 200 {
		t.Fatalf("create profile %d", rec.Code)
	}
	p1 := out["id"].(string)
	rec, out = doReq(t, h, "POST", "/api/model-profiles", map[string]any{"name": "qwen", "provider": "openai", "model": "q", "thinking": false}, c)
	p2 := out["id"].(string)
	rows := listJSON(t, h, "/api/model-profiles", c)
	if findID(rows, p1)["thinking"] != float64(1) || findID(rows, p2)["thinking"] != float64(0) {
		t.Fatalf("profiles: %v", rows)
	}
	// Update without thinking keeps it; with thinking changes it.
	doReq(t, h, "PUT", "/api/model-profiles/"+p2, map[string]any{"name": "qwen2", "provider": "openai", "model": "q"}, c)
	if findID(listJSON(t, h, "/api/model-profiles", c), p2)["thinking"] != float64(0) {
		t.Fatal("omitted thinking should be kept")
	}
	doReq(t, h, "PUT", "/api/model-profiles/"+p2, map[string]any{"name": "qwen2", "provider": "openai", "model": "q", "thinking": true}, c)
	if findID(listJSON(t, h, "/api/model-profiles", c), p2)["thinking"] != float64(1) {
		t.Fatal("thinking should turn on")
	}

	// Account: defaults empty.
	rec, out = doReq(t, h, "POST", "/api/accounts", map[string]any{"name": "a", "model_profile_id": p1}, c)
	if rec.Code != 200 {
		t.Fatalf("create account %d %v", rec.Code, out)
	}
	aid := out["id"].(string)
	a := findID(listJSON(t, h, "/api/accounts", c), aid)
	if a["tool_selector_profile_id"] != "" || a["tool_selector_fallback_profile_id"] != "" {
		t.Fatalf("defaults: %v", a)
	}
	// Save primary + fallback.
	rec, _ = doReq(t, h, "PUT", "/api/accounts/"+aid, map[string]any{"name": "a", "model_profile_id": p1,
		"tool_selector_profile_id": p2, "tool_selector_fallback_profile_id": p1}, c)
	if rec.Code != 200 {
		t.Fatalf("update %d", rec.Code)
	}
	a = findID(listJSON(t, h, "/api/accounts", c), aid)
	if a["tool_selector_profile_id"] != p2 || a["tool_selector_fallback_profile_id"] != p1 {
		t.Fatalf("saved: %v", a)
	}
	// Update omitting the fields (e.g. persona save) keeps them.
	doReq(t, h, "PUT", "/api/accounts/"+aid, map[string]any{"name": "a", "model_profile_id": p1, "persona": "x"}, c)
	a = findID(listJSON(t, h, "/api/accounts", c), aid)
	if a["tool_selector_profile_id"] != p2 || a["tool_selector_fallback_profile_id"] != p1 {
		t.Fatalf("omitted fields reset: %v", a)
	}
	// Clearing with empty string / 0.
	doReq(t, h, "PUT", "/api/accounts/"+aid, map[string]any{"name": "a", "model_profile_id": p1,
		"tool_selector_profile_id": "", "tool_selector_fallback_profile_id": 0}, c)
	a = findID(listJSON(t, h, "/api/accounts", c), aid)
	if a["tool_selector_profile_id"] != "" || a["tool_selector_fallback_profile_id"] != "" {
		t.Fatalf("clear: %v", a)
	}
	// Create with selector fields.
	rec, out = doReq(t, h, "POST", "/api/accounts", map[string]any{"name": "b", "tool_selector_profile_id": p2}, c)
	bid := out["id"].(string)
	if findID(listJSON(t, h, "/api/accounts", c), bid)["tool_selector_profile_id"] != p2 {
		t.Fatal("create with selector")
	}
}
