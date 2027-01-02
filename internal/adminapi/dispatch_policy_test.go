package adminapi

import (
	"strings"
	"testing"
)

// Policy switch: default v0 view, versioned switches (same mode
// still appends a version), invalid mode 400, audit trail.
func TestDispatchPolicyAPI(t *testing.T) {
	s, h := testServer(t)
	cookie := loginCookie(t, h)

	// Operator-only: both verbs reject unauthenticated callers.
	if rec, _ := doReq(t, h, "GET", "/api/dispatch/policy", nil, nil); rec.Code != 401 {
		t.Fatalf("unauth GET policy: want 401 got %d", rec.Code)
	}
	if rec, _ := doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"accept_mode": "observe"}, nil); rec.Code != 401 {
		t.Fatalf("unauth POST policy: want 401 got %d", rec.Code)
	}

	// Untouched install: implicit default v0 auto, empty history.
	rec, out := doReq(t, h, "GET", "/api/dispatch/policy", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("GET policy: %d %s", rec.Code, rec.Body.String())
	}
	cur, _ := out["current"].(map[string]any)
	if cur["version"] != float64(0) || cur["accept_mode"] != "auto" || cur["is_default"] != true {
		t.Fatalf("default policy view: %v", cur)
	}
	if hist, _ := out["history"].([]any); len(hist) != 0 {
		t.Fatalf("default history: %v", out["history"])
	}

	// Invalid mode: 400 and no version written.
	rec, out = doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"accept_mode": "bogus", "note": "nope"}, cookie)
	if rec.Code != 400 || out["error"] == nil {
		t.Fatalf("invalid mode: want 400+error got %d %v", rec.Code, out)
	}
	if rec, _ := doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"note": "missing mode"}, cookie); rec.Code != 400 {
		t.Fatalf("missing mode: want 400 got %d", rec.Code)
	}

	// Switch default auto -> observe: creates v1.
	rec, out = doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"accept_mode": "observe", "note": "先觀察一週"}, cookie)
	if rec.Code != 200 || out["ok"] != true || out["mode_changed"] != true {
		t.Fatalf("switch to observe: %d %v", rec.Code, out)
	}
	prev, _ := out["previous"].(map[string]any)
	cur, _ = out["current"].(map[string]any)
	if prev["version"] != float64(0) || prev["accept_mode"] != "auto" ||
		cur["version"] != float64(1) || cur["accept_mode"] != "observe" ||
		cur["is_default"] != false || cur["note"] != "先觀察一週" {
		t.Fatalf("observe switch views: prev=%v cur=%v", prev, cur)
	}

	// Same mode again: still appends a new version (note lands in
	// history), mode_changed=false.
	rec, out = doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"accept_mode": "observe", "note": "續觀察"}, cookie)
	if rec.Code != 200 || out["mode_changed"] != false {
		t.Fatalf("same-mode switch: %d %v", rec.Code, out)
	}
	cur, _ = out["current"].(map[string]any)
	if cur["version"] != float64(2) || cur["accept_mode"] != "observe" {
		t.Fatalf("same-mode current: %v", cur)
	}

	// Switch to off, then read back current + full history newest
	// first (the rejected bogus attempt wrote nothing).
	rec, out = doReq(t, h, "POST", "/api/dispatch/policy",
		map[string]any{"accept_mode": "off", "note": "暫停主動工作"}, cookie)
	if rec.Code != 200 {
		t.Fatalf("switch to off: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "GET", "/api/dispatch/policy", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("GET policy after switches: %d", rec.Code)
	}
	cur, _ = out["current"].(map[string]any)
	if cur["version"] != float64(3) || cur["accept_mode"] != "off" {
		t.Fatalf("current after switches: %v", cur)
	}
	hist, _ := out["history"].([]any)
	if len(hist) != 3 {
		t.Fatalf("history len=%d: %v", len(hist), out["history"])
	}
	wantModes := []string{"off", "observe", "observe"}
	for i, raw := range hist {
		row, _ := raw.(map[string]any)
		if row["version"] != float64(3-i) || row["accept_mode"] != wantModes[i] ||
			row["is_default"] != false {
			t.Fatalf("history[%d]: %v", i, row)
		}
	}

	// Audit: one dispatch_policy_set row per accepted switch, with
	// old→new version/mode; rejected attempts leave no audit row.
	rows, err := s.Store.DB().Query(
		`SELECT account_id,initiator,args,result FROM audit_logs
		 WHERE tool='dispatch_policy_set' ORDER BY id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type auditRow struct{ account, initiator, args, result string }
	var audits []auditRow
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.account, &a.initiator, &a.args, &a.result); err != nil {
			t.Fatal(err)
		}
		audits = append(audits, a)
	}
	if len(audits) != 3 {
		t.Fatalf("audit rows=%d want 3: %+v", len(audits), audits)
	}
	for _, a := range audits {
		if a.initiator != "operator" || a.account != "admin" {
			t.Fatalf("audit actor: %+v", a)
		}
	}
	first, last := audits[0], audits[2]
	if !strings.Contains(first.args, `"from_version":0`) ||
		!strings.Contains(first.result, `"from_mode":"auto"`) ||
		!strings.Contains(first.result, `"to_version":1`) ||
		!strings.Contains(first.result, `"to_mode":"observe"`) {
		t.Fatalf("first audit: %+v", first)
	}
	if !strings.Contains(last.result, `"from_version":2`) ||
		!strings.Contains(last.result, `"to_version":3`) ||
		!strings.Contains(last.result, `"to_mode":"off"`) {
		t.Fatalf("last audit: %+v", last)
	}
}
