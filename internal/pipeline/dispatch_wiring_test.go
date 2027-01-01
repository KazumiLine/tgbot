package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/tools"
)

// Cross-partition wiring tests: interfaces the dispatch core added
// (PreIterCheck, MissingSelectedIDs/reply chain, patrol reserve,
// digest claim inputs, quiet/active report context, foreground
// slimming) are actually exercised by the pipeline paths.

// M2 前台瘦身：restricted foreground instruction drops the autonomy
// procedure + rule-scope format clauses; measure the estimate.
func TestWiringForegroundInstructionSlim(t *testing.T) {
	fr := &steeringFakeRunner{}
	svc, _ := setupDispatchSvc(t, fr)
	acct, err := svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	avail := toolAvailability{}
	for _, name := range foregroundToolAllowlist() {
		avail[name] = true
	}
	if !avail["task_resume"] {
		t.Fatal("foreground allowlist missing task_resume")
	}
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100, IsOperator: true}
	full := svc.buildInstructionForTools(acct, msg, chatPolicy{Found: true}, true, avail)
	slim := svc.buildInstructionForeground(acct, msg, chatPolicy{Found: true}, true, avail) +
		"\n\n" + foregroundDispatchRules
	for _, absent := range []string{"【自主排查與回覆節奏】", "[規則scope]"} {
		if strings.Contains(slim, absent) {
			t.Errorf("foreground instruction still carries %q", absent)
		}
	}
	if !strings.Contains(slim, "前台調度模式") || !strings.Contains(slim, "不能擴大權限") {
		t.Error("foreground instruction lost dispatch rules / guard preamble")
	}
	// Tool schema estimate for the foreground set (benchadapter口徑）.
	schemaEst := 0
	for _, spec := range tools.Catalog() {
		if avail[spec.Name] {
			schemaEst += EstimateTokens(spec.Name + spec.Desc + spec.Schema)
		}
	}
	t.Logf("foreground instruction est=%d tokens (full restricted=%d), foreground tool schema est=%d, instruction+schema=%d",
		EstimateTokens(slim), EstimateTokens(full), schemaEst, EstimateTokens(slim)+schemaEst)
	if EstimateTokens(slim) >= EstimateTokens(full) {
		t.Errorf("foreground instruction not slimmer: %d >= %d", EstimateTokens(slim), EstimateTokens(full))
	}
}

// M3: selected ids outside Recent(30) are fetched by id; the origin
// reply chain rides into the pack.
func TestWiringContextPackSelectedMissingAndReplyChain(t *testing.T) {
	fr := &steeringFakeRunner{}
	svc, _ := setupDispatchSvc(t, fr)
	rec := func(content string, tgID, replyTo int) {
		if err := svc.Memory.RecordWithMeta("a1", 100, "private", 100, "Boss", "user",
			content, tgID, replyTo, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	rec("選中的舊關鍵訊息 SELECTED_OLD", 90011, 0)
	rec("回覆鏈根訊息 CHAIN_ROOT", 90012, 0)
	rec("回覆鏈中間訊息 CHAIN_MID", 90013, 90012)
	rec("派工原訊息 ORIGIN_MSG", 90014, 90013)
	for i := 0; i < 35; i++ {
		rec(fmt.Sprintf("填充訊息 %d", i), 100+i, 0)
	}
	task := &dispatch.Task{
		ID: "sub_wiring", AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", Kind: dispatch.KindSubagent,
		Brief: dispatch.Brief{
			Goal: "研究", DoneCriteria: "d", OutputFormat: "摘要",
			SelectedMessageIDs: []int64{90011}, OriginMsgID: 90014,
		},
	}
	tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100, Initiator: "operator"}
	pack := svc.assembleContextPack(context.Background(), task, tc)
	if pack == nil {
		t.Fatal("nil pack")
	}
	for _, want := range []string{"SELECTED_OLD", "CHAIN_ROOT", "CHAIN_MID"} {
		if !strings.Contains(pack.Text, want) {
			t.Errorf("pack missing %s\n%s", want, pack.Text)
		}
	}
	if len(pack.MissingSelectedIDs) != 0 {
		t.Errorf("missing selected ids after by-id fetch: %v", pack.MissingSelectedIDs)
	}
}

// M17/M21: quiet 0,0 disables; ActiveChatID is the freshest chat.
func TestWiringReportContextQuietAndActive(t *testing.T) {
	fr := &steeringFakeRunner{}
	svc, _ := setupDispatchSvc(t, fr)
	_ = svc.Store.SetSetting("dispatch_quiet_start", "0")
	_ = svc.Store.SetSetting("dispatch_quiet_end", "0")
	if err := svc.Memory.Record("a1", 200, "private", 100, "Boss", "user", "在這邊聊", 0); err != nil {
		t.Fatal(err)
	}
	task := &dispatch.Task{AccountID: "a1", ChatID: 100, ChatType: "group", Status: dispatch.StatusDone}
	ctx := svc.reportContextFor(task)
	if !ctx.QuietDisabled {
		t.Errorf("quiet 0,0 must disable quiet hours: %+v", ctx)
	}
	if ctx.ActiveChatID != 200 {
		t.Errorf("ActiveChatID=%d want 200", ctx.ActiveChatID)
	}
	if dec := dispatch.DecideReport(task, ctx); dec.Action != dispatch.ReportDefer {
		t.Errorf("group result while active elsewhere: %+v want defer", dec)
	}
}

// M13: PreIterCheck gates before the second model iteration spends.
func TestWiringPreIterBudgetPauses(t *testing.T) {
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if !strings.Contains(historyText(history), "任務簡報") {
			return &agent.Result{Text: "relayed"}, nil
		}
		hooks := agent.RunHooksFromContext(ctx)
		if hooks == nil || hooks.OnModelStart == nil || hooks.OnModelEnd == nil {
			return &agent.Result{Text: "no hooks"}, nil
		}
		hooks.OnModelStart(ctx, 1, 1)
		hooks.OnModelEnd(ctx, 1, 1, "partial", nil, 10, 5)
		hooks.OnModelStart(ctx, 2, 2) // iter_budget=1: must cancel here
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &agent.Result{Text: "should not reach"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "迭代預算", DoneCriteria: "d", OutputFormat: "摘要", IterBudget: 1,
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	task := waitStatus(t, svc, id, dispatch.StatusPaused, 10*time.Second)
	svc.WaitSubagents()
	if task.IterUsed != 1 {
		t.Errorf("iter_used=%d want 1 (second iter never counted/spent)", task.IterUsed)
	}
	if task.TokenUsed != 15 {
		t.Errorf("token_used=%d want 15", task.TokenUsed)
	}
}

// M6/M7: guard failure releases the patrol reservation — the slot
// and unified cap are not consumed, a later pass still dispatches.
func TestWiringPatrolGuardFailureReleasesSlot(t *testing.T) {
	svc, _, _ := phase3Svc(t, "全部正常")
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")
	_ = svc.Store.SetSetting("dispatch_digest_last:a1",
		time.Now().In(svc.reportLocation()).Format("2006-01-02"))
	if _, err := svc.watchManageTool(context.Background(), operatorTC(), "add", "", "服務健康", "檢查服務", 1, true); err != nil {
		t.Fatal(err)
	}
	_ = svc.Store.SetSetting("dispatch_patrol_token_budget", "999999") // > per-task cap: guard refuses
	if res := svc.proactivePass(time.Now()); res.PatrolsDispatched != 0 {
		t.Fatalf("patrol dispatched despite guard refusal: %+v", res)
	}
	_ = svc.Store.SetSetting("dispatch_patrol_token_budget", "20000")
	if res := svc.proactivePass(time.Now()); res.PatrolsDispatched != 1 {
		t.Fatalf("patrol slot consumed by guard failure: %+v", res)
	}
	svc.WaitDispatchTasks()
}

// L6: digest input carries conflict-proposal count and excludes
// already-reported (delivered) tasks.
func TestWiringDigestInputConflictAndAlreadyReported(t *testing.T) {
	svc, _, _ := phase3Svc(t, "ok")
	if _, err := svc.Memory.AddApproved("a1", "global", 0, "報價幣別一律用 TWD", "operator:100"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Memory.Propose("a1", "global", 100, "報價幣別一律用 TWD 結算", "subagent:sub_x:100:Boss"); err != nil {
		t.Fatal(err)
	}
	done := mkDoneTask(t, svc, "已報任務XYZ", "XYZ 結論", nil)
	svc.dispatchRegistry().MarkDelivered(done.ID)
	input := svc.digestInput("a1", dispatch.ProactiveDate(time.Now()), time.Now())
	if input.ConflictProposals < 1 {
		t.Errorf("ConflictProposals=%d want >=1", input.ConflictProposals)
	}
	if !input.AlreadyReportedIDs[done.ID] {
		t.Errorf("AlreadyReportedIDs missing delivered task %s", done.ID)
	}
	if text := dispatch.BuildDigest(input); strings.Contains(text, "已報任務XYZ") {
		t.Errorf("digest repeats already-reported task:\n%s", text)
	} else if !strings.Contains(text, "衝突待審") {
		t.Errorf("digest missing conflict line:\n%s", text)
	}
}
