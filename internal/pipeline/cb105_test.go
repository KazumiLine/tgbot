package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/tools"
)

func TestAttachmentMarkerOnlyEditIgnored(t *testing.T) {
	env := newTestEnv(t)
	insertGroupPolicy(t, env, "")
	stored := "新系統所有的名稱都需要設定為這個標識OGYB\n[圖片附件: photo_1039.jpg, 25.7 KB, mime=image/jpeg, chat_id=-5147910407, msg_id=1039]"
	m := grp(7, "皮爾卡松", stored, 1039)
	_ = env.svc.Memory.RecordWithMeta(m.AccountID, m.ChatID, m.ChatType, m.SenderID, m.SenderName, "user", stored, m.MsgID, 0, "", "", "")
	env.svc.OnEdit(edited(m, "新系統所有的名稱都需要設定為這個標識OGYB"))
	content, editedAt, _ := storedMsg(t, env, -5147910407, 1039)
	if editedAt != "" || content != stored {
		t.Fatalf("marker-only edit changed stored record: edited_at=%q content=%q", editedAt, content)
	}
	q := env.svc.queueFor("a1", -5147910407)
	q.mu.Lock()
	n := len(q.pending)
	q.mu.Unlock()
	if n != 0 {
		t.Fatalf("marker-only edit requeued the message: pending=%d", n)
	}
	if !sameTextIgnoringAttachmentMarker(stored, "新系統所有的名稱都需要設定為這個標識OGYB") {
		t.Fatal("marker strip comparison failed")
	}
	if sameTextIgnoringAttachmentMarker(stored, "改成別的") {
		t.Fatal("real edit treated as unchanged")
	}
}

func TestStaleNoopEditStillDelivers(t *testing.T) {
	env := newTestEnv(t)
	q := env.svc.queueFor("a1", -5147910407)
	q.mu.Lock()
	q.running = true
	q.activeStale = true
	q.activeStaleEditUnchanged = true
	q.pending = []core.IncomingMessage{{MsgID: 1039, Edited: true, Text: "x"}}
	q.mu.Unlock()
	if !env.svc.withholdStaleReply("a1", -5147910407) || !env.svc.staleEditWasNoop("a1", -5147910407) {
		t.Fatal("noop stale edit not recognised")
	}
	env.svc.dropNoopEditedPending("a1", -5147910407, []int{1039})
	q.mu.Lock()
	n := len(q.pending)
	q.activeStaleEditUnchanged = false
	q.mu.Unlock()
	if n != 0 {
		t.Fatalf("noop edited copy not dropped: %d", n)
	}
	if env.svc.staleEditWasNoop("a1", -5147910407) {
		t.Fatal("real edit treated as noop")
	}
}

func TestPromiseCheckSkipsPastDelegationAndPriorSuccess(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	acct, _ := env.svc.LoadAccount("a1")
	calls := 0
	old := cursorForceExecute
	cursorForceExecute = func(ctx context.Context, d *tools.Deps, tc core.ToolContext, spec tools.Spec, args json.RawMessage) (string, error) {
		calls++
		return "cursor done", nil
	}
	defer func() { cursorForceExecute = old }()

	past := "收到，OGYB 標識跟 Oriental Group 的 Logo 上一輪已經請 Cursor 改好並推到分支了（commit 476059d）。"
	text, unfulfilled, forced := env.svc.promiseCheck(context.Background(), acct, deps,
		core.ToolContext{AccountID: "a1", ChatID: -5147910407, ChatType: "group", Initiator: "operator", RunID: "r2", TriggerMsgID: 1039}, "r2", past, true, false)
	if calls != 0 || forced || unfulfilled || text != past {
		t.Fatalf("past delegation re-dispatched or rewritten: calls=%d forced=%v unfulfilled=%v text=%q", calls, forced, unfulfilled, text)
	}

	_, _ = env.st.DB().Exec("INSERT INTO agent_jobs(id,account_id,chat_id,status,final_reply,started_at,updated_at) VALUES('prev','a1',-5147910407,'done','第一次 Cursor 已完成並提交 476059d','2026-12-30T10:32:27Z','2026-12-30T10:44:47Z')")
	_, _ = env.st.DB().Exec("INSERT INTO cursor_agents(agent_id,job_id,account_id,chat_id,status,trigger_msg_id,created_at,updated_at) VALUES('bc-1','prev','a1',-5147910407,'idle',1039,'2026-12-30T10:33:04Z','2026-12-30T10:44:35Z')")
	text, _, forced = env.svc.promiseCheck(context.Background(), acct, deps,
		core.ToolContext{AccountID: "a1", ChatID: -5147910407, ChatType: "group", Initiator: "operator", RunID: "r3", TriggerMsgID: 1039}, "r3", "我準備交給 Cursor 修改。", true, false)
	if calls != 0 || forced {
		t.Fatalf("prior successful cursor_task for same trigger was dispatched again: calls=%d forced=%v", calls, forced)
	}
	if !strings.Contains(text, "476059d") {
		t.Fatalf("group did not get previous round result: %q", text)
	}
}

func TestGroupNeverGetsNotHandedNotice(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	acct, _ := env.svc.LoadAccount("a1")
	old := cursorForceExecute
	cursorForceExecute = func(ctx context.Context, d *tools.Deps, tc core.ToolContext, spec tools.Spec, args json.RawMessage) (string, error) {
		return "", context.Canceled
	}
	defer func() { cursorForceExecute = old }()
	text, unfulfilled, _ := env.svc.promiseCheck(context.Background(), acct, deps,
		core.ToolContext{AccountID: "a1", ChatID: -5147910407, ChatType: "group", Initiator: "operator", RunID: "r4", TriggerMsgID: 55}, "r4", "我準備交給 Cursor 修改。", true, false)
	if !unfulfilled || strings.Contains(text, "還沒交出去") {
		t.Fatalf("group got internal notice: %q", text)
	}
	if text != "" {
		t.Fatalf("no previous round, group should stay silent, got %q", text)
	}
}
