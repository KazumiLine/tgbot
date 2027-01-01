package adminapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"tgagent/internal/dispatch"
)

func TestDispatchOverviewAPI(t *testing.T) {
	s, h := testServer(t)
	cookie := loginCookie(t, h)

	// Unauthorized is rejected.
	if rec, _ := doReq(t, h, "GET", "/api/dispatch/overview", nil, nil); rec.Code != 401 {
		t.Fatalf("unauth overview: want 401 got %d", rec.Code)
	}
	// Untouched install (no registry tables yet): empty but valid.
	rec, out := doReq(t, h, "GET", "/api/dispatch/overview", nil, cookie)
	if rec.Code != 200 || out["summary"] == nil {
		t.Fatalf("empty overview: %d %v", rec.Code, out)
	}

	db := s.Store.DB()
	if _, err := db.Exec(`INSERT INTO accounts(id,name,daily_token_budget,created_at,updated_at)
		VALUES('acct1','主帳號',1000000,datetime('now'),datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	reg, err := dispatch.NewRegistry(db)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id, parent, kind, status, title string, budget, used int64) {
		_, err := db.Exec(`INSERT INTO agent_tasks(id,parent_task_id,account_id,chat_id,initiator,kind,status,
			title,brief_json,tool_allowlist_json,depth,token_budget,token_used,created_at,updated_at)
			VALUES(?,?, 'acct1',42,'operator',?,?,?,'{"goal":"目標","done_criteria":"完成標準"}','["calc"]',1,?,?,?,?)`,
			id, parent, kind, status, title, budget, used,
			time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
	}
	mk("sub_parent", "", "subagent", "running", "父任務", 60000, 12000)
	mk("sub_child", "sub_parent", "subagent", "queued", "子任務", 30000, 0)
	mk("cur_1", "sub_parent", "cursor", "waiting_approval", "Cursor 改程式", 60000, 5000)
	mk("sub_done", "", "subagent", "done", "已完成任務", 30000, 9000)
	// Waiting reason lives in the inbox question/approval event.
	payload, err := dispatch.MarshalEnvelope(dispatch.EventApprovalRequest, "cur_1",
		map[string]any{"question": "要核准外送這份 diff 嗎？"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO inbox(account_id,chat_id,task_id,kind,payload_json,status,created_at)
		VALUES('acct1',42,'cur_1','approval_request',?,'pending',?)`,
		payload, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	// Today's ledger + one proactive action.
	today := dispatch.ProactiveDate(time.Now())
	if _, err := db.Exec(`INSERT INTO dispatch_token_ledger(account_id,task_id,category,tokens,day,created_at)
		VALUES('acct1','sub_parent','main',12000,?,?),('acct1','cur_1','cursor',5000,?,?)`,
		today, time.Now().UTC().Format(time.RFC3339), today, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if !reg.RecordProactiveAction("acct1", 42, "", "proactive-patrol:acct1:"+today+":watch1:0", "patrol") {
		t.Fatal("record proactive")
	}
	_ = s.Store.SetSetting("dispatch_proactive_enabled", "1")

	rec, out = doReq(t, h, "GET", "/api/dispatch/overview", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("overview: %d %s", rec.Code, rec.Body.String())
	}
	summary, _ := out["summary"].(map[string]any)
	counts, _ := summary["status_counts"].(map[string]any)
	if counts["running"] != float64(1) || counts["queued"] != float64(1) ||
		counts["waiting_approval"] != float64(1) || counts["done"] != float64(1) {
		t.Fatalf("status counts: %v", counts)
	}
	if summary["ledger_tokens"] != float64(17000) {
		t.Fatalf("ledger tokens: %v", summary["ledger_tokens"])
	}
	proactive, _ := summary["proactive"].(map[string]any)
	if proactive["today_count"] != float64(1) || proactive["daily_cap"] != float64(3) {
		t.Fatalf("proactive bucket: %v", proactive)
	}
	accts, _ := summary["accounts"].([]any)
	if len(accts) != 1 {
		t.Fatalf("accounts: %v", summary["accounts"])
	}
	acct, _ := accts[0].(map[string]any)
	if acct["foreground_reserve"] != float64(200000) || acct["used_today"] != float64(17000) {
		t.Fatalf("account budget view: %v", acct)
	}
	settings, _ := out["settings"].(map[string]any)
	pro, _ := settings["dispatch_proactive_enabled"].(map[string]any)
	if pro["effective"] != true {
		t.Fatalf("proactive switch view: %v", pro)
	}
	tasks, _ := out["tasks"].([]any)
	if len(tasks) != 4 {
		t.Fatalf("tasks len=%d", len(tasks))
	}
	// Active first: running parent leads; waiting task carries reason.
	first, _ := tasks[0].(map[string]any)
	if first["id"] != "sub_parent" {
		t.Fatalf("first task: %v", first["id"])
	}
	var waiting map[string]any
	for _, raw := range tasks {
		if m, _ := raw.(map[string]any); m["id"] == "cur_1" {
			waiting = m
		}
	}
	if waiting == nil || waiting["waiting_reason"] != "要核准外送這份 diff 嗎？" ||
		waiting["kind"] != "cursor" || waiting["parent_task_id"] != "sub_parent" {
		t.Fatalf("waiting task view: %v", waiting)
	}
	// Brief bodies must not leak into the list payload.
	if _, leaked := first["brief"]; leaked {
		t.Fatal("brief leaked into overview list")
	}

	// Detail: goal/criteria/children present.
	rec, out = doReq(t, h, "GET", "/api/dispatch/tasks/sub_parent", nil, cookie)
	if rec.Code != 200 || out["goal"] != "目標" {
		t.Fatalf("detail: %d %v", rec.Code, out)
	}
	if children, _ := out["children"].([]any); len(children) != 2 {
		t.Fatalf("children: %v", out["children"])
	}
	if rec, _ := doReq(t, h, "GET", "/api/dispatch/tasks/nope", nil, cookie); rec.Code != 404 {
		t.Fatalf("missing detail: want 404 got %d", rec.Code)
	}

	// Cancel a queued task: immediate; running task: flag only.
	rec, out = doReq(t, h, "POST", "/api/dispatch/tasks/sub_child/cancel", nil, cookie)
	if rec.Code != 200 || out["status"] != "cancelled" {
		t.Fatalf("cancel queued: %d %v", rec.Code, out)
	}
	rec, out = doReq(t, h, "POST", "/api/dispatch/tasks/sub_parent/cancel", nil, cookie)
	if rec.Code != 200 || out["status"] != "running" || out["cancel_requested"] != true {
		t.Fatalf("cancel running: %d %v", rec.Code, out)
	}
	if rec, _ := doReq(t, h, "POST", "/api/dispatch/tasks/nope/cancel", nil, cookie); rec.Code != 404 {
		t.Fatalf("cancel missing: want 404 got %d", rec.Code)
	}

	// Status filter.
	req := httptest.NewRequest("GET", "/api/dispatch/overview?status=done", nil)
	req.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	var filtered map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if ft, _ := filtered["tasks"].([]any); len(ft) != 1 {
		t.Fatalf("status filter tasks: %v", filtered["tasks"])
	}
}
