package adminapi

import (
	"strings"
	"testing"
)

func TestDecisionSettingsAPI(t *testing.T) {
	s, h := testServer(t)
	c := loginCookieMR(t, h)

	_, settings := doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["decision_provider"] != "off" {
		t.Fatalf("default provider = %v", settings["decision_provider"])
	}
	if settings["gemini_api_key_set"] != false || settings["cloudflare_api_token_set"] != false {
		t.Fatalf("keys should be unset by default: %v", settings)
	}
	if settings["decision_tool_selection"] != "false" || settings["decision_selective_reply"] != "false" || settings["decision_memory_rerank"] != "false" {
		t.Fatalf("toggles should default false: %v", settings)
	}

	rec, _ := doReq(t, h, "PUT", "/api/settings", map[string]any{
		"decision_provider":          "gemini",
		"gemini_api_key":             "AIza-secret-test-key",
		"gemini_decision_model":      "gemini-decision-2",
		"cloudflare_account_id":      "cf-acct-123",
		"cloudflare_api_token":       "cf-secret-token",
		"clef_model":                 "@cf/cloudflare/clef-2",
		"decision_tool_selection":    "true",
		"decision_selective_reply":   "true",
		"decision_memory_rerank":     "true",
		"decision_tool_threshold":    "0.55",
		"decision_reply_threshold":   "0.75",
		"decision_memory_threshold":  "0.6",
		"decision_memory_candidates": "25",
	}, c)
	if rec.Code != 200 {
		t.Fatalf("put %d %s", rec.Code, rec.Body.String())
	}

	if enc := s.Store.GetSetting("gemini_api_key_enc"); enc == "" || strings.Contains(enc, "AIza-secret") {
		t.Fatalf("gemini key not encrypted: %q", enc)
	}
	if enc := s.Store.GetSetting("cloudflare_api_token_enc"); enc == "" || strings.Contains(enc, "cf-secret") {
		t.Fatalf("cf token not encrypted: %q", enc)
	}

	_, settings = doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["decision_provider"] != "gemini" ||
		settings["gemini_api_key_set"] != true ||
		settings["cloudflare_api_token_set"] != true ||
		settings["cloudflare_account_id"] != "cf-acct-123" ||
		settings["decision_tool_selection"] != "true" ||
		settings["decision_selective_reply"] != "true" ||
		settings["decision_memory_rerank"] != "true" ||
		settings["decision_tool_threshold"] != "0.55" ||
		settings["decision_reply_threshold"] != "0.75" ||
		settings["decision_memory_threshold"] != "0.6" ||
		settings["decision_memory_candidates"] != "25" {
		t.Fatalf("unexpected settings: %v", settings)
	}
	if _, exposed := settings["gemini_api_key"]; exposed {
		t.Fatal("gemini_api_key exposed in GET")
	}
	if _, exposed := settings["cloudflare_api_token"]; exposed {
		t.Fatal("cloudflare_api_token exposed in GET")
	}

	// Clearing keys with "-"
	rec, _ = doReq(t, h, "PUT", "/api/settings", map[string]any{
		"gemini_api_key":       "-",
		"cloudflare_api_token": "-",
	}, c)
	if rec.Code != 200 {
		t.Fatalf("clear %d", rec.Code)
	}
	_, settings = doReq(t, h, "GET", "/api/settings", nil, c)
	if settings["gemini_api_key_set"] != false || settings["cloudflare_api_token_set"] != false {
		t.Fatalf("keys should be cleared: %v", settings)
	}

	// Validation checks
	for _, bad := range []map[string]any{
		{"decision_provider": "openai"},
		{"decision_tool_selection": "maybe"},
		{"decision_tool_threshold": "1.5"},
		{"decision_reply_threshold": "0"},
		{"decision_memory_candidates": "999"},
	} {
		if rec, _ := doReq(t, h, "PUT", "/api/settings", bad, c); rec.Code != 400 {
			t.Fatalf("expected 400 for %v, got %d", bad, rec.Code)
		}
	}
}
