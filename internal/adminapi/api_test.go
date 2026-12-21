package adminapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tgagent/internal/memory"
	"tgagent/internal/scheduler"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/wallet"
)

func testServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, _ := secrets.NewBox([]byte("test-master-key-material-0123456789"))
	s := &Server{Store: st, Secrets: sec, DataDir: dir, AdminUser: "admin", AdminPass: "test-password-123",
		Wallet: wallet.New(st, sec), Scheduler: scheduler.New(st), Memory: memory.New(st)}
	if _, err := s.EnsureAdmin(); err != nil {
		t.Fatal(err)
	}
	return s, s.Handler()
}

func doReq(t *testing.T, h http.Handler, method, path string, body any, cookie *http.Cookie) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestLoginAndCRUD(t *testing.T) {
	_, h := testServer(t)
	// unauthorized
	rec, _ := doReq(t, h, "GET", "/api/dashboard", nil, nil)
	if rec.Code != 401 {
		t.Fatalf("want 401 got %d", rec.Code)
	}
	// wrong password
	rec, _ = doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "wrong"}, nil)
	if rec.Code != 401 {
		t.Fatalf("want 401 got %d", rec.Code)
	}
	// login
	rec, out := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	if rec.Code != 200 || out["ok"] != true {
		t.Fatalf("login: %d %v", rec.Code, out)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgagent_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	// dashboard
	rec, out = doReq(t, h, "GET", "/api/dashboard", nil, cookie)
	if rec.Code != 200 || out["counts"] == nil {
		t.Fatalf("dashboard: %d %v", rec.Code, out)
	}
	// create model profile with key; list must not expose key
	rec, out = doReq(t, h, "POST", "/api/model-profiles", map[string]any{
		"name": "main", "provider": "openai", "base_url": "https://api.example.com/v1",
		"model": "gpt-x", "api_key": "sk-secret", "temperature": 0.7, "max_tokens": 4096}, cookie)
	if rec.Code != 200 {
		t.Fatalf("create profile: %d %v", rec.Code, out)
	}
	req := httptest.NewRequest("GET", "/api/model-profiles", nil)
	req.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if bytes.Contains(rec2.Body.Bytes(), []byte("sk-secret")) {
		t.Fatal("api key leaked in list")
	}
	// create account (flex model_profile_id as number 0 from frontend)
	rec, out = doReq(t, h, "POST", "/api/accounts", map[string]any{
		"name": "agent1", "persona": "hi", "operator_user_id": 12345, "model_profile_id": 0}, cookie)
	if rec.Code != 200 || out["id"] == nil {
		t.Fatalf("create account: %d %v", rec.Code, out)
	}
	// settings round trip, secret not echoed
	rec, _ = doReq(t, h, "PUT", "/api/settings", map[string]any{
		"global_instructions": "be nice", "cursor_api_key": "cur-secret"}, cookie)
	if rec.Code != 200 {
		t.Fatalf("put settings %d", rec.Code)
	}
	rec, out = doReq(t, h, "GET", "/api/settings", nil, cookie)
	if out["global_instructions"] != "be nice" || out["cursor_api_key_set"] != true {
		t.Fatalf("settings: %v", out)
	}
}
