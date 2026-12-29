package pipeline

import (
	"context"
	"strings"
	"encoding/json"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/jobs"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

func TestDelegationIntent(t *testing.T) {
	cases := []struct {
		user, prev            string
		immediate, candidate bool
	}{
		{"你給cursor修 讓他看看", "", true, true},
		{"好", "修法很清楚……我準備把這段交給 Cursor 修改。", true, true},
		{"@bot 好", "建議修正 ReleaseCageClosed", true, true},
		{"好", "今天天氣不錯", false, false},
		{"幫我修復申請卡住的問題", "", false, true},
		{"為什麼申請不了", "", false, false},
	}
	for _, c := range cases {
		im, ca := delegationIntent(c.user, c.prev)
		if im != c.immediate || ca != c.candidate {
			t.Errorf("%q / %q: got immediate=%v candidate=%v", c.user, c.prev, im, ca)
		}
	}
}

func insertCarryJob(t *testing.T, st *store.Store, id string, chat int64, prompt, reply, status, started string) {
	t.Helper()
	_, err := st.DB().Exec(`INSERT INTO agent_jobs(id,account_id,chat_id,user_prompt,status,final_reply,started_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		id, "a1", chat, prompt, status, reply, started, started)
	if err != nil {
		t.Fatal(err)
	}
}

func TestPreviousJobFindingsCarriedIntoFollowUp(t *testing.T) {
	env := newTestEnv(t)
	insertCarryJob(t, env.st, "prev1", 7, "你給cursor修", "原因是 ReleaseCageClosed 只清掉已出碼的申請，我準備交給 Cursor 修改。", "done", "2026-12-29T07:09:08Z")
	_, _ = env.st.DB().Exec(`INSERT INTO agent_job_steps(job_id,seq,iteration,kind,tool_name,summary,created_at) VALUES
		('prev1',1,3,'tool_start','bash','{"command":"grep -rn ReleaseCageClosed internal/game/traditional_cage.go"}','x'),
		('prev1',2,3,'tool_end','bash','internal/game/traditional_cage.go:88 only releases issued requests; password=hunter2secret','x'),
		('prev1',3,4,'tool_start','vault_get','{"name":"db"}','x'),
		('prev1',4,4,'tool_end','vault_get','VAULT_PLAINTEXT_VALUE','x')`)
	var got string
	var dg *agent.DelegateGuard
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		for _, m := range history {
			if strings.Contains(m.Content, "上一輪任務的調查紀錄") {
				got = m.Content
			}
		}
		return &agent.Result{Text: "收到"}, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("好")
	msg.MsgID = 9
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err != nil {
		t.Fatal(err)
	}
	_ = dg
	if got == "" {
		t.Fatal("previous job findings not carried into history")
	}
	for _, want := range []string{"ReleaseCageClosed 只清掉已出碼", "internal/game/traditional_cage.go", "cursor_task 沒有呼叫"} {
		if !strings.Contains(got, want) {
			t.Errorf("findings missing %q: %s", want, got)
		}
	}
	for _, bad := range []string{"hunter2secret", "VAULT_PLAINTEXT_VALUE"} {
		if strings.Contains(got, bad) {
			t.Errorf("findings leaked %q", bad)
		}
	}
	if len([]rune(got)) > carryMaxRunes+1 {
		t.Errorf("findings not bounded: %d", len([]rune(got)))
	}
}

func TestPromiseCheckRewritesWhenCursorNeverRan(t *testing.T) {
	env := newTestEnv(t)
	hub := jobs.New(env.st)
	env.svc.Jobs = hub
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "我準備把這段交給 Cursor 修改。", ToolCalls: 5, StopReason: "step_limit"}, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("你給cursor修")
	msg.MsgID = 11
	spy := &editSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true},
		runOptions{initiator: "operator", sessionMode: SessionModePlanExecute}); err != nil {
		t.Fatal(err)
	}
	var status, reply string
	if err := env.st.DB().QueryRow(`SELECT status, final_reply FROM agent_jobs ORDER BY started_at DESC LIMIT 1`).Scan(&status, &reply); err != nil {
		t.Fatal(err)
	}
	if status != "incomplete" {
		t.Errorf("job status = %q, want incomplete", status)
	}
	if !strings.Contains(reply, "還沒交出去") {
		t.Errorf("reply not rewritten: %q", reply)
	}
	t.Logf("status=%s reply=%q", status, reply)
	spy.mu.Lock()
	defer spy.mu.Unlock()
	t.Logf("sends=%+v edits=%+v", spy.sends, spy.edits)
	for _, e := range spy.edits {
		if e.text == progressDoneText {
			t.Errorf("progress edited to 弄好了 on a cutoff")
		}
	}
	for _, s := range spy.sends {
		if strings.Contains(s.text, "準備把這段交給 Cursor") {
			t.Errorf("chat got unfulfilled promise: %q", s.text)
		}
	}
}

func TestPromiseCheckForcesDelegationWhenCursorRuns(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	acct, _ := env.svc.LoadAccount("a1")
	old := cursorForceExecute
	cursorForceExecute = func(ctx context.Context, d *tools.Deps, tc core.ToolContext, spec tools.Spec, args json.RawMessage) (string, error) {
		d.NoteCursorOutcomeForTest(tc.RunID, "修好了", "")
		return "cursor done", nil
	}
	defer func() { cursorForceExecute = old }()
	env.runner.genFunc = func(system, user string) (string, error) { return "Cursor 修好了。", nil }
	text, unfulfilled, forced := env.svc.promiseCheck(context.Background(), acct, deps,
		core.ToolContext{AccountID: "a1", ChatID: 7, Initiator: "operator", RunID: "r1"}, "r1", "我準備交給 Cursor 修改。", true, false)
	if !forced || unfulfilled {
		t.Fatalf("forced=%v unfulfilled=%v text=%q", forced, unfulfilled, text)
	}
	if !deps.HasCursorOutcome("r1") {
		t.Fatal("forced delegation did not record a cursor outcome")
	}
}

func TestNoDoneProgressOnCutoff(t *testing.T) {
	p := &progressForwarder{}
	p.markNotDone()
	if !p.notDone {
		t.Fatal("notDone not set")
	}
}

func TestCursorHandoffRulesDelegateFast(t *testing.T) {
	for _, want := range []string{"第一輪就呼叫 cursor_task", "最多用 code_lookup 或讀檔查 2～3 輪", "不必先呼叫 submit_plan", "本條優先於「自主排查」"} {
		if !strings.Contains(CursorHandoffRules, want) {
			t.Errorf("CursorHandoffRules missing %q", want)
		}
	}
	if !strings.Contains(AutonomyRules, "優先於本段自己一路追根因") {
		t.Error("AutonomyRules missing precedence sentence")
	}
}
