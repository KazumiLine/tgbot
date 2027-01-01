package pipeline

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/scheduler"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

type fakeRunner struct {
	mu        sync.Mutex
	runFunc   func(call int, history []*agent.Message) (*agent.Result, error)
	genFunc   func(system, user string) (string, error)
	runCalls  int
	genCalls  int
	lastTools []string
}

func (f *fakeRunner) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, toolList []agent.Tool, maxIterations int) (*agent.Result, error) {
	f.mu.Lock()
	f.runCalls++
	call := f.runCalls
	f.lastTools = nil
	for _, t := range toolList {
		if info, err := t.Info(ctx); err == nil {
			f.lastTools = append(f.lastTools, info.Name)
		}
	}
	f.mu.Unlock()
	if f.runFunc != nil {
		return f.runFunc(call, history)
	}
	return &agent.Result{Text: "done", ToolCalls: 1}, nil
}

func (f *fakeRunner) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	f.mu.Lock()
	f.genCalls++
	f.mu.Unlock()
	if f.genFunc != nil {
		return f.genFunc(system, user)
	}
	return "{}", nil
}

type fakeBridge struct {
	mu   sync.Mutex
	sent []string
	docs []string
}

func (b *fakeBridge) AccountID() string { return "a1" }
func (b *fakeBridge) Connected() bool   { return true }
func (b *fakeBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, text)
	return len(b.sent), nil
}
func (b *fakeBridge) EditText(ctx context.Context, chatID int64, msgID int, text string) error {
	return nil
}
func (b *fakeBridge) DeleteMessages(ctx context.Context, chatID int64, msgIDs []int) error {
	return nil
}
func (b *fakeBridge) React(ctx context.Context, chatID int64, msgID int, emoji string) error {
	return nil
}
func (b *fakeBridge) SendTyping(ctx context.Context, chatID int64) error { return nil }
func (b *fakeBridge) SendPhoto(ctx context.Context, chatID int64, path, caption string) error {
	return nil
}
func (b *fakeBridge) SendDocument(ctx context.Context, chatID int64, path, caption string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.docs = append(b.docs, path)
	return nil
}
func (b *fakeBridge) Dialogs(ctx context.Context, limit int) ([]core.Dialog, error) { return nil, nil }
func (b *fakeBridge) History(ctx context.Context, chatID int64, limit int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (b *fakeBridge) Search(ctx context.Context, chatID int64, query string, limit int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (b *fakeBridge) GlobalSearch(ctx context.Context, query string, limit int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (b *fakeBridge) JoinChat(ctx context.Context, link string) error   { return nil }
func (b *fakeBridge) LeaveChat(ctx context.Context, chatID int64) error { return nil }
func (b *fakeBridge) KickUser(ctx context.Context, chatID, userID int64, ban bool) error {
	return nil
}
func (b *fakeBridge) PinMessage(ctx context.Context, chatID int64, msgID int) error { return nil }
func (b *fakeBridge) SendPoll(ctx context.Context, chatID int64, question string, options []string) error {
	return nil
}
func (b *fakeBridge) DownloadMedia(ctx context.Context, chatID int64, msgID int) (*core.DownloadedMedia, error) {
	return nil, nil
}
func (b *fakeBridge) UpdateProfile(ctx context.Context, firstName, lastName, bio string) error {
	return nil
}
func (b *fakeBridge) Stop() {}

func (b *fakeBridge) joined() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.sent, "\n")
}

type testEnv struct {
	svc    *Service
	st     *store.Store
	runner *fakeRunner
	bridge *fakeBridge
	sched  *scheduler.Service
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := store.Now()
	_, err = st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,model,created_at)
		VALUES('p1','main','openai','fake',?),('p2','util','openai','fake-util',?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,created_at,updated_at)
		VALUES('a1','BotOne','persona text',7,'p1','p2',1,?,?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetSetting("learning_enabled", "0")
	mem := memory.New(st)
	sched := scheduler.New(st)
	runner := &fakeRunner{}
	bridge := &fakeBridge{}
	svc := &Service{Store: st, Memory: mem, Runner: runner, Scheduler: sched,
		BridgeFor: func(string) (core.Bridge, bool) { return bridge, true },
		ToolsDeps: func(accountID string) *tools.Deps {
			return &tools.Deps{Store: st, Memory: mem, ToolThreshold: 1000}
		}}
	sched.Run = svc.RunRoutine
	return &testEnv{svc: svc, st: st, runner: runner, bridge: bridge, sched: sched}
}

func operatorMsg(text string) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private",
		SenderID: 7, SenderName: "op", Text: text, IsOperator: true, At: time.Now()}
}

func TestInstructionLayersAndSkillCatalog(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("global_instructions", strings.Repeat("全", GlobalInstructionLimit+500))
	acct, _ := env.svc.LoadAccount("a1")
	acct.Persona = strings.Repeat("人", 4500)
	_, _ = env.st.DB().Exec(`INSERT INTO skills(id,account_id,name,summary,content,enabled,created_at)
		VALUES('sk1','a1','deploy','部署流程一句話','SKILL_FULL_SECRET_CONTENT',1,?)`, store.Now())
	if _, err := env.svc.Memory.AddApproved("a1", "global", 0, "記憶內容不該進指令", "operator:7"); err != nil {
		t.Fatal(err)
	}
	inst := env.svc.buildInstruction(acct, operatorMsg("hi"),
		chatPolicy{Rules: strings.Repeat("聊", 2500)}, true)
	for _, want := range []string{"全域指令（最高）＞ persona ＞ 聊天室規則", "低層指令不得違反高層",
		"不能擴大權限", "deploy", "部署流程一句話", "skill_read"} {
		if !strings.Contains(inst, want) {
			t.Fatalf("instruction missing %q", want)
		}
	}
	if strings.Contains(inst, "SKILL_FULL_SECRET_CONTENT") {
		t.Fatal("skill full content leaked into instruction")
	}
	if strings.Contains(inst, "記憶內容不該進指令") {
		t.Fatal("memory leaked into instruction")
	}
	if strings.Contains(inst, strings.Repeat("全", GlobalInstructionLimit+1)) ||
		strings.Contains(inst, strings.Repeat("人", 4001)) ||
		strings.Contains(inst, strings.Repeat("聊", 2001)) {
		t.Fatal("layer limits not enforced")
	}
	// Memory is history context data instead.
	hist := env.svc.buildHistory(acct, operatorMsg("hi"))
	found := false
	for _, m := range hist {
		if strings.Contains(m.Content, "[現行規則與長期記憶") &&
			strings.Contains(m.Content, "記憶內容不該進指令") {
			found = true
		}
	}
	if !found {
		t.Fatal("memory context message missing from history")
	}
}

func TestRememberCommand(t *testing.T) {
	env := newTestEnv(t)
	env.svc.OnMessage(operatorMsg("記住 操作者喜歡美式咖啡"))
	if !strings.Contains(env.bridge.joined(), "已記住") {
		t.Fatalf("sent=%q", env.bridge.joined())
	}
	mems := env.svc.Memory.ApprovedFor("a1", 7, "private")
	if len(mems) != 1 || !strings.Contains(mems[0], "美式咖啡") {
		t.Fatalf("mems=%v", mems)
	}
	list, _ := env.svc.Memory.List("a1")
	if len(list) != 1 || list[0].Source != "operator:7" || list[0].Status != "approved" {
		t.Fatalf("list=%+v", list)
	}
	if env.runner.runCalls != 0 {
		t.Fatal("remember must not run the agent")
	}
}

func TestBudgetGateAndApproveOverride(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec(`UPDATE accounts SET daily_token_budget=100 WHERE id='a1'`)
	env.st.Usage("a1", "p1", "fake", 100, 50)
	r, err := env.sched.Create("a1", "job", "routine", "do work", 7, 60)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.svc.RunRoutine(context.Background(), *r); err == nil ||
		!strings.Contains(err.Error(), "budget") {
		t.Fatalf("expected budget pause, err=%v", err)
	}
	var approvalID string
	err = env.st.DB().QueryRow(`SELECT id FROM approvals WHERE kind='budget' AND status='pending'`).Scan(&approvalID)
	if err != nil {
		t.Fatalf("budget approval missing: %v", err)
	}
	// Budget errors are logged for the admin Logs page, never sent to Telegram.
	if env.bridge.joined() != "" {
		t.Fatalf("budget error leaked to chat: %q", env.bridge.joined())
	}
	var logged int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM app_logs WHERE level='error' AND message LIKE '%預算已用完%'`).Scan(&logged)
	if logged == 0 {
		t.Fatal("budget error not logged to app_logs")
	}
	// Second run reuses the same pending approval (no spam).
	_ = env.svc.RunRoutine(context.Background(), *r)
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM approvals WHERE kind='budget'`).Scan(&n)
	if n != 1 {
		t.Fatalf("budget approvals=%d", n)
	}
	// Approve releases today.
	if !env.svc.handleOperatorCommand(operatorMsg("approve " + approvalID)) {
		t.Fatal("approve not handled")
	}
	if env.st.GetSetting("budget_override:a1") != todayUTC() {
		t.Fatal("override not recorded")
	}
	if err := env.svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatalf("run after override: %v", err)
	}
}

func TestStopCheckPushesBack(t *testing.T) {
	env := newTestEnv(t)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		if call == 1 {
			return &agent.Result{Text: "請您提供資料，我無法完成。", ToolCalls: 0}, nil
		}
		return &agent.Result{Text: "已用工具處理完畢。", ToolCalls: 2}, nil
	}
	r, _ := env.sched.Create("a1", "job", "routine", "do work", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatal(err)
	}
	if env.runner.runCalls != 2 {
		t.Fatalf("runCalls=%d", env.runner.runCalls)
	}
	if !strings.Contains(env.bridge.joined(), "已用工具處理完畢") {
		t.Fatalf("sent=%q", env.bridge.joined())
	}
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE content LIKE '%無人看守%'`).Scan(&n)
	if n != 0 {
		t.Fatal("stop-check nudge must not be stored")
	}
}

func TestStopCheckMaxTwoPushes(t *testing.T) {
	env := newTestEnv(t)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "需要你來決定，無法完成。", ToolCalls: 0}, nil
	}
	r, _ := env.sched.Create("a1", "job", "heartbeat", "check", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatal(err)
	}
	if env.runner.runCalls != 3 {
		t.Fatalf("expected 1+2 pushes, runCalls=%d", env.runner.runCalls)
	}
}

func TestCompactionThrashStopsRun(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("context_token_limit", "10")
	env.runner.genFunc = func(system, user string) (string, error) {
		return strings.Repeat("摘要內容很長", 200), nil
	}
	for i := 0; i < 30; i++ {
		_ = env.svc.Memory.Record("a1", 7, "private", 7, "op", "user",
			fmt.Sprintf("第%d則很長的訊息內容內容內容", i), i)
	}
	r, _ := env.sched.Create("a1", "job", "routine", "do", 7, 60)
	err := env.svc.RunRoutine(context.Background(), *r)
	if err == nil || !strings.Contains(err.Error(), "thrash") {
		t.Fatalf("expected thrash stop, err=%v", err)
	}
	if env.runner.runCalls != 0 {
		t.Fatal("agent must not run on thrash")
	}
	if env.bridge.joined() != "" {
		t.Fatalf("thrash error leaked to chat: %q", env.bridge.joined())
	}
	var logged int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM app_logs WHERE level='error' AND message LIKE '%compaction thrash%'`).Scan(&logged)
	if logged == 0 {
		t.Fatal("thrash error not logged to app_logs")
	}
}

func TestGrantPatternsAndCheck(t *testing.T) {
	env := newTestEnv(t)
	if got := SudoPattern("sudo systemctl restart nginx"); got != "sudo:systemctl restart" {
		t.Fatalf("sudo pattern=%q", got)
	}
	if got := PaymentPattern("usdt", "TAbC"); got != "payment:USDT:tabc" {
		t.Fatalf("payment pattern=%q", got)
	}
	if got := MemoryPattern("private"); got != "memory:scope=private" {
		t.Fatalf("memory pattern=%q", got)
	}
	if err := env.svc.CreateGrant("a1", "chat", 555, "sudo", "sudo:echo"); err != nil {
		t.Fatal(err)
	}
	if !env.svc.CheckGrant("a1", 555, "sudo", "sudo:echo") {
		t.Fatal("chat grant should hit in origin chat")
	}
	if env.svc.CheckGrant("a1", 999, "sudo", "sudo:echo") {
		t.Fatal("chat grant must not hit other chats")
	}
	if err := env.svc.CreateGrant("a1", "account", 0, "payment", "payment:USDT:tabc"); err != nil {
		t.Fatal(err)
	}
	if !env.svc.CheckGrant("a1", 999, "payment", "payment:USDT:tabc") {
		t.Fatal("account grant should hit anywhere")
	}
}

func TestApproveSudoChatGrantThenAutoExec(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
		VALUES('ap1','sudo','echo hello-grant','pending',?)`, store.Now())
	env.svc.SetApprovalMeta("ap1", "a1", 555, "member")
	if !env.svc.handleOperatorCommand(operatorMsg("approve ap1 chat")) {
		t.Fatal("approve not handled")
	}
	if !env.svc.CheckGrant("a1", 555, "sudo", "sudo:echo") {
		t.Fatal("chat grant not created")
	}
	// Audit-first rows exist for the execution.
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='sudo_approve' AND status='done'`).Scan(&n)
	if n != 1 {
		t.Fatalf("sudo audit rows=%d", n)
	}
	// Next same-pattern request from that chat (bound via the
	// calling run's ToolContext) auto-executes via grant.
	sudoTC := core.ToolContext{AccountID: "a1", ChatID: 555, ChatType: "group",
		SenderID: 42, Initiator: "member"}
	_, err := env.svc.RequestApproval(context.Background(), sudoTC, "sudo", "echo second-run")
	if err == nil || !strings.Contains(err.Error(), "second-run") ||
		!strings.Contains(err.Error(), "勿重跑") {
		t.Fatalf("grant auto-exec err=%v", err)
	}
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='approval_grant_hit'`).Scan(&n)
	if n != 1 {
		t.Fatalf("grant hit audit rows=%d", n)
	}
	// Identical re-run is deduped (no second execution/audit intent).
	_, err = env.svc.RequestApproval(context.Background(), sudoTC, "sudo", "echo second-run")
	if err == nil || !strings.Contains(err.Error(), "second-run") {
		t.Fatalf("dedupe err=%v", err)
	}
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='sudo_grant_exec'`).Scan(&n)
	if n != 1 {
		t.Fatalf("grant exec audit rows=%d (dedupe failed)", n)
	}
}

func TestAnswerCommand(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
		VALUES('q1','ask_person','要選哪個？','pending',?)`, store.Now())
	if !env.svc.handleOperatorCommand(operatorMsg("answer q1 選第二個方案")) {
		t.Fatal("answer not handled")
	}
	var status, answer string
	_ = env.st.DB().QueryRow(`SELECT status,answer FROM approvals WHERE id='q1'`).Scan(&status, &answer)
	if answer != "選第二個方案" || status != "answered" {
		t.Fatalf("status=%q answer=%q", status, answer)
	}
}

func TestPaymentApproveAlwaysCreatesGrantAndAudit(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec(`INSERT INTO payment_intents(id,wallet_id,chain,asset,to_address,amount,status,created_at,updated_at)
		VALUES('pay1','w1','tron','USDT','TAddr','10','proposed',?,?)`, store.Now(), store.Now())
	env.svc.ApprovePayment = func(ctx context.Context, accountID, intentID string) (string, error) {
		return "付款完成", nil
	}
	env.svc.SetApprovalMeta("pay1", "a1", 555, "member")
	if !env.svc.handleOperatorCommand(operatorMsg("approve pay1 always")) {
		t.Fatal("approve not handled")
	}
	if !env.svc.CheckGrant("a1", 12345, "payment", PaymentPattern("USDT", "TAddr")) {
		t.Fatal("payment always grant missing")
	}
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE tool='payment_approve' AND status='done'`).Scan(&n)
	if n != 1 {
		t.Fatalf("payment audit rows=%d", n)
	}
	if !strings.Contains(env.bridge.joined(), "永遠自動核准") {
		t.Fatalf("sent=%q", env.bridge.joined())
	}
}

func TestLearningProposals(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("learning_enabled", "1")
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"memories":["操作者每週一開會"],"skills":[{"name":"weekly-report","summary":"週報流程","content":"步驟一二三"}]}`, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	env.svc.learnFromRun(context.Background(), acct, operatorMsg("以後週一開會"), "好")
	list, _ := env.svc.Memory.List("a1")
	if len(list) != 1 || list[0].Status != "pending" ||
		!strings.HasPrefix(list[0].Source, "learning:operator:") {
		t.Fatalf("memories=%+v", list)
	}
	var skillID string
	var enabled int
	err := env.st.DB().QueryRow(`SELECT id,enabled FROM skills WHERE account_id='a1' AND name='weekly-report'`).
		Scan(&skillID, &enabled)
	if err != nil || enabled != 1 {
		t.Fatalf("skill id=%q enabled=%d err=%v", skillID, enabled, err)
	}
	_ = skillID
	// Learned memories are pending and the operator gets a 記憶待審 notice
	// (plain text here: no helper bot in this env).
	if got := env.bridge.joined(); got != MemoryReviewNotice(list[0].ID, "private", "操作者每週一開會") {
		t.Fatalf("auto-learn review notice = %q", got)
	}
	var logs int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM app_logs WHERE level='info' AND message LIKE 'auto-learn:%'`).Scan(&logs)
	if logs != 2 {
		t.Fatalf("auto-learn app_logs rows=%d", logs)
	}
	// Disabled switch: no proposals.
	_ = env.st.SetSetting("learning_enabled", "0")
	env.svc.learnFromRun(context.Background(), acct, operatorMsg("x"), "y")
	list, _ = env.svc.Memory.List("a1")
	if len(list) != 1 {
		t.Fatalf("learning ran while disabled: %+v", list)
	}
}

func TestNLScheduleCreateAndValidation(t *testing.T) {
	env := newTestEnv(t)
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"name":"晨報","kind":"proactive","prompt":"整理晨報","interval_minutes":1440,"trigger_type":"schedule"}`, nil
	}
	reply := env.svc.createRoutineNL(context.Background(), operatorMsg(""), "每天早上整理晨報")
	if !strings.HasPrefix(reply, "已建立排程") {
		t.Fatalf("reply=%q", reply)
	}
	routines, _ := env.sched.List("a1")
	if len(routines) != 1 || routines[0].Kind != "proactive" {
		t.Fatalf("routines=%+v", routines)
	}
	// Parse failure writes nothing.
	env.runner.genFunc = func(system, user string) (string, error) { return "不是 JSON", nil }
	reply = env.svc.createRoutineNL(context.Background(), operatorMsg(""), "隨便")
	if !strings.HasPrefix(reply, "排程失敗") {
		t.Fatalf("reply=%q", reply)
	}
	// Validation failure (interval < 15) writes nothing.
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"name":"x","kind":"routine","prompt":"y","interval_minutes":5,"trigger_type":"schedule"}`, nil
	}
	reply = env.svc.createRoutineNL(context.Background(), operatorMsg(""), "每5分鐘")
	if !strings.HasPrefix(reply, "排程失敗") {
		t.Fatalf("reply=%q", reply)
	}
	routines, _ = env.sched.List("a1")
	if len(routines) != 1 {
		t.Fatalf("invalid NL schedule was written: %+v", routines)
	}
}

func TestEventRoutineTriggerAndCaps(t *testing.T) {
	env := newTestEnv(t)
	env.runner.genFunc = func(system, user string) (string, error) { return "yes", nil }
	r, err := env.sched.CreateFull(scheduler.Routine{AccountID: "a1", Name: "ship", Kind: "routine",
		Prompt: "回報出貨", ChatID: 7, IntervalMinutes: 60, Enabled: true,
		TriggerType: "event", TriggerCondition: "有人提到出貨"})
	if err != nil {
		t.Fatal(err)
	}
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "group",
		SenderID: 42, SenderName: "Alice", Text: "今天出貨了", At: time.Now()}
	env.svc.checkEventRoutines(context.Background(), msg)
	if env.runner.runCalls != 1 {
		t.Fatalf("event routine did not run, runCalls=%d", env.runner.runCalls)
	}
	got, _ := env.sched.Get("a1", r.ID)
	if got.LastStatus != "ok" {
		t.Fatalf("routine=%+v", got)
	}
	// Burst merge: immediate second message does not re-trigger.
	env.svc.checkEventRoutines(context.Background(), msg)
	if env.runner.runCalls != 1 {
		t.Fatalf("burst not merged, runCalls=%d", env.runner.runCalls)
	}
	// Hourly cap.
	env2 := newTestEnv(t)
	for i := 0; i < eventHourlyCap; i++ {
		if !env2.svc.claimEventSlot("a1", fmt.Sprintf("r%d", i)) {
			t.Fatalf("slot %d should pass", i)
		}
	}
	if env2.svc.claimEventSlot("a1", "one-more") {
		t.Fatal("hourly cap not enforced")
	}
}

func TestGoalDisablesOnlyWhenJudged(t *testing.T) {
	env := newTestEnv(t)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "報告已寄出，已完成。", ToolCalls: 1}, nil
	}
	env.runner.genFunc = func(system, user string) (string, error) { return "yes", nil }
	goal, err := env.sched.CreateFull(scheduler.Routine{AccountID: "a1", Name: "g", Kind: "goal",
		Prompt: "寄報告", Outcome: "報告已寄出", ChatID: 7, IntervalMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.sched.Trigger(context.Background(), "a1", goal.ID, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := env.sched.Get("a1", goal.ID)
	if got.Enabled {
		t.Fatal("achieved goal should be disabled")
	}
	// Plain routine claiming completion stays enabled.
	plain, _ := env.sched.Create("a1", "p", "routine", "做事", 7, 60)
	if err := env.sched.Trigger(context.Background(), "a1", plain.ID, ""); err != nil {
		t.Fatal(err)
	}
	got, _ = env.sched.Get("a1", plain.ID)
	if !got.Enabled {
		t.Fatal("plain routine must not self-disable on completion claim")
	}
}

func TestHandoff(t *testing.T) {
	env := newTestEnv(t)
	now := store.Now()
	_, _ = env.st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,created_at,updated_at)
		VALUES('a2','BotTwo','persona2',7,'p1','p2',1,?,?),('a3','BotOff','p',7,'p1','p2',0,?,?)`,
		now, now, now, now)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		joined := ""
		for _, m := range history {
			joined += m.Content
		}
		if !strings.Contains(joined, "邊界") || !strings.Contains(joined, "期望回覆格式") {
			t.Errorf("bounds/expected missing from handoff prompt: %q", joined)
		}
		return &agent.Result{Text: "委派結果內容", ToolCalls: 0}, nil
	}
	tc := core.ToolContext{AccountID: "a1", ChatID: 7, ChatType: "private", Initiator: "operator"}
	out, err := env.svc.handoff(context.Background(), tc, "a2", "查資料", "只查不改", "條列", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[作者帳號: BotTwo (a2)]") || !strings.Contains(out, "委派結果內容") {
		t.Fatalf("out=%q", out)
	}
	if _, err := env.svc.handoff(context.Background(), tc, "a3", "x", "", "", 0); err == nil {
		t.Fatal("disabled target must error")
	}
	if _, err := env.svc.handoff(context.Background(), tc, "nope", "x", "", "", 0); err == nil {
		t.Fatal("missing target must error")
	}
	if _, err := env.svc.handoff(context.Background(), tc, "a2", "x", "", "", maxHandoffDepth); err == nil {
		t.Fatal("depth limit must error")
	}
}

func TestProactiveReadOnlyToolsVsHeartbeat(t *testing.T) {
	env := newTestEnv(t)
	pro, _ := env.sched.Create("a1", "pro", "proactive", "檢查 bash 狀態", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *pro); err != nil {
		t.Fatal(err)
	}
	for _, name := range env.runner.lastTools {
		if name == "bash" || name == "file_write" {
			t.Fatalf("proactive must be read-only, tools=%v", env.runner.lastTools)
		}
	}
	hb, _ := env.sched.Create("a1", "hb", "heartbeat", "檢查清單", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *hb); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range env.runner.lastTools {
		if name == "bash" {
			found = true
		}
	}
	if !found {
		t.Fatalf("heartbeat should have full access tools=%v", env.runner.lastTools)
	}
}

func TestKeywordSelectTools(t *testing.T) {
	catalog := []tools.Spec{
		{Name: "bash", Desc: "run shell command"},
		{Name: "file_read", Desc: "read a file"},
		{Name: "web_search", Desc: "search the web"},
		{Name: "search_tools", Desc: "discover tools"},
	}
	names := keywordSelectTools("run a bash command", catalog, 12)
	if len(names) == 0 || names[0] != "bash" {
		t.Fatalf("names=%v", names)
	}
	names = withCoreTools(names, catalog)
	found := false
	for _, n := range names {
		if n == "search_tools" {
			found = true
		}
	}
	if !found {
		t.Fatalf("core tools missing: %v", names)
	}
	if !LooksLikeHandback("請您確認後我再繼續") || LooksLikeHandback("已完成並寄出報告") {
		t.Fatal("handback heuristic wrong")
	}
}
