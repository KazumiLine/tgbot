package adminapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPeopleAdminAPI(t *testing.T) {
	_, h := testServer(t)
	rec, _ := doReq(t, h, "GET", "/api/people?account_id=a1", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list: %d", rec.Code)
	}
	rec, _ = doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgagent_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no cookie")
	}
	rec, out := doReq(t, h, "POST", "/api/people", map[string]any{"account_id": "a1", "tg_user_id": "42",
		"display_name": "Alice", "role": "客戶", "trust_level": "normal", "public_notes": "pub", "private_notes": "adm-secret"}, cookie)
	if rec.Code != 200 || out["tg_user_id"] != float64(42) || out["source"] != "admin_ui" {
		t.Fatalf("create: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "PUT", "/api/people/a1/42", map[string]any{"role": "財務"}, cookie)
	if rec.Code != 200 || out["role"] != "財務" || out["private_notes"] != "adm-secret" || out["display_name"] != "Alice" {
		t.Fatalf("update: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "PUT", "/api/people/a1/42", map[string]any{"trust_level": "god"}, cookie)
	if rec.Code != 400 {
		t.Fatalf("bad trust: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "POST", "/api/people", map[string]any{"account_id": "a1"}, cookie)
	if rec.Code != 400 {
		t.Fatalf("missing id: %d %v", rec.Code, out)
	}
	req := newRawGet(t, h, "/api/people?account_id=a1", cookie)
	if req.code != 200 || !strings.Contains(req.body, "adm-secret") || !strings.Contains(req.body, "財務") {
		t.Fatalf("list: %d %s", req.code, req.body)
	}
	req = newRawGet(t, h, "/api/people?account_id=other", cookie)
	if req.code != 200 || strings.Contains(req.body, "adm-secret") {
		t.Fatalf("other account list: %d %s", req.code, req.body)
	}
	rec, _ = doReq(t, h, "DELETE", "/api/people/a1/42", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec, _ = doReq(t, h, "DELETE", "/api/people/a1/42", nil, cookie)
	if rec.Code != 404 {
		t.Fatalf("delete missing: %d", rec.Code)
	}
}

type rawResp struct {
	code int
	body string
}

func newRawGet(t *testing.T, h http.Handler, path string, c *http.Cookie) rawResp {
	t.Helper()
	req, _ := http.NewRequest("GET", path, nil)
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rawResp{rec.Code, rec.Body.String()}
}
