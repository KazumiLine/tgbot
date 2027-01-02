package adminapi

import (
	"testing"
	"time"

	"tgagent/internal/dispatch"
)

// Attention list: priority order, stage derivation, stage counts,
// and independence from the status filter / task limit.
func TestDispatchAttentionAPI(t *testing.T) {
	s, h := testServer(t)
	cookie := loginCookie(t, h)
	now := time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	db := s.Store.DB()
	if _, err := db.Exec(`INSERT INTO accounts(id,name,daily_token_budget,created_at,updated_at)
		VALUES('acct1','主帳號',1000000,?,?)`, ts(0), ts(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch.NewRegistry(db); err != nil {
		t.Fatal(err)
	}
	// id, status, error_class, token_budget, token_used, extra column assignments
	seed := []struct {
		id, status, errClass string
		budget, used         int64
		extra                string
		args                 []any
	}{
		{"t_stale", "running", "", 60000, 1000,
			`progress_at=?,lease_until=?,started_at=?`,
			[]any{ts(-time.Hour), ts(time.Minute), ts(-2 * time.Hour)}},
		{"t_paused_budget", "paused", "budget", 60000, 60000,
			`updated_at=?`, []any{ts(-30 * time.Minute)}},
		{"t_failed", "failed", "permanent", 60000, 1000,
			`finished_at=?,updated_at=?`, []any{ts(-20 * time.Minute), ts(-20 * time.Minute)}},
		{"t_failed_delivered", "failed", "permanent", 60000, 1000,
			`finished_at=?,delivered_at=?`, []any{ts(-time.Hour), ts(-time.Hour)}},
		{"t_input", "waiting_input", "", 60000, 1000,
			`updated_at=?,wake_at=?`, []any{ts(-10 * time.Minute), ts(time.Hour)}},
		{"t_approval", "waiting_approval", "", 60000, 1000,
			`updated_at=?,wake_at=?`, []any{ts(-5 * time.Minute), ts(time.Hour)}},
		{"t_running_ok", "running", "", 60000, 1000,
			`progress_at=?,lease_until=?,started_at=?`,
			[]any{ts(-time.Minute), ts(time.Minute), ts(-2 * time.Minute)}},
		{"t_queued", "queued", "", 60000, 0, `created_at=?`, []any{ts(-time.Minute)}},
		{"t_done", "done", "", 60000, 1000,
			`finished_at=?,delivered_at=?`, []any{ts(-time.Hour), ts(-time.Hour)}},
	}
	for _, sd := range seed {
		if _, err := db.Exec(`INSERT INTO agent_tasks(id,account_id,chat_id,initiator,kind,status,
			title,brief_json,tool_allowlist_json,depth,token_budget,token_used,error_class,created_at,updated_at)
			VALUES(?,'acct1',42,'operator','subagent',?,?,'{}','[]',1,?,?,?, ?,?)`,
			sd.id, sd.status, sd.id, sd.budget, sd.used, sd.errClass, ts(-2*time.Hour), ts(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if sd.extra != "" {
			args := append(append([]any{}, sd.args...), sd.id)
			if _, err := db.Exec(`UPDATE agent_tasks SET `+sd.extra+` WHERE id=?`, args...); err != nil {
				t.Fatal(err)
			}
		}
	}

	rec, out := doReq(t, h, "GET", "/api/dispatch/overview", nil, cookie)
	if rec.Code != 200 {
		t.Fatalf("overview: %d %s", rec.Code, rec.Body.String())
	}
	attention, _ := out["attention"].([]any)
	wantOrder := []string{"t_approval", "t_input", "t_failed", "t_paused_budget", "t_stale"}
	if len(attention) != len(wantOrder) {
		t.Fatalf("attention len=%d want %d: %v", len(attention), len(wantOrder), attention)
	}
	for i, id := range wantOrder {
		m, _ := attention[i].(map[string]any)
		if m["id"] != id {
			t.Fatalf("attention[%d]=%v want %s", i, m["id"], id)
		}
		att, _ := m["attention"].(map[string]any)
		if att == nil || att["rank"] != float64(i) || att["reason"] == "" || att["since"] == "" {
			t.Fatalf("attention[%d] verdict: %v", i, att)
		}
	}
	// Stage per attention item + on the plain task list.
	wantStage := map[string]string{
		"t_approval": "waiting_approval", "t_input": "waiting_input",
		"t_failed": "finished", "t_paused_budget": "waiting_budget",
		"t_stale": "running", "t_running_ok": "running",
		"t_queued": "queued", "t_done": "finished",
	}
	tasks, _ := out["tasks"].([]any)
	seen := map[string]bool{}
	for _, raw := range tasks {
		m, _ := raw.(map[string]any)
		id, _ := m["id"].(string)
		if want, ok := wantStage[id]; ok {
			seen[id] = true
			if m["stage"] != want {
				t.Errorf("task %s stage=%v want %s", id, m["stage"], want)
			}
		}
		if id == "t_running_ok" || id == "t_done" || id == "t_failed_delivered" {
			if _, has := m["attention"]; has {
				t.Errorf("task %s must have no attention: %v", id, m["attention"])
			}
		}
	}
	for id := range wantStage {
		if !seen[id] {
			t.Errorf("task %s missing from list", id)
		}
	}
	summary, _ := out["summary"].(map[string]any)
	if summary["attention_count"] != float64(len(wantOrder)) {
		t.Fatalf("attention_count=%v", summary["attention_count"])
	}
	stageCounts, _ := summary["stage_counts"].(map[string]any)
	for stage, want := range map[string]float64{
		"waiting_approval": 1, "waiting_input": 1, "waiting_budget": 1,
		"running": 2, "queued": 1, "finished": 3,
	} {
		if stageCounts[stage] != want {
			t.Errorf("stage_counts[%s]=%v want %v", stage, stageCounts[stage], want)
		}
	}

	// Status filter narrows tasks but never hides attention.
	_, out = doReq(t, h, "GET", "/api/dispatch/overview?status=done&limit=1", nil, cookie)
	if att, _ := out["attention"].([]any); len(att) != len(wantOrder) {
		t.Fatalf("filtered attention len=%d want %d", len(att), len(wantOrder))
	}
	if ft, _ := out["tasks"].([]any); len(ft) != 1 {
		t.Fatalf("filtered tasks len=%d want 1", len(ft))
	}

	// Detail carries stage + attention too.
	_, out = doReq(t, h, "GET", "/api/dispatch/tasks/t_paused_budget", nil, cookie)
	task, _ := out["task"].(map[string]any)
	if task["stage"] != "waiting_budget" || task["attention"] == nil {
		t.Fatalf("detail stage/attention: %v", task)
	}
}
