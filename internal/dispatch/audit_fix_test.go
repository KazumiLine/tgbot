package dispatch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Regression tests for the dispatcher audit gaps assigned to the
// dispatch package (M1/M3/M6/M7/M9/M12/M13/M14/M17/M21, L1/L2/L6/L7).
// Sequences run through production paths (claim/renew/progress/
// heartbeat) with an injected registry clock — no hand-backdating
// to mask dead code.

func envelopeData(t *testing.T, raw string) map[string]any {
	t.Helper()
	env, err := ParseEnvelope(raw)
	if err != nil {
		t.Fatalf("parse envelope %q: %v", raw, err)
	}
	var data map[string]any
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

// M1: real claim -> repeated bare RenewLease (no progress) -> stale
// fires; with real progress it does not. Renewals must not move
// progress_at/updated_at.
func TestStaleRealRenewalSequence(t *testing.T) {
	reg := testRegistry(t)
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := base
	reg.SetClock(func() time.Time { return clock })

	task, _, err := reg.CreateTask(mkTask("m1-stale"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := reg.ClaimTask(task.ID, 2, time.Hour)
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	// Renew every 10m for 30m without reporting progress.
	for i := 0; i < 3; i++ {
		clock = clock.Add(10 * time.Minute)
		if err := reg.RenewLease(task.ID, claimed.LeaseOwner, time.Hour, ""); err != nil {
			t.Fatal(err)
		}
	}
	cur, _ := reg.GetTask(task.ID)
	if cur.ProgressAt != base.Format(time.RFC3339) {
		t.Fatalf("bare renewals moved progress_at to %s, want claim time %s", cur.ProgressAt, base)
	}
	if cur.UpdatedAt != base.Format(time.RFC3339) {
		t.Fatalf("bare renewals moved updated_at to %s", cur.UpdatedAt)
	}
	scan, err := reg.HeartbeatScanAt(clock, HeartbeatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Stale) != 1 || scan.Stale[0].ID != task.ID {
		t.Fatalf("renewing-but-not-progressing task must be stale: %+v", scan.Stale)
	}
	// Real progress clears staleness.
	if err := reg.UpdateProgress(task.ID, claimed.LeaseOwner, "階段二: 進展"); err != nil {
		t.Fatal(err)
	}
	scan, err = reg.HeartbeatScanAt(clock, HeartbeatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Stale) != 0 {
		t.Fatalf("progressing task must not be stale: %+v", scan.Stale)
	}
	// Checkpoint also counts as progress.
	clock = clock.Add(20 * time.Minute)
	if _, _, err := reg.CheckpointStep(task.ID, claimed.LeaseOwner,
		Step{StepName: "llm:1", OutputSummary: "done"}); err != nil {
		t.Fatal(err)
	}
	scan, _ = reg.HeartbeatScanAt(clock, HeartbeatConfig{})
	if len(scan.Stale) != 0 {
		t.Fatal("checkpoint must refresh progress basis")
	}
	// Progress-bearing renew stamps progress too.
	clock = clock.Add(20 * time.Minute)
	if err := reg.RenewLease(task.ID, claimed.LeaseOwner, time.Hour, "還在跑"); err != nil {
		t.Fatal(err)
	}
	scan, _ = reg.HeartbeatScanAt(clock, HeartbeatConfig{})
	if len(scan.Stale) != 0 {
		t.Fatal("progress-bearing renew must refresh progress basis")
	}
}

// M1 migration: a pre-progress_at database upgrades in place.
func TestMigrationOldDBAddsColumns(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// Old schema: agent_tasks without progress_at/iter_used/token
	// category columns (first-release shape, minimal subset via the
	// real DDL minus the new columns is impractical; create the old
	// table by executing current schema then dropping columns is not
	// supported either — build a faithful old table directly).
	old := `CREATE TABLE agent_tasks(
	 id TEXT PRIMARY KEY, parent_task_id TEXT NOT NULL DEFAULT '',
	 parent_job_id TEXT NOT NULL DEFAULT '', job_id TEXT NOT NULL DEFAULT '',
	 account_id TEXT NOT NULL, chat_id INTEGER NOT NULL DEFAULT 0,
	 chat_type TEXT NOT NULL DEFAULT '', sender_id INTEGER NOT NULL DEFAULT 0,
	 sender_name TEXT NOT NULL DEFAULT '', initiator TEXT NOT NULL DEFAULT '',
	 kind TEXT NOT NULL DEFAULT 'subagent', status TEXT NOT NULL DEFAULT 'queued',
	 version INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL DEFAULT '',
	 brief_json TEXT NOT NULL DEFAULT '{}', context_pack_json TEXT NOT NULL DEFAULT '',
	 tool_allowlist_json TEXT NOT NULL DEFAULT '[]', read_only INTEGER NOT NULL DEFAULT 0,
	 full_access INTEGER NOT NULL DEFAULT 0, depth INTEGER NOT NULL DEFAULT 1,
	 priority INTEGER NOT NULL DEFAULT 0, model_profile_id TEXT NOT NULL DEFAULT '',
	 token_budget INTEGER NOT NULL DEFAULT 0, token_used INTEGER NOT NULL DEFAULT 0,
	 iter_budget INTEGER NOT NULL DEFAULT 0, result_summary TEXT NOT NULL DEFAULT '',
	 result_ref TEXT NOT NULL DEFAULT '', error_class TEXT NOT NULL DEFAULT '',
	 error_text TEXT NOT NULL DEFAULT '', progress_note TEXT NOT NULL DEFAULT '',
	 lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '',
	 attempts INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL DEFAULT 3,
	 cancel_requested INTEGER NOT NULL DEFAULT 0, wake_at TEXT NOT NULL DEFAULT '',
	 deadline_at TEXT NOT NULL DEFAULT '', delivered_at TEXT NOT NULL DEFAULT '',
	 delivery_mode TEXT NOT NULL DEFAULT 'wake', idempotency_key TEXT NOT NULL DEFAULT '',
	 created_at TEXT NOT NULL, started_at TEXT NOT NULL DEFAULT '',
	 finished_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL DEFAULT '')`
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO agent_tasks(id,account_id,created_at) VALUES('sub_old','a1','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(db)
	if err != nil {
		t.Fatalf("migrate old DB: %v", err)
	}
	oldTask, err := reg.GetTask("sub_old")
	if err != nil {
		t.Fatalf("old row readable after migration: %v", err)
	}
	if oldTask.ProgressAt != "" || oldTask.IterUsed != 0 {
		t.Fatalf("migrated defaults: %+v", oldTask)
	}
	// New writes work on the migrated DB.
	task, _, err := reg.CreateTask(mkTask("migrated"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := reg.ClaimTask(task.ID, 2, time.Minute); err != nil || !ok {
		t.Fatalf("claim on migrated DB ok=%v err=%v", ok, err)
	}
	// EnsureSchema is idempotent.
	if err := reg.EnsureSchema(); err != nil {
		t.Fatal(err)
	}
}

// M3: section budgets, hard 6k ceiling with never-trim overflow,
// pinned never dropped, selected/reply-chain, distillation, parent plan.
func TestContextPackSectionBudgetsAndHardCeiling(t *testing.T) {
	big := strings.Repeat("字", 20000)
	var hist []HistoryInput
	for i := 1; i <= 30; i++ {
		hist = append(hist, HistoryInput{ID: int64(i), Sender: "user",
			Content: fmt.Sprintf("訊息%d %s", i, strings.Repeat("歷", 500))})
	}
	var mems []MemoryInput
	mems = append(mems, MemoryInput{ID: "pin1", Content: "釘選記憶不可裁", Pinned: true, Source: "pinned"})
	for i := 0; i < 10; i++ {
		mems = append(mems, MemoryInput{ID: fmt.Sprintf("m%d", i),
			Content: strings.Repeat("憶", 1000), Score: float64(10 - i), Source: "retrieval"})
	}
	pack := AssembleContextPack(PackInput{
		TaskID: "sub_pack",
		Brief: Brief{Goal: "目標", DoneCriteria: "判準", OutputFormat: "摘要",
			SelectedMessageIDs: []int64{2, 999}, ParentPlan: "parent 計畫內容"},
		Rules: []RuleInput{
			{ID: "hard1", Content: big, Level: "hard"}, // never-trim overflow
			{ID: "guide1", Content: big, Level: "guide"},
		},
		Memories:   mems,
		History:    hist,
		ReplyChain: []HistoryInput{{ID: 100, Sender: "user", Content: "reply chain 原文"}},
	})
	if pack.EstTokens > PackBudgetTokens {
		t.Fatalf("pack broke hard ceiling: %d > %d", pack.EstTokens, PackBudgetTokens)
	}
	if !strings.Contains(pack.Text, "釘選記憶不可裁") {
		t.Error("pinned memory dropped")
	}
	if !strings.Contains(pack.Text, "reply chain 原文") || len(pack.ReplyChainIDs) != 1 {
		t.Error("reply chain not carried")
	}
	if len(pack.SelectedIDs) != 1 || pack.SelectedIDs[0] != 2 {
		t.Errorf("selected ids carried=%v want [2]", pack.SelectedIDs)
	}
	if len(pack.MissingSelectedIDs) != 1 || pack.MissingSelectedIDs[0] != 999 {
		t.Errorf("missing selected=%v want [999]", pack.MissingSelectedIDs)
	}
	if pack.DistilledHistory == "" || !strings.Contains(pack.DistilledHistory, "蒸餾 id=") {
		t.Error("dropped history must be distilled with id references")
	}
	if !strings.Contains(pack.Text, "parent 計畫內容") {
		t.Error("parent plan (brief producer) not rendered")
	}
	for section, cap := range map[string]int{
		"brief": PackBriefBudgetTokens, "memory": PackMemoryBudgetTokens,
		"history": PackHistoryBudgetTokens,
	} {
		if pack.SectionTokens[section] > cap {
			t.Errorf("section %s=%d over budget %d", section, pack.SectionTokens[section], cap)
		}
	}
	// Rules section: hard overflow may exceed section budget but the
	// total ceiling held and truncation was noted.
	joined := strings.Join(pack.Trimmed, ";")
	if !strings.Contains(joined, "never-trim") {
		t.Errorf("never-trim truncation must be noted: %v", pack.Trimmed)
	}
	// Selected via PackInput producer interface marks history.
	pack2 := AssembleContextPack(PackInput{
		Brief:              Brief{Goal: "g", DoneCriteria: "d", OutputFormat: "o"},
		History:            []HistoryInput{{ID: 5, Sender: "user", Content: "選中我"}},
		SelectedMessageIDs: []int64{5},
	})
	if len(pack2.SelectedIDs) != 1 || !strings.Contains(pack2.Text, "[selected]") {
		t.Errorf("PackInput selected producer not used: %+v", pack2.SelectedIDs)
	}
	if missing := MissingSelectedIDs(PackInput{
		Brief:   Brief{SelectedMessageIDs: []int64{5, 6}},
		History: []HistoryInput{{ID: 5}},
	}); len(missing) != 1 || missing[0] != 6 {
		t.Errorf("MissingSelectedIDs=%v want [6]", missing)
	}
}

// M3 parent-plan producer: registry derives it from the parent row.
func TestParentPlanDerivedAtCreate(t *testing.T) {
	reg := testRegistry(t)
	parent, _, err := reg.CreateTask(mkTask("parent1"))
	if err != nil {
		t.Fatal(err)
	}
	child := mkTask("child1")
	child.ParentTaskID = parent.ID
	stored, _, err := reg.CreateTask(child)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.Brief.ParentPlan, "parent 任務") {
		t.Fatalf("parent plan not derived: %q", stored.Brief.ParentPlan)
	}
}

// M6+M7: unified cap across stale/queued/deadline/patrol/digest,
// Taipei date bucket, patrol slot bucketing, guard-fail two-phase.
func TestUnifiedProactiveCapAndPatrolSlots(t *testing.T) {
	reg := testRegistry(t)
	// 2027-01-01 16:30 UTC = 2027-01-02 00:30 Taipei: date bucket
	// must be the Taipei date, not the UTC/process date.
	now := time.Date(2027, 1, 1, 16, 30, 0, 0, time.UTC)
	if got := ProactiveDate(now); got != "2027-01-02" {
		t.Fatalf("ProactiveDate=%s want Taipei 2027-01-02", got)
	}
	date := ProactiveDate(now)
	// Fill the unified bucket with mixed kinds: cap 3 total.
	keys := []string{
		"heartbeat-notice:a1:" + date + ":sub_1:stale",
		"heartbeat-deadline:a1:" + date + ":sub_2:2027-01-02T01:00:00Z",
		"proactive-patrol:a1:" + date + ":watch1:123",
	}
	for _, k := range keys {
		if rec, capped := reg.TryRecordProactive("a1", 100, "", k, "x", 3, date); !rec || capped {
			t.Fatalf("record %s rec=%v capped=%v", k, rec, capped)
		}
	}
	if n := reg.ProactiveCountToday("a1", date); n != 3 {
		t.Fatalf("unified count=%d want 3", n)
	}
	// The next action of ANY kind is capped (digest included).
	if rec, capped := reg.TryRecordProactive("a1", 100, "",
		"heartbeat-notice:a1:"+date+":sub_3:queued-stuck", "x", 3, date); rec || !capped {
		t.Fatalf("over-cap must be capped: rec=%v capped=%v", rec, capped)
	}
	if _, ok := reg.ClaimDigest("a1", date, 3); ok {
		t.Fatal("digest must draw from the same unified cap")
	}
	// Negative cap clamps to zero, never unlimited.
	if rec, capped := reg.TryRecordProactive("a2", 100, "",
		"heartbeat-notice:a2:"+date+":sub_1:stale", "x", -5, date); rec || !capped {
		t.Fatalf("negative cap must clamp to 0: rec=%v capped=%v", rec, capped)
	}

	// Patrol interval 6h: distinct slot keys within one day.
	item, err := reg.AddWatchItem(&WatchItem{AccountID: "a3", ChatID: 100,
		Title: "巡檢", Prompt: "檢查", IntervalHours: 6, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	morning := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	afternoon := morning.Add(6 * time.Hour)
	if PatrolSlotKey(item, morning) == PatrolSlotKey(item, afternoon) {
		t.Fatal("6h interval slots must differ within a day (M7)")
	}
	// Two-phase: reserve -> guard fails -> release consumes nothing.
	res, capped, ok := reg.ReservePatrol(item, morning, 3)
	if !ok || capped {
		t.Fatalf("reserve ok=%v capped=%v", ok, capped)
	}
	if n := reg.ProactiveCountToday("a3", ProactiveDate(morning)); n != 0 {
		t.Fatalf("reserve must not consume cap, count=%d", n)
	}
	reg.ReleasePatrol(res) // simulated guard failure
	res, _, ok = reg.ReservePatrol(item, morning, 3)
	if !ok {
		t.Fatal("slot must survive a guard failure")
	}
	if !reg.CommitPatrol(res, "sub_patrol") {
		t.Fatal("commit after guard pass must record")
	}
	if n := reg.ProactiveCountToday("a3", ProactiveDate(morning)); n != 1 {
		t.Fatalf("commit count=%d want 1", n)
	}
	// Same slot cannot dispatch twice; next slot can.
	if _, _, ok := reg.ReservePatrol(item, morning.Add(time.Hour), 3); ok {
		t.Fatal("same slot redispatch must be refused")
	}
	if _, _, ok := reg.ReservePatrol(item, afternoon, 3); !ok {
		t.Fatal("next 6h slot must be dispatchable the same day")
	}
}

// M9: event payloads carry the §5.2 design fields, fresh token
// counts, structured proposal ids / completed steps / action.
func TestEventPayloadFields(t *testing.T) {
	reg := testRegistry(t)
	task, _, err := reg.CreateTask(mkTask("m9"))
	if err != nil {
		t.Fatal(err)
	}
	// dispatch event from CreateTask.
	events, _ := reg.InboxForTask(task.ID, EventDispatch)
	if len(events) != 1 {
		t.Fatalf("dispatch events=%d", len(events))
	}
	data := envelopeData(t, events[0].PayloadJSON)
	for _, k := range []string{"brief_summary", "context_pack_ref", "tool_allowlist", "deadline", "token_budget"} {
		if _, ok := data[k]; !ok {
			t.Errorf("dispatch payload missing %s: %v", k, data)
		}
	}
	claimed, ok, _ := reg.ClaimTask(task.ID, 2, time.Hour)
	if !ok {
		t.Fatal("claim")
	}
	if _, err := reg.AddTokenUsed(task.ID, claimed.LeaseOwner, 1234); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.CheckpointStep(task.ID, claimed.LeaseOwner,
		Step{StepName: "llm:1", OutputSummary: "x"}); err != nil {
		t.Fatal(err)
	}
	// progress: token_used is the fresh value, not a stale snapshot.
	env := &ExecEnv{Registry: reg, Task: task, Owner: claimed.LeaseOwner}
	env.Progress("階段一: 跑")
	events, _ = reg.InboxForTask(task.ID, EventProgress)
	data = envelopeData(t, events[len(events)-1].PayloadJSON)
	if data["token_used"] != float64(1234) {
		t.Errorf("progress token_used=%v want fresh 1234", data["token_used"])
	}
	// question: deadline present.
	parked, err := reg.ParkTask(task.ID, claimed.LeaseOwner, StatusWaitingInput,
		TransitionOpts{ProgressNote: "選哪個?"})
	if err != nil {
		t.Fatal(err)
	}
	if parked.WakeAt == "" {
		t.Fatal("parked task must have wake_at")
	}
	if _, err := reg.Emit(parked, EventQuestion, "", map[string]any{"question": "選哪個?"}); err != nil {
		t.Fatal(err)
	}
	events, _ = reg.InboxForTask(task.ID, EventQuestion)
	data = envelopeData(t, events[0].PayloadJSON)
	if data["deadline"] != parked.WakeAt {
		t.Errorf("question deadline=%v want %s", data["deadline"], parked.WakeAt)
	}
	// approval: structured action.
	if _, err := reg.Emit(parked, EventApprovalRequest, "",
		map[string]any{"question": "付嗎", "approval_id": "ap1"}); err != nil {
		t.Fatal(err)
	}
	events, _ = reg.InboxForTask(task.ID, EventApprovalRequest)
	data = envelopeData(t, events[0].PayloadJSON)
	action, _ := data["action"].(map[string]any)
	if action["approval_id"] != "ap1" || action["summary"] == nil {
		t.Errorf("approval action not structured: %v", data)
	}
	// failure: completed steps; handoff: proposal ids structured.
	if _, err := reg.Emit(parked, EventFailure, "", map[string]any{"error_class": "transient"}); err != nil {
		t.Fatal(err)
	}
	events, _ = reg.InboxForTask(task.ID, EventFailure)
	data = envelopeData(t, events[0].PayloadJSON)
	steps, _ := data["completed_steps"].([]any)
	if len(steps) != 1 || steps[0] != "llm:1" {
		t.Errorf("failure completed_steps=%v", data["completed_steps"])
	}
	if _, err := reg.Emit(parked, EventHandoff, "",
		map[string]any{"memory_proposal_ids": []string{"mem1", "mem2"}}); err != nil {
		t.Fatal(err)
	}
	events, _ = reg.InboxForTask(task.ID, EventHandoff)
	data = envelopeData(t, events[0].PayloadJSON)
	ids, _ := data["memory_proposal_ids"].([]any)
	if len(ids) != 2 || ids[0] != "mem1" {
		t.Errorf("handoff proposal ids=%v", data["memory_proposal_ids"])
	}
}

// M12: reclaim counts toward cap; checkpoint/setpack/park fencing.
func TestFencingReclaimCapAndOwnedWrites(t *testing.T) {
	reg := testRegistry(t)
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := base
	reg.SetClock(func() time.Time { return clock })
	var ids []string
	for i := 0; i < 3; i++ {
		task, _, err := reg.CreateTask(mkTask(fmt.Sprintf("m12-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	a, okA, _ := reg.ClaimTask(ids[0], 2, time.Minute)
	_, okB, _ := reg.ClaimTask(ids[1], 2, time.Minute)
	if !okA || !okB {
		t.Fatal("first two claims must succeed under cap 2")
	}
	// A's lease expires; reclaiming A while B runs is fine (2 total),
	// but claiming C afterwards must not reach cap+1=3.
	clock = clock.Add(2 * time.Minute)
	// Renew B so only A is expired.
	curB, _ := reg.GetTask(ids[1])
	if err := reg.RenewLease(ids[1], curB.LeaseOwner, time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	reclaimed, ok, err := reg.ClaimTask(ids[0], 2, time.Hour)
	if err != nil || !ok {
		t.Fatalf("reclaim expired ok=%v err=%v", ok, err)
	}
	if _, ok, _ := reg.ClaimTask(ids[2], 2, time.Hour); ok {
		t.Fatal("third claim reached cap+1")
	}
	if n := reg.ActiveCount(); n != 2 {
		t.Fatalf("active=%d want cap 2", n)
	}
	// Stale owner A is fenced everywhere.
	if _, _, err := reg.CheckpointStep(ids[0], a.LeaseOwner, Step{StepName: "llm:9"}); err == nil {
		t.Fatal("stale owner checkpoint must be fenced")
	}
	if err := reg.SetContextPackOwned(ids[0], a.LeaseOwner, &ContextPack{Text: "x"}); err == nil {
		t.Fatal("stale owner setpack must be fenced")
	}
	if err := reg.SetContextPack(ids[0], &ContextPack{Text: "x"}); err == nil {
		t.Fatal("ownerless setpack wrapper must refuse while leased")
	}
	if err := reg.SetContextPackOwned(ids[0], reclaimed.LeaseOwner, &ContextPack{Text: "x"}); err != nil {
		t.Fatalf("owner setpack: %v", err)
	}
	if _, err := reg.ParkTask(ids[0], a.LeaseOwner, StatusWaitingInput, TransitionOpts{}); err == nil {
		t.Fatal("stale owner park must be fenced")
	}
	if _, err := reg.ParkTask(ids[0], "", StatusWaitingInput, TransitionOpts{}); err == nil {
		t.Fatal("ownerless park must be fenced")
	}
	if _, err := reg.ParkTask(ids[0], reclaimed.LeaseOwner, StatusWaitingApproval,
		TransitionOpts{ProgressNote: "核准?"}); err != nil {
		t.Fatalf("owner park: %v", err)
	}
}

// M13: iter budget, categorized tokens, ledger, tree budget,
// foreground reserve defaults, pre-iter check.
func TestBudgetsIterLedgerTreeReserve(t *testing.T) {
	reg := testRegistry(t)
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	reg.SetClock(func() time.Time { return base })
	task := mkTask("m13")
	task.IterBudget = 2
	task.Brief.IterBudget = 2
	stored, _, err := reg.CreateTask(task)
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, _ := reg.ClaimTask(stored.ID, 2, time.Hour)
	if !ok {
		t.Fatal("claim")
	}
	env := &ExecEnv{Registry: reg, Task: claimed, Owner: claimed.LeaseOwner}
	if ok, _ := env.PreIterCheck(); !ok {
		t.Fatal("iter 1 within budget")
	}
	if ok, _ := env.PreIterCheck(); !ok {
		t.Fatal("iter 2 within budget")
	}
	if ok, reason := env.PreIterCheck(); ok || reason != "iter_budget" {
		t.Fatalf("iter 3 must exceed: ok=%v reason=%s", ok, reason)
	}
	// Categorized spend counts into the total + ledger.
	if _, err := env.AddTokens(TokenCategoryCursor, 500); err != nil {
		t.Fatal(err)
	}
	if _, err := env.AddTokens(TokenCategoryUtility, 300); err != nil {
		t.Fatal(err)
	}
	cur, _ := reg.GetTask(stored.ID)
	if cur.TokenUsed != 800 || cur.TokenUsedCursor != 500 || cur.TokenUsedUtility != 300 {
		t.Fatalf("categorized totals: %+v", cur)
	}
	if n := reg.AccountDailyTokenUsed("a1", ""); n != 800 {
		t.Fatalf("ledger today=%d want 800", n)
	}
	// Tree budget sums parent+child.
	child := mkTask("m13-child")
	child.ParentTaskID = stored.ID
	childStored, _, _ := reg.CreateTask(child)
	childClaimed, ok, _ := reg.ClaimTask(childStored.ID, 2, time.Hour)
	if !ok {
		t.Fatal("child claim")
	}
	if _, err := reg.AddTokenUsed(childStored.ID, childClaimed.LeaseOwner, 200); err != nil {
		t.Fatal(err)
	}
	if n := reg.TreeTokenUsed(stored.ID); n != 1000 {
		t.Fatalf("tree used=%d want 1000", n)
	}
	childCur, _ := reg.GetTask(childStored.ID)
	if chk := reg.CheckBudgetPreIter(childCur, stored.ID, 1000); chk.OK || chk.Reason != "tree_budget" {
		t.Fatalf("tree budget check: %+v", chk)
	}
	// Reserve defaults when daily budget unconfigured.
	if got := ForegroundReserveTokens(0); got != DefaultDailyTokenBudget/5 {
		t.Fatalf("default reserve=%d", got)
	}
	if got := DailyBackgroundRemaining(0, 0); got != DefaultDailyTokenBudget*4/5 {
		t.Fatalf("default background remaining=%d", got)
	}
	// Guard derives remaining from budget+used when unset.
	if _, err := GuardDispatch(GuardInput{
		Brief:       Brief{Goal: "g", DoneCriteria: "d", OutputFormat: "o", TokenBudget: 60000},
		DailyBudget: 100000, DailyUsedToday: 30000, // remaining bg = 100k-20k-30k=50k
	}); err == nil {
		t.Fatal("guard must refuse reservation beyond background remaining")
	}
	// Free the concurrency slots for the manager check below.
	if _, err := reg.Transition(stored.ID, StatusDone,
		TransitionOpts{LeaseOwner: claimed.LeaseOwner}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Transition(childStored.ID, StatusDone,
		TransitionOpts{LeaseOwner: childClaimed.LeaseOwner}); err != nil {
		t.Fatal(err)
	}
	// Manager pauses an over-iter task before executing.
	over := mkTask("m13-over")
	over.IterBudget = 1
	overStored, _, _ := reg.CreateTask(over)
	overClaimed, ok, _ := reg.ClaimTask(overStored.ID, 2, time.Hour)
	if !ok {
		t.Fatal("over claim")
	}
	if _, _, err := reg.RecordIteration(overStored.ID, overClaimed.LeaseOwner); err != nil {
		t.Fatal(err)
	}
	// Release back to queued for the manager to claim and gate.
	if _, err := reg.Transition(overStored.ID, StatusQueued,
		TransitionOpts{LeaseOwner: overClaimed.LeaseOwner}); err != nil {
		t.Fatal(err)
	}
	ran := false
	mgr := &Manager{Registry: reg, Cap: 2,
		Executor: func(ctx context.Context, t *Task, e *ExecEnv) (Outcome, error) {
			ran = true
			return Outcome{Result: "should not run"}, nil
		},
		Deliver: func(*Task) bool { return true }}
	if _, err := mgr.ClaimAndStart(overStored.ID); err != nil {
		t.Fatal(err)
	}
	mgr.Wait()
	cur, _ = reg.GetTask(overStored.ID)
	if ran || cur.Status != StatusPaused || cur.ErrorClass != "budget" {
		t.Fatalf("over-iter task must pause pre-execution: ran=%v status=%s class=%s",
			ran, cur.Status, cur.ErrorClass)
	}
}

// M14: split criterion + concurrency hard clamp.
func TestSplitCriterionAndConcurrencyClamp(t *testing.T) {
	cases := []struct {
		in   SplitInput
		want bool
	}{
		{SplitInput{SubtaskCount: 1, Independent: true, Parallelizable: true, EstimatedToolCalls: 50}, false},
		{SplitInput{SubtaskCount: 3, Independent: false, Parallelizable: true, EstimatedToolCalls: 50}, false},
		{SplitInput{SubtaskCount: 3, Independent: true, Parallelizable: false, EstimatedToolCalls: 50}, false},
		{SplitInput{SubtaskCount: 3, Independent: true, Parallelizable: true, EstimatedToolCalls: 10}, false},
		{SplitInput{SubtaskCount: 3, Independent: true, Parallelizable: true, EstimatedToolCalls: 11}, true},
	}
	for i, c := range cases {
		if got, _ := ShouldSplitSubagents(c.in); got != c.want {
			t.Errorf("case %d split=%v want %v", i, got, c.want)
		}
	}
	if ClampConcurrency(0) != GlobalConcurrency || ClampConcurrency(-3) != GlobalConcurrency {
		t.Error("non-positive concurrency must default, not unlimited")
	}
	if ClampConcurrency(1000) != MaxConcurrencyCap {
		t.Error("concurrency override must hard-clamp")
	}
	mgr := &Manager{Cap: 1000}
	if mgr.capN() != MaxConcurrencyCap {
		t.Error("manager cap must hard-clamp")
	}
}

// M17: quiet disable, bool parsing, negative cap clamp.
func TestQuietDisableBoolAndCapClamp(t *testing.T) {
	start, end, disabled := ParseQuietWindow("0", "0")
	if !disabled {
		t.Fatal("explicit 0,0 must disable quiet hours")
	}
	ctx := ReportContext{LocalHour: 3, QuietStart: start, QuietEnd: end, QuietDisabled: disabled}
	if ctx.quiet() {
		t.Fatal("disabled quiet window must not be quiet")
	}
	if _, _, disabled := ParseQuietWindow("", ""); disabled {
		t.Fatal("unset quiet settings keep the default window")
	}
	if s, e, d := ParseQuietWindow("23", "6"); d || s != 23 || e != 6 {
		t.Fatalf("wrap window parse %d %d %v", s, e, d)
	}
	for raw, want := range map[string]bool{
		"1": true, "true": true, "YES": true, "on": true,
		"0": false, "false": false, "No": false, "off": false,
	} {
		if got := ParseBoolSetting(raw, !want); got != want {
			t.Errorf("ParseBoolSetting(%q)=%v want %v", raw, got, want)
		}
	}
	if !ParseBoolSetting("garbage", true) || ParseBoolSetting("", false) {
		t.Error("unknown bool must return the default")
	}
	if ClampProactiveCap(-1) != 0 {
		t.Error("negative proactive cap must clamp to 0")
	}
	cfg := HeartbeatConfig{ProactiveDailyCap: -2}
	if cfg.proactiveCap() != 0 {
		t.Error("heartbeat negative cap must clamp to 0, not unlimited")
	}
}

// M21: active-chat relevance, 10-minute freshness, OR defer.
func TestDecideReportRelevanceFreshness(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	done := &Task{ID: "sub_x", AccountID: "a1", ChatID: 200, ChatType: "group",
		Status: StatusDone, ResultSummary: "結論",
		FinishedAt: now.Add(-5 * time.Minute).Format(time.RFC3339)}
	// Active in another chat: group result defers.
	dec := DecideReport(done, ReportContext{Now: now, LocalHour: 14,
		LastUserAt: now.Add(-time.Minute), ActiveChatID: 100})
	if dec.Action != ReportDefer || dec.Reason != "other-chat-inactive" {
		t.Fatalf("other-chat group result: %+v", dec)
	}
	// Same chat, fresh, user active: immediate.
	dec = DecideReport(done, ReportContext{Now: now, LocalHour: 14,
		LastUserAt: now.Add(-time.Minute), ActiveChatID: 200})
	if dec.Action != ReportNow || dec.Reason != "fresh-active" {
		t.Fatalf("fresh active: %+v", dec)
	}
	// Private task surfaces even when another chat is active.
	priv := *done
	priv.ChatType = "private"
	dec = DecideReport(&priv, ReportContext{Now: now, LocalHour: 14,
		LastUserAt: now.Add(-time.Minute), ActiveChatID: 100})
	if dec.Action == ReportDefer {
		t.Fatalf("private result must not defer for other chat: %+v", dec)
	}
	// Inactive >6h in daytime defers (OR semantics).
	stale := *done
	stale.FinishedAt = now.Add(-time.Hour).Format(time.RFC3339)
	dec = DecideReport(&stale, ReportContext{Now: now, LocalHour: 14,
		LastUserAt: now.Add(-7 * time.Hour), ActiveChatID: 200})
	if dec.Action != ReportDefer {
		t.Fatalf("inactive-long daytime must defer (OR): %+v", dec)
	}
}

// L1: same-status illegal, terminal final, extra transitions pinned.
func TestStateMachineStrict(t *testing.T) {
	for _, s := range []Status{StatusQueued, StatusRunning, StatusWaitingInput,
		StatusWaitingApproval, StatusPaused, StatusDone, StatusFailed, StatusCancelled} {
		if CanTransition(s, s) {
			t.Errorf("same-status %s->%s must be illegal", s, s)
		}
	}
	for _, to := range []Status{StatusQueued, StatusRunning, StatusPaused, StatusDone, StatusFailed, StatusCancelled} {
		if CanTransition(StatusDone, to) || CanTransition(StatusCancelled, to) {
			t.Errorf("terminal must not move to %s", to)
		}
	}
	// Design graph + retained extras.
	legal := [][2]Status{
		{StatusQueued, StatusRunning}, {StatusQueued, StatusCancelled},
		{StatusRunning, StatusDone}, {StatusRunning, StatusWaitingInput},
		{StatusRunning, StatusWaitingApproval}, {StatusRunning, StatusPaused},
		{StatusRunning, StatusFailed}, {StatusRunning, StatusCancelled},
		{StatusWaitingInput, StatusCancelled}, {StatusPaused, StatusQueued},
		{StatusPaused, StatusCancelled},
		// retained extras (documented in types.go)
		{StatusQueued, StatusPaused}, {StatusRunning, StatusQueued},
		{StatusWaitingInput, StatusQueued}, {StatusWaitingApproval, StatusQueued},
		{StatusWaitingInput, StatusPaused}, {StatusWaitingApproval, StatusPaused},
		{StatusFailed, StatusQueued},
	}
	for _, p := range legal {
		if !CanTransition(p[0], p[1]) {
			t.Errorf("%s->%s must be legal", p[0], p[1])
		}
	}
	illegal := [][2]Status{
		{StatusQueued, StatusDone}, {StatusQueued, StatusFailed},
		{StatusWaitingInput, StatusRunning}, // bypasses claim/fencing
		{StatusPaused, StatusRunning}, {StatusPaused, StatusFailed},
		{StatusDone, StatusQueued},
	}
	for _, p := range illegal {
		if CanTransition(p[0], p[1]) {
			t.Errorf("%s->%s must be illegal", p[0], p[1])
		}
	}
}

// L2: free-text/missing deadline gets the 24h default wake_at.
func TestWaitingDeadlineDefault(t *testing.T) {
	reg := testRegistry(t)
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	reg.SetClock(func() time.Time { return base })
	for i, deadline := range []string{"", "明天早上再說", "whenever"} {
		task := mkTask(fmt.Sprintf("l2-%d", i))
		task.Brief.Deadline = deadline
		stored, _, err := reg.CreateTask(task)
		if err != nil {
			t.Fatal(err)
		}
		if stored.DeadlineAt != "" {
			t.Fatalf("free-text deadline must not become deadline_at: %q", stored.DeadlineAt)
		}
		claimed, ok, _ := reg.ClaimTask(stored.ID, 2, time.Hour)
		if !ok {
			t.Fatal("claim")
		}
		parked, err := reg.ParkTask(stored.ID, claimed.LeaseOwner, StatusWaitingInput,
			TransitionOpts{ProgressNote: "q", WakeAt: deadline})
		if err != nil {
			t.Fatal(err)
		}
		want := base.Add(DefaultWaitingDeadline).Format(time.RFC3339)
		if parked.WakeAt != want {
			t.Fatalf("deadline %q wake_at=%s want default %s", deadline, parked.WakeAt, want)
		}
	}
	// Parseable deadline is honored.
	task := mkTask("l2-ok")
	task.Brief.Deadline = "2027-01-03T09:00:00+08:00"
	stored, _, _ := reg.CreateTask(task)
	if stored.DeadlineAt != "2027-01-03T01:00:00Z" {
		t.Fatalf("deadline_at=%s", stored.DeadlineAt)
	}
}

// L6: digest claim lease/reclaim, empty release refunds cap,
// deferred-report dedupe, conflict proposals in digest.
func TestDigestClaimLeaseAndDedupe(t *testing.T) {
	reg := testRegistry(t)
	base := time.Date(2027, 1, 2, 0, 30, 0, 0, time.UTC) // 08:30 Taipei
	clock := base
	reg.SetClock(func() time.Time { return clock })
	date := ProactiveDate(base)
	token, ok := reg.ClaimDigest("a1", date, 3)
	if !ok || token == "" {
		t.Fatal("first digest claim")
	}
	if _, ok := reg.ClaimDigest("a1", date, 3); ok {
		t.Fatal("concurrent claim inside lease must fail")
	}
	// Crash before send: lease expires, reclaim succeeds, and the
	// unified count stays 1.
	clock = clock.Add(DigestClaimLease + time.Minute)
	token2, ok := reg.ClaimDigest("a1", date, 3)
	if !ok || token2 == token {
		t.Fatal("expired claim must be reclaimable with a new token")
	}
	if n := reg.ProactiveCountToday("a1", date); n != 1 {
		t.Fatalf("reclaim double-charged cap: %d", n)
	}
	if !reg.MarkDigestSent("a1", date, token2) {
		t.Fatal("mark sent")
	}
	if _, ok := reg.ClaimDigest("a1", date, 3); ok {
		t.Fatal("sent digest must not re-claim")
	}
	// Empty digest release refunds the cap slot.
	token3, ok := reg.ClaimDigest("a2", date, 3)
	if !ok {
		t.Fatal("a2 claim")
	}
	reg.ReleaseDigestClaim("a2", date, token3)
	if n := reg.ProactiveCountToday("a2", date); n != 0 {
		t.Fatalf("released empty digest must refund cap, count=%d", n)
	}
	// BuildDigest: dedupe across sections + already-reported,
	// conflict proposals counted.
	shared := &Task{ID: "sub_shared", Title: "共享任務", ResultSummary: "結論",
		CreatedAt: "2027-01-02T00:00:00Z"}
	reported := &Task{ID: "sub_reported", Title: "已延後彙報", ResultSummary: "結論",
		CreatedAt: "2027-01-02T00:00:00Z"}
	text := BuildDigest(&DigestInput{
		Date:               date,
		Completed:          []*Task{shared, reported},
		WatchResults:       []*Task{shared},
		ConflictProposals:  2,
		AlreadyReportedIDs: map[string]bool{"sub_reported": true},
	})
	if strings.Count(text, "共享任務") != 1 {
		t.Fatalf("task must render once:\n%s", text)
	}
	if strings.Contains(text, "已延後彙報") {
		t.Fatalf("already-reported task repeated in digest:\n%s", text)
	}
	if !strings.Contains(text, "衝突待審記憶提案：2") {
		t.Fatalf("conflict proposals missing:\n%s", text)
	}
}

// L7: bare payloads become legal envelopes everywhere.
func TestBarePayloadsBecomeEnvelopes(t *testing.T) {
	reg := testRegistry(t)
	task, _, _ := reg.CreateTask(mkTask("l7"))
	if _, err := reg.AddInbox(InboxEvent{AccountID: "a1", ChatID: 100, TaskID: task.ID,
		Kind: EventProgress, DedupeKey: "deliver-notice:x", PayloadJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddOutbox(OutboxEvent{AccountID: "a1", ChatID: 100, TaskID: task.ID,
		DedupeKey: "deliver:x", PayloadJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	events, _ := reg.InboxForTask(task.ID, EventProgress)
	if _, err := ParseEnvelope(events[0].PayloadJSON); err != nil {
		t.Fatalf("inbox bare payload not enveloped: %v", err)
	}
	pending, _ := reg.PendingOutbox(10)
	if _, err := ParseEnvelope(pending[0].PayloadJSON); err != nil {
		t.Fatalf("outbox bare payload not enveloped: %v", err)
	}
	if _, err := ParseEnvelope(DeliverNoticeEnvelope(task)); err != nil {
		t.Fatalf("DeliverNoticeEnvelope invalid: %v", err)
	}
}
