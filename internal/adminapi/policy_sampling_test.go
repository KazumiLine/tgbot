package adminapi

import (
	"testing"
)

func TestChatPolicySamplingAndGlobalDefaultsAPI(t *testing.T) {
	_, h := testServer(t)
	c := loginCookieMR(t, h)

	// Save global defaults via PUT /api/settings.
	rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]string{
		"chat_default_sampling_mode":           "interval",
		"chat_default_sampling_interval_min":   "10",
		"chat_default_debounce_sec":            "6",
		"chat_default_lookback_count":          "25",
		"chat_default_max_concurrent_sessions": "2",
		"chat_default_reply_strategy":          "只回答與系統有關的問題",
	}, c)
	if rec.Code != 200 {
		t.Fatalf("put settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, settings := doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["chat_default_sampling_mode"] != "interval" ||
		settings["chat_default_sampling_interval_min"] != "10" ||
		settings["chat_default_debounce_sec"] != "6" ||
		settings["chat_default_lookback_count"] != "25" ||
		settings["chat_default_max_concurrent_sessions"] != "2" ||
		settings["chat_default_reply_strategy"] != "只回答與系統有關的問題" {
		t.Fatalf("unexpected global chat defaults: %v", settings)
	}

	// Reject invalid sampling_mode.
	if rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]string{"chat_default_sampling_mode": "bogus"}, c); rec.Code != 400 {
		t.Fatalf("expected 400 for bogus sampling_mode, got %d", rec.Code)
	}

	// Create and update per-chat policy with new sampling fields.
	rec, created := doReq(t, h, "POST", "/api/chat-policies", map[string]any{
		"account_id":              "a1",
		"chat_id":                 -5147910407,
		"chat_type":               "group",
		"title":                   "電投app群",
		"accepted":                true,
		"full_access":             true,
		"selective":               true,
		"sampling_mode":           "interval",
		"sampling_interval_min":   15,
		"debounce_sec":            4,
		"lookback_count":          30,
		"max_concurrent_sessions": 2,
	}, c)
	if rec.Code != 200 {
		t.Fatalf("create policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	id, _ := created["id"].(string)
	rec, _ = doReq(t, h, "PUT", "/api/chat-policies/"+id, map[string]any{
		"chat_type":               "group",
		"title":                   "電投app群",
		"accepted":                true,
		"full_access":             true,
		"selective":               true,
		"sampling_mode":           "mention_only",
		"debounce_sec":            7,
	}, c)
	if rec.Code != 200 {
		t.Fatalf("update policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec, _ := doReq(t, h, "PUT", "/api/chat-policies/"+id, map[string]any{"sampling_mode": "invalid"}, c); rec.Code != 400 {
		t.Fatalf("expected 400 for invalid policy sampling_mode, got %d", rec.Code)
	}
}
