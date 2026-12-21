package adminapi

import (
	"net/http"
	"strings"
	"testing"

	"tgagent/internal/vault"
)

func TestVaultAdminAPI(t *testing.T) {
	s, h := testServer(t)
	s.Vault = vault.New(s.Store, s.Secrets)
	rec, _ := doReq(t, h, "GET", "/api/vault", nil, nil)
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
	req := newRawGet(t, h, "/api/vault", cookie)
	if req.code != 200 || strings.TrimSpace(req.body) != "[]" {
		t.Fatalf("empty list: %d %s", req.code, req.body)
	}
	const pw = "AdminPW-never-echo-1"
	const totp = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	rec, out := doReq(t, h, "POST", "/api/vault", map[string]any{"label": "EastX", "domain": "https://EastX.AI/en/login",
		"username": "bob", "password": pw, "totp_secret": totp, "login_url": "https://eastx.ai/en/login"}, cookie)
	if rec.Code != 200 || out["domain"] != "eastx.ai" || out["has_password"] != true || out["has_totp"] != true {
		t.Fatalf("create: %d %v", rec.Code, out)
	}
	id, _ := out["id"].(string)
	for _, k := range []string{"password", "totp_secret", "password_enc", "totp_secret_enc"} {
		if _, ok := out[k]; ok {
			t.Errorf("create response contains %s", k)
		}
	}
	rec, _ = doReq(t, h, "POST", "/api/vault", map[string]any{"label": "bad"}, cookie)
	if rec.Code != 400 {
		t.Fatalf("missing domain: %d", rec.Code)
	}
	rec, _ = doReq(t, h, "POST", "/api/vault", map[string]any{"domain": "x.example", "totp_secret": "0189!!"}, cookie)
	if rec.Code != 400 {
		t.Fatalf("bad totp: %d", rec.Code)
	}

	// update with empty password/totp preserves
	rec, out = doReq(t, h, "PUT", "/api/vault/"+id, map[string]any{"label": "EastX 2", "password": "", "totp_secret": ""}, cookie)
	if rec.Code != 200 || out["label"] != "EastX 2" || out["has_password"] != true || out["has_totp"] != true || out["username"] != "bob" {
		t.Fatalf("update preserve: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "PUT", "/api/vault/"+id, map[string]any{"clear_totp": true}, cookie)
	if rec.Code != 200 || out["has_totp"] != false || out["has_password"] != true {
		t.Fatalf("clear totp: %d %v", rec.Code, out)
	}
	rec, _ = doReq(t, h, "PUT", "/api/vault/nope", map[string]any{"label": "x"}, cookie)
	if rec.Code != 404 {
		t.Fatalf("update missing: %d", rec.Code)
	}
	req = newRawGet(t, h, "/api/vault", cookie)
	if req.code != 200 || !strings.Contains(req.body, "EastX 2") || strings.Contains(req.body, pw) || strings.Contains(req.body, totp) || strings.Contains(req.body, "_enc") {
		t.Fatalf("list: %d %s", req.code, req.body)
	}
	var enc string
	_ = s.Store.DB().QueryRow("SELECT password_enc FROM vault_credentials WHERE id=?", id).Scan(&enc)
	if enc == "" || strings.Contains(enc, pw) || strings.Contains(req.body, enc) {
		t.Fatalf("password not encrypted or blob exposed")
	}
	rec, _ = doReq(t, h, "DELETE", "/api/vault/"+id, nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("delete: %d", rec.Code)
	}
	rec, _ = doReq(t, h, "DELETE", "/api/vault/"+id, nil, cookie)
	if rec.Code != 404 {
		t.Fatalf("delete missing: %d", rec.Code)
	}
	rec, _ = doReq(t, h, "POST", "/api/vault", map[string]any{"domain": "x.example"}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create: %d", rec.Code)
	}
}
