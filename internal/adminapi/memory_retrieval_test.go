package adminapi

import (
	"net/http"
	"strings"
	"testing"

	"tgagent/internal/store"
)

func loginCookieMR(t *testing.T, h http.Handler) *http.Cookie {
	rec, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgagent_session" {
			return c
		}
	}
	t.Fatal("no cookie")
	return nil
}

func TestMemoryPinAndSettingsAPI(t *testing.T) {
	s, h := testServer(t)
	c := loginCookieMR(t, h)
	m, _ := s.Memory.AddApproved("a1", "private", 7, "規則", "learning:operator:7")
	if rec, _ := doReq(t, h, "POST", "/api/memories/"+m.ID+"/pin", nil, c); rec.Code != 200 {
		t.Fatalf("pin %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := s.Memory.GetFull(m.ID); !got.Pinned {
		t.Fatal("not pinned")
	}
	if rec, _ := doReq(t, h, "POST", "/api/memories/"+m.ID+"/unpin", nil, c); rec.Code != 200 {
		t.Fatalf("unpin %d", rec.Code)
	}
	if got, _ := s.Memory.GetFull(m.ID); got.Pinned {
		t.Fatal("still pinned")
	}
	if rec, _ := doReq(t, h, "POST", "/api/memories/nope/pin", nil, c); rec.Code != 404 {
		t.Fatalf("missing pin %d", rec.Code)
	}

	_, settings := doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["memory_retrieval_mode"] != "legacy" {
		t.Fatalf("default mode %v", settings["memory_retrieval_mode"])
	}
	rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]any{
		"memory_retrieval_mode": "retrieval", "memory_retrieval_top_k": "5",
		"memory_embedding_provider": "openai", "memory_embedding_api_key": "sk-secret-embed",
	}, c)
	if rec.Code != 200 {
		t.Fatalf("put %d %s", rec.Code, rec.Body.String())
	}
	if enc := s.Store.GetSetting("memory_embedding_api_key_enc"); enc == "" || strings.Contains(enc, "sk-secret") {
		t.Fatalf("key not encrypted: %q", enc)
	}
	_, settings = doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["memory_retrieval_mode"] != "retrieval" || settings["memory_retrieval_top_k"] != "5" || settings["memory_embedding_api_key_set"] != true {
		t.Fatalf("settings %v", settings)
	}
	if _, ok := settings["memory_embedding_api_key"]; ok {
		t.Fatal("api key exposed")
	}
	if rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]any{"memory_retrieval_mode": "bogus"}, c); rec.Code != 400 {
		t.Fatalf("bogus mode %d", rec.Code)
	}
	if rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]any{"memory_retrieval_top_k": "-1"}, c); rec.Code != 400 {
		t.Fatalf("bad topk %d", rec.Code)
	}
}

func TestAdminApproveSupersede(t *testing.T) {
	s, h := testServer(t)
	c := loginCookieMR(t, h)
	old, _ := s.Memory.AddApproved("a1", "private", 7, "舊", "operator:7")
	p, _ := s.Memory.ProposeReplacing("a1", "private", 7, "新", "learning:operator:7", old.ID)
	if rec, _ := doReq(t, h, "POST", "/api/memories/"+p.ID+"/approve", nil, c); rec.Code != 200 {
		t.Fatalf("approve %d", rec.Code)
	}
	if o, _ := s.Memory.GetFull(old.ID); o.Status != "superseded" || o.SupersededBy != p.ID {
		t.Fatalf("old=%+v", o)
	}
	_ = store.Now
}
