package adminapi

// Audit M17: dispatcher switches are visible read-only in
// GET /api/settings with raw/effective/default, boolean parsing
// consistent with the pipeline parser.

import "testing"

func TestDispatchSettingsReadOnlyView(t *testing.T) {
	srv, h := testServer(t)
	c := loginCookieMR(t, h)

	_, settings := doReq(t, h, "GET", "/api/settings", nil, c)
	view, ok := settings["dispatch_settings"].(map[string]any)
	if !ok {
		t.Fatalf("dispatch_settings missing: %v", settings["dispatch_settings"])
	}
	check := func(key string, wantEff, wantDef any) {
		t.Helper()
		entry, ok := view[key].(map[string]any)
		if !ok {
			t.Fatalf("%s entry missing: %v", key, view[key])
		}
		if entry["effective"] != wantEff || entry["default"] != wantDef {
			t.Errorf("%s effective=%v default=%v want %v/%v",
				key, entry["effective"], entry["default"], wantEff, wantDef)
		}
	}
	// Defaults: dispatcher on, judge/autoapprove/proactive off,
	// stale steer-first + taint on, quiet 0..7, cap 3.
	check("dispatcher_enabled", true, true)
	check("dispatch_report_judge", false, false)
	check("dispatch_proposal_autoapprove", false, false)
	check("dispatch_proactive_enabled", false, false)
	check("dispatch_stale_steer_first", true, true)
	check("taint_lite_enabled", true, true)
	check("dispatch_merge_window_seconds", float64(60), float64(60))
	check("dispatch_heartbeat_seconds", float64(30), float64(30))
	check("dispatch_quiet_start", float64(0), float64(0))
	check("dispatch_quiet_end", float64(7), float64(7))
	check("dispatch_proactive_daily_cap", float64(3), float64(3))
	check("dispatch_report_timezone", "Asia/Taipei", "Asia/Taipei")

	// Stored values win, with the unified boolean words.
	_ = srv.Store.SetSetting("dispatcher_enabled", "off")
	_ = srv.Store.SetSetting("dispatch_report_judge", "yes")
	_ = srv.Store.SetSetting("dispatch_proactive_daily_cap", "5")
	_, settings = doReq(t, h, "GET", "/api/settings", nil, c)
	view = settings["dispatch_settings"].(map[string]any)
	check("dispatcher_enabled", false, true)
	check("dispatch_report_judge", true, false)
	check("dispatch_proactive_daily_cap", float64(5), float64(3))
	if entry := view["dispatcher_enabled"].(map[string]any); entry["value"] != "off" {
		t.Errorf("raw value=%v want off", entry["value"])
	}
}
