package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func cacheLoginCookie(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	for _, c := range rec.Result().Cookies() {
		return c
	}
	t.Fatalf("login failed: %d", rec.Code)
	return nil
}

func TestDashboardCachedTokensAndHitRate(t *testing.T) {
	s, h := testServer(t)
	ck := cacheLoginCookie(t, h)

	// Migration added cached_tokens (idempotent ensureColumn).
	var n int
	_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('usage_logs') WHERE name='cached_tokens'`).Scan(&n)
	if n != 1 {
		t.Fatal("usage_logs.cached_tokens column missing")
	}

	// No usage yet: prompt_tokens == 0 -> hit rate 0.
	rec, out := doReq(t, h, "GET", "/api/dashboard", nil, ck)
	if rec.Code != 200 {
		t.Fatalf("dashboard: %d", rec.Code)
	}
	ut, _ := out["usage_today"].(map[string]any)
	if ut == nil || ut["cached_tokens"] != float64(0) || ut["cache_hit_rate"] != float64(0) {
		t.Fatalf("empty usage_today = %v", ut)
	}

	s.Store.UsageCached("a1", "p1", "deepseek", 1000, 50, 600)
	s.Store.UsageCached("a1", "p1", "deepseek", 1000, 50, 200)
	s.Store.Usage("a1", "p1", "other", 500, 10) // legacy path: cached 0

	rec, out = doReq(t, h, "GET", "/api/dashboard", nil, ck)
	ut, _ = out["usage_today"].(map[string]any)
	if rec.Code != 200 || ut["prompt_tokens"] != float64(2500) || ut["cached_tokens"] != float64(800) {
		t.Fatalf("usage_today = %v", ut)
	}
	if r, _ := ut["cache_hit_rate"].(float64); r < 0.3199 || r > 0.3201 {
		t.Fatalf("cache_hit_rate = %v, want 0.32", ut["cache_hit_rate"])
	}

	req := httptest.NewRequest("GET", "/api/usage", nil)
	req.AddCookie(ck)
	recA := httptest.NewRecorder()
	h.ServeHTTP(recA, req)
	var rows []map[string]any
	_ = json.Unmarshal(recA.Body.Bytes(), &rows)
	if recA.Code != 200 || len(rows) != 2 {
		t.Fatalf("usage: %d %s", recA.Code, recA.Body.String())
	}
	for _, row := range rows {
		switch row["model"] {
		case "deepseek":
			if row["cached_tokens"] != float64(800) || row["cache_hit_rate"].(float64) != 0.4 {
				t.Fatalf("deepseek row = %v", row)
			}
		case "other":
			if row["cached_tokens"] != float64(0) || row["cache_hit_rate"].(float64) != 0 {
				t.Fatalf("other row = %v", row)
			}
		}
	}

	// Persistence check.
	var sum int
	_ = s.Store.DB().QueryRow(`SELECT SUM(cached_tokens) FROM usage_logs`).Scan(&sum)
	if sum != 800 {
		t.Fatalf("persisted cached_tokens sum = %d", sum)
	}
}

func TestCacheHitRateZeroPrompt(t *testing.T) {
	if cacheHitRate(5, 0) != 0 || cacheHitRate(0, 10) != 0 || cacheHitRate(5, 10) != 0.5 || cacheHitRate(20, 10) != 1 {
		t.Fatal("cacheHitRate wrong")
	}
}
