package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCursorSettingsAndTestConnection(t *testing.T) {
	const secretKey = "key_admin_cursor_secret_777"

	cursorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/me" {
			http.NotFound(w, r)
			return
		}
		user, _, ok := r.BasicAuth()
		if !ok || user != secretKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("{\"error\":\"invalid api key\"}"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"apiKeyName": "Maomao Prod Key",
			"userEmail":  "moumoux001@gmail.com",
			"createdAt":  "2026-12-30T00:00:00Z",
		})
	}))
	defer cursorSrv.Close()

	srv, h := testServer(t)
	srv.CursorAPIBaseURL = cursorSrv.URL

	loginRec, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	if loginRec.Code != 200 || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	// 1. Initially unset, defaults returned.
	rec, initial := doReq(t, h, "GET", "/api/settings", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("GET /api/settings = %d %s", rec.Code, rec.Body.String())
	}
	if initial["cursor_api_key_set"] != false {
		t.Fatalf("expected cursor_api_key_set=false, got %v", initial["cursor_api_key_set"])
	}
	if initial["cursor_env_type"] != "machine" || initial["cursor_env_name"] != "vultr" {
		t.Fatalf("unexpected default cursor env: %v / %v", initial["cursor_env_type"], initial["cursor_env_name"])
	}

	// 2. Save Cursor API key + target settings.
	rec, _ = doReq(t, h, "PUT", "/api/settings", map[string]string{
		"cursor_api_key":       secretKey,
		"cursor_env_type":      "machine",
		"cursor_env_name":      "vultr",
		"cursor_repo_url":      "https://gitlab.com/pp888/dc-cog-clone",
		"cursor_repo_ref":      "master",
		"cursor_model":         "claude-4.5-sonnet-thinking",
		"cursor_project_repos": "/var/www/html/dc-cog-clone=https://gitlab.com/pp888/dc-cog-clone@master",
	}, cookie)
	if rec.Code != 200 {
		t.Fatalf("PUT /api/settings = %d %s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/settings shows set=true and NEVER leaks the plaintext key.
	rec, after := doReq(t, h, "GET", "/api/settings", nil, cookie)
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("plaintext cursor_api_key leaked in GET /api/settings!")
	}
	if after["cursor_api_key_set"] != true || after["cursor_repo_url"] != "https://gitlab.com/pp888/dc-cog-clone" {
		t.Fatalf("unexpected saved settings: %+v", after)
	}

	// 4. Test connection uses saved encrypted key and never echoes it.
	rec, testOut := doReq(t, h, "POST", "/api/settings/cursor/test", map[string]string{}, cookie)
	if rec.Code != 200 {
		t.Fatalf("POST /api/settings/cursor/test = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("plaintext cursor_api_key leaked in test response!")
	}
	if testOut["ok"] != true || testOut["api_key_name"] != "Maomao Prod Key" {
		t.Fatalf("expected ok + apiKeyName, got: %+v", testOut)
	}

	// 5. Clear key with "-".
	rec, _ = doReq(t, h, "PUT", "/api/settings", map[string]string{"cursor_api_key": "-"}, cookie)
	if rec.Code != 200 {
		t.Fatalf("clear key = %d", rec.Code)
	}
	_, after = doReq(t, h, "GET", "/api/settings", nil, cookie)
	if after["cursor_api_key_set"] != false {
		t.Fatalf("expected cursor_api_key_set=false after clear, got %v", after["cursor_api_key_set"])
	}
}
