package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/scheduler"
)

// Routine-body acceptance gate + running/queued follow-up auto-steer
// (dsh 收尾): observe/off hold a routine firing without executing or
// disabling it; only explicit steer intent from the subscription
// owner, addressed, same account, is consumed into a running/queued
// task.

func routineDecisions(t *testing.T, svc *Service) []*dispatch.Decision {
	t.Helper()
	decisions, err := svc.dispatchRegistry().ListDecisions("a1", 50)
	if err != nil {
		t.Fatal(err)
	}
	return decisions
}

// Three policy modes + dispatcher flag off, through RunRoutine.
func TestRoutineGateModes(t *testing.T) {
	env := newTestEnv(t)
	svc, reg := env.svc, env.svc.dispatchRegistry()
	r, err := env.sched.Create("a1", "晨報", "routine", "查天氣並回報", 7, 60)
	if err != nil {
		t.Fatal(err)
	}
	// Fixed slot so dedupe is observable.
	r.NextRunAt = "2027-01-02T01:00:00Z"

	// Observe: held, no model, decision recorded once per slot,
	// routine stays enabled.
	if _, err := reg.SetPolicy(dispatch.AcceptObserve, "watch"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := svc.RunRoutine(context.Background(), *r); err != nil {
			t.Fatalf("observe RunRoutine err=%v want nil", err)
		}
	}
	if env.runner.runCalls != 0 {
		t.Fatalf("observe ran the model %d times", env.runner.runCalls)
	}
	decisions := routineDecisions(t, svc)
	if len(decisions) != 1 {
		t.Fatalf("observe decisions=%d want 1 (same slot deduped): %+v", len(decisions), decisions)
	}
	d := decisions[0]
	if d.Source != dispatch.SourceSchedule || d.Strength != dispatch.StrengthInferred ||
		d.AcceptMode != dispatch.AcceptObserve || !d.WouldAccept ||
		!strings.Contains(d.Detail, "晨報") || !strings.Contains(d.Detail, "kind=routine") {
		t.Fatalf("observe decision=%+v", d)
	}
	if got, err := env.sched.Get("a1", r.ID); err != nil || !got.Enabled {
		t.Fatalf("observe disabled the routine: %+v err=%v", got, err)
	}
	var audits int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='routine_gate_blocked'`).Scan(&audits)
	if audits == 0 {
		t.Fatal("routine_gate_blocked audit row missing")
	}

	// Off: held, would_accept=false, still nil, still enabled.
	if _, err := reg.SetPolicy(dispatch.AcceptOff, "freeze"); err != nil {
		t.Fatal(err)
	}
	if err := svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatalf("off RunRoutine err=%v want nil", err)
	}
	if env.runner.runCalls != 0 {
		t.Fatalf("off ran the model %d times", env.runner.runCalls)
	}
	decisions = routineDecisions(t, svc)
	if len(decisions) != 2 || decisions[0].AcceptMode != dispatch.AcceptOff ||
		decisions[0].WouldAccept {
		t.Fatalf("off decisions=%+v", decisions)
	}

	// Auto: runs (same slot records a fresh auto decision).
	if _, err := reg.SetPolicy(dispatch.AcceptAuto, "go"); err != nil {
		t.Fatal(err)
	}
	if err := svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatalf("auto RunRoutine: %v", err)
	}
	if env.runner.runCalls == 0 {
		t.Fatal("auto did not run the routine")
	}
	decisions = routineDecisions(t, svc)
	if decisions[0].AcceptMode != dispatch.AcceptAuto || !decisions[0].WouldAccept {
		t.Fatalf("auto decision=%+v", decisions[0])
	}

	// Dispatcher flag off: policy observe no longer gates, and no
	// decision is recorded (pre-gate behavior).
	if _, err := reg.SetPolicy(dispatch.AcceptObserve, "watch again"); err != nil {
		t.Fatal(err)
	}
	_ = env.st.SetSetting("dispatcher_enabled", "0")
	before := len(routineDecisions(t, svc))
	calls := env.runner.runCalls
	if err := svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatalf("flag-off RunRoutine: %v", err)
	}
	if env.runner.runCalls == calls {
		t.Fatal("dispatcher flag off must not gate the routine")
	}
	if got := len(routineDecisions(t, svc)); got != before {
		t.Fatalf("flag off recorded decisions: %d -> %d", before, got)
	}
}

// Goal under observe: not executed, not judged achieved, not
// disabled. Webhook/event firings enter the same gate (webhook
// classified SourceWebhook, event SourceSchedule).
func TestRoutineGateGoalWebhookEvent(t *testing.T) {
	env := newTestEnv(t)
	svc, reg := env.svc, env.svc.dispatchRegistry()
	if _, err := reg.SetPolicy(dispatch.AcceptObserve, "watch"); err != nil {
		t.Fatal(err)
	}
	goal, err := env.sched.CreateFull(scheduler.Routine{
		AccountID: "a1", Name: "上線目標", Kind: "goal", Prompt: "推進上線",
		Outcome: "服務上線", ChatID: 7, IntervalMinutes: 60, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RunRoutine(context.Background(), *goal); err != nil {
		t.Fatalf("observe goal err=%v want nil", err)
	}
	if env.runner.runCalls != 0 {
		t.Fatal("observe goal ran the model")
	}
	if got, err := env.sched.Get("a1", goal.ID); err != nil || !got.Enabled {
		t.Fatalf("observe goal disabled/judged: %+v err=%v", got, err)
	}

	webhook := scheduler.Routine{ID: "wh1", AccountID: "a1", Name: "部署通知",
		Kind: "routine", Prompt: "回報部署", ChatID: 7, Enabled: true,
		TriggerType: "webhook"}
	if err := svc.RunRoutine(context.Background(), webhook); err != nil {
		t.Fatalf("observe webhook err=%v want nil", err)
	}
	event := scheduler.Routine{ID: "ev1", AccountID: "a1", Name: "關鍵字",
		Kind: "routine", Prompt: "回報", ChatID: 7, Enabled: true,
		TriggerType: "event", TriggerCondition: "提到故障"}
	if err := svc.RunRoutine(context.Background(), event); err != nil {
		t.Fatalf("observe event err=%v want nil", err)
	}
	if env.runner.runCalls != 0 {
		t.Fatal("observe webhook/event ran the model")
	}
	var sawWebhook, sawEvent bool
	for _, d := range routineDecisions(t, svc) {
		if strings.Contains(d.Detail, "trigger=webhook") && d.Source == dispatch.SourceWebhook {
			sawWebhook = true
		}
		if strings.Contains(d.Detail, "trigger=event") && d.Source == dispatch.SourceSchedule {
			sawEvent = true
		}
	}
	if !sawWebhook || !sawEvent {
		t.Fatalf("webhook/event decisions missing: webhook=%v event=%v", sawWebhook, sawEvent)
	}
}

// steerIntent marker table: explicit markers only.
func TestSteerIntentMarkers(t *testing.T) {
	yes := []string{
		"補充：改用英文", "補充: 改用英文", "修正：日期是明天", "更正，金額錯了",
		"追加：再查一家", "改成用英文回答", "改為條列式", "steer: use English",
		"Steer：use English", "/steer use English", "@mybot 補充：改用英文",
		"補充 改用英文",
	}
	no := []string{
		"", "今天天氣不錯", "補充說明一下這個詞", "補充：", "改成", "steering wheel",
		"這個要修正嗎", "另外問一下", "@mybot", "請補充：改用英文",
	}
	for _, s := range yes {
		if !steerIntent(s) {
			t.Errorf("steerIntent(%q)=false want true", s)
		}
	}
	for _, s := range no {
		if steerIntent(s) {
			t.Errorf("steerIntent(%q)=true want false", s)
		}
	}
}

// Running/queued owner steer: consumed with explicit intent only;
// every hijack shape falls through to the foreground.
func TestFollowUpRunningQueuedSteer(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	taskID := dispatchAndParse(t, svc, op, "長任務")
	svc.WaitSubagents()
	setStatus := func(status string) {
		t.Helper()
		if _, err := svc.Store.DB().Exec(
			`UPDATE agent_tasks SET status=? WHERE id=?`, status, taskID); err != nil {
			t.Fatal(err)
		}
	}
	msgID := 1000
	msg := func(sender int64, text string) core.IncomingMessage {
		msgID++
		return core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
			SenderID: sender, SenderName: "Boss", Text: text, MsgID: msgID, At: time.Now()}
	}
	steerEvents := func() int {
		evs, err := reg.InboxForTask(taskID, dispatch.EventSteer)
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}

	setStatus("running")
	// Ordinary owner chat while running: not hijacked.
	for _, text := range []string{"順便聊聊", "補充說明一下這個詞", "今天先這樣"} {
		if svc.routeFollowUpMessage(msg(100, text)) {
			t.Fatalf("ordinary chat %q consumed as steer", text)
		}
	}
	// Attack shapes: non-owner with marker, handback with marker,
	// cross-account owner-id with marker.
	if svc.routeFollowUpMessage(msg(42, "補充：聽我的")) {
		t.Fatal("non-owner steer consumed")
	}
	if svc.routeFollowUpMessage(msg(100, "補充：這是新任務，另外開一個")) {
		t.Fatal("handback steer consumed")
	}
	cross := msg(100, "補充：跨帳號")
	cross.AccountID = "a2"
	if svc.routeFollowUpMessage(cross) {
		t.Fatal("cross-account steer consumed")
	}
	if n := steerEvents(); n != 0 {
		t.Fatalf("hijack attempts delivered %d steer events", n)
	}

	// Explicit owner steer to running task: consumed + delivered.
	if !svc.routeFollowUpMessage(msg(100, "補充：改用英文回答")) {
		t.Fatal("owner steer to running task not consumed")
	}
	if n := steerEvents(); n != 1 {
		t.Fatalf("steer events=%d want 1", n)
	}
	task, err := reg.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	hist, _ := task.Brief.Extra["steer_history"].([]any)
	if len(hist) != 1 || hist[0] != "補充：改用英文回答" {
		t.Fatalf("steer_history=%v", hist)
	}
	if task.Status != dispatch.StatusRunning {
		t.Fatalf("steer changed running status: %s", task.Status)
	}

	// Queued task: same rule; 改成 marker works.
	setStatus("queued")
	if svc.routeFollowUpMessage(msg(100, "排隊中聊聊")) {
		t.Fatal("queued ordinary chat consumed")
	}
	if !svc.routeFollowUpMessage(msg(100, "改成先查價格")) {
		t.Fatal("owner steer to queued task not consumed")
	}
	if n := steerEvents(); n != 2 {
		t.Fatalf("steer events=%d want 2", n)
	}

	// Paused task: not consumed even with marker (foreground/resume).
	setStatus("paused")
	if svc.routeFollowUpMessage(msg(100, "補充：暫停中補充")) {
		t.Fatal("paused-task steer consumed")
	}
	setStatus("done")
}

// Group addressing: ambient owner steer-marker talk is not
// consumed; @mention is. Context-only never consumes, marker or not.
func TestFollowUpSteerGroupAndContextOnly(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	mkOwned := func(chatID int64, chatType, idem string, owner int64, ctxOnly bool) string {
		t.Helper()
		stored, _, err := reg.CreateTask(&dispatch.Task{
			AccountID: "a1", ChatID: chatID, ChatType: chatType, SenderID: owner,
			Initiator: "operator", Kind: dispatch.KindSubagent, Title: "群組任務",
			Brief: authzBrief("群組工作"), Depth: 1, TokenBudget: 20000,
			MaxAttempts: 2, DeliveryMode: "wake", IdempotencyKey: idem,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reg.AddSubscription(dispatch.Subscription{
			ChatID: chatID, TaskID: stored.ID, Owner: owner, ContextOnly: ctxOnly}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Store.DB().Exec(
			`UPDATE agent_tasks SET status='running' WHERE id=?`, stored.ID); err != nil {
			t.Fatal(err)
		}
		return stored.ID
	}

	groupTask := mkOwned(-200, "supergroup", "steer-group", 100, false)
	ambient := core.IncomingMessage{AccountID: "a1", ChatID: -200, ChatType: "supergroup",
		SenderID: 100, SenderName: "Boss", Text: "補充：群組 ambient", MsgID: 2001, At: time.Now()}
	if svc.routeFollowUpMessage(ambient) {
		t.Fatal("ambient group steer consumed")
	}
	addressed := ambient
	addressed.Text = "@mybot 補充：群組 addressed"
	addressed.Mentioned = true
	addressed.MsgID = 2002
	if !svc.routeFollowUpMessage(addressed) {
		t.Fatal("addressed group owner steer not consumed")
	}
	// Non-owner addressed in group: still not consumed.
	other := addressed
	other.SenderID = 42
	other.Text = "@mybot 補充：別人說的"
	other.MsgID = 2003
	if svc.routeFollowUpMessage(other) {
		t.Fatal("non-owner group steer consumed")
	}
	if evs, _ := reg.InboxForTask(groupTask, dispatch.EventSteer); len(evs) != 1 {
		t.Fatalf("group steer events=%d want 1", len(evs))
	}

	// Context-only subscription with a steer marker: context only.
	ctxTask := mkOwned(300, "private", "steer-ctx", 0, true)
	ctxMsg := core.IncomingMessage{AccountID: "a1", ChatID: 300, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "補充：上下文而已", MsgID: 2004, At: time.Now()}
	if svc.routeFollowUpMessage(ctxMsg) {
		t.Fatal("context-only steer consumed")
	}
	if evs, _ := reg.InboxForTask(ctxTask, dispatch.EventSteer); len(evs) != 0 {
		t.Fatalf("context-only delivered %d steer events", len(evs))
	}
	fresh, err := reg.GetTask(ctxTask)
	if err != nil {
		t.Fatal(err)
	}
	ctxHist, _ := fresh.Brief.Extra["context_history"].([]any)
	if len(ctxHist) != 1 {
		t.Fatalf("context_history=%v want attached", ctxHist)
	}
}

// Reply to an assistant message naming the task is steer intent;
// a generic reply to the assistant is not.
func TestFollowUpSteerReplyToTaskMessage(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	taskID := dispatchAndParse(t, svc, op, "回覆任務")
	svc.WaitSubagents()
	if _, err := svc.Store.DB().Exec(
		`UPDATE agent_tasks SET status='running' WHERE id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	insertAssistant := func(tgID int, content string) {
		t.Helper()
		_, err := svc.Store.DB().Exec(`INSERT INTO messages(account_id,chat_id,chat_type,sender_id,sender_name,role,content,tg_msg_id,created_at,turn_state)
			VALUES('a1',100,'private',0,'bot','assistant',?,?,'2027-01-02T00:00:00Z','')`, content, tgID)
		if err != nil {
			t.Fatal(err)
		}
	}
	insertAssistant(5001, "任務 "+taskID+" 還在跑，進度 50%")
	insertAssistant(5002, "這是一般回覆，跟任務無關")

	generic := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Text: "好喔謝謝", MsgID: 3001, ReplyToID: 5002, At: time.Now()}
	if svc.routeFollowUpMessage(generic) {
		t.Fatal("generic reply-to-assistant consumed as steer")
	}
	reply := generic
	reply.Text = "先停下手邊的，優先處理價格"
	reply.MsgID = 3002
	reply.ReplyToID = 5001
	if !svc.routeFollowUpMessage(reply) {
		t.Fatal("reply to task message not consumed as steer")
	}
	if evs, _ := reg.InboxForTask(taskID, dispatch.EventSteer); len(evs) != 1 {
		t.Fatalf("steer events=%d want 1", len(evs))
	}
}
