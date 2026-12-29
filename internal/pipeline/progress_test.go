package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

type sentRec struct {
	chatID  int64
	msgID   int
	text    string
	replyTo int
}

type editRec struct {
	chatID int64
	msgID  int
	text   string
}

type editSpyBridge struct {
	fakeBridge
	mu      sync.Mutex
	sends   []sentRec
	edits   []editRec
	editErr func(call int, msgID int, text string) error
}

func (b *editSpyBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := 100 + len(b.sends) + 1
	b.sends = append(b.sends, sentRec{chatID: chatID, msgID: id, text: text, replyTo: replyTo})
	return id, nil
}

func (b *editSpyBridge) EditText(ctx context.Context, chatID int64, msgID int, text string) error {
	b.mu.Lock()
	call := len(b.edits) + 1
	errFn := b.editErr
	b.edits = append(b.edits, editRec{chatID: chatID, msgID: msgID, text: text})
	b.mu.Unlock()
	if errFn != nil {
		return errFn(call, msgID, text)
	}
	return nil
}

type hookCaptureRunner struct {
	run func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error)
}

func (r *hookCaptureRunner) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, toolList []agent.Tool, maxIterations int) (*agent.Result, error) {
	return r.run(ctx, history, toolList)
}

func (r *hookCaptureRunner) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	return "{}", nil
}

func TestProgressForwarderThrottle(t *testing.T) {
	now := time.Now()
	p := &progressForwarder{now: func() time.Time { return now }}
	if !p.accept("我幫你看一下 log 跟桌台狀態") {
		t.Fatal("opening ack should be sent immediately")
	}
	if p.accept("查服務狀態中") {
		t.Fatal("update too soon should be throttled")
	}
	now = now.Add(progressMinGap)
	if p.accept("我幫你看一下 log 跟桌台狀態") {
		t.Fatal("duplicate should be dropped")
	}
	for i := 1; i <= progressMaxUpdates; i++ {
		now = now.Add(progressMinGap)
		if !p.accept(fmt.Sprintf("進度 %d", i)) {
			t.Fatalf("update %d should be accepted", i)
		}
	}
	now = now.Add(progressMinGap)
	if p.accept("超過上限的進度") {
		t.Fatalf("more than %d updates should be dropped", progressMaxUpdates)
	}
	for _, bad := range []string{"", "[NO_REPLY]", "<system-reminder>x</system-reminder>", "HEARTBEAT_OK"} {
		q := &progressForwarder{now: time.Now}
		if q.accept(bad) {
			t.Fatalf("internal text %q should be dropped", bad)
		}
	}
	if !p.alreadySent("我幫你看一下 log 跟桌台狀態") || p.alreadySent("根因是 X") {
		t.Fatal("alreadySent mismatch")
	}
}

func TestProgressEditLifecycleAndHistory(t *testing.T) {
	cases := []struct {
		name        string
		chatType    string
		chatID      int64
		replyToID   int
		wantReplyTo int
	}{
		{"group_replies_to_user_msg", "supergroup", -1001234, 0, 55},
		{"private_no_reply_anchor", "private", 1001, 0, 0},
		{"private_with_reply_anchor", "private", 1001, 40, 55},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			spy := &editSpyBridge{}
			env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
			if tc.chatType != "private" {
				_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,chat_type,mode) VALUES(?,?,?,?)`,
					"a1", tc.chatID, tc.chatType, "full")
			}
			acct, _ := env.svc.LoadAccount("a1")
			msg := core.IncomingMessage{
				AccountID: "a1", ChatID: tc.chatID, ChatType: tc.chatType,
				SenderID: 1001, SenderName: "op", Text: "為什麼服務斷線？幫我查一下",
				MsgID: 55, ReplyToID: tc.replyToID, IsOperator: true,
			}
			rt := 0
			if msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned {
				rt = msg.MsgID
			}
			now := time.Now()
			pf := &progressForwarder{s: env.svc, acct: acct, msg: msg, replyTo: rt, now: func() time.Time { return now }}

			// 1. First progress line sends ONE message with expected replyTo.
			pf.onText(context.Background(), "我幫你看一下 log 跟服務狀態")
			if len(spy.sends) != 1 || spy.sends[0].replyTo != tc.wantReplyTo {
				t.Fatalf("sends=%+v, want 1 send with replyTo=%d", spy.sends, tc.wantReplyTo)
			}
			if len(spy.edits) != 0 {
				t.Fatalf("expected 0 edits after opening send, got %+v", spy.edits)
			}
			progressMsgID := spy.sends[0].msgID

			// 2. Second progress line edits the SAME message rather than re-sending.
			now = now.Add(progressMinGap + time.Second)
			pf.onText(context.Background(), "進度 2/2：查 watchdog 狀態")
			if len(spy.sends) != 1 {
				t.Fatalf("second progress must edit, not send new message; sends=%+v", spy.sends)
			}
			if len(spy.edits) != 1 || spy.edits[0].msgID != progressMsgID || spy.edits[0].text != "進度 2/2：查 watchdog 狀態" {
				t.Fatalf("unexpected progress edit: %+v", spy.edits)
			}

			// 3. Final reply marks the progress message complete and sends the final result as a NEW message.
			finalText := "剛才是 watchdog 觸發重啟，現在恢復了。"
			sentID := pf.deliverFinal(context.Background(), finalText, false)
			if sentID == progressMsgID || sentID == 0 {
				t.Fatalf("deliverFinal should send a NEW message (not %d), got %d", progressMsgID, sentID)
			}
			if len(spy.sends) != 2 || spy.sends[1].text != finalText {
				t.Fatalf("expected 2 sends (progress + new final message), got %+v", spy.sends)
			}
			if len(spy.edits) != 2 || spy.edits[1].msgID != progressMsgID || !strings.Contains(spy.edits[1].text, "完成") {
				t.Fatalf("unexpected progress completion edit: %+v", spy.edits)
			}

			// 4. Intermediate progress lines were NOT recorded in memory.
			entries, err := env.svc.Memory.After("a1", tc.chatID, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Role == "assistant" {
					t.Fatalf("intermediate progress should not pollute memory: %+v", e)
				}
			}
		})
	}
}

func TestProgressFinalEditFailureFallsBackToSend(t *testing.T) {
	env := newTestEnv(t)
	spy := &editSpyBridge{
		editErr: func(call int, msgID int, text string) error {
			return errors.New("MESSAGE_ID_INVALID")
		},
	}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, toolList []agent.Tool) (*agent.Result, error) {
			h := agent.RunHooksFromContext(ctx)
			if h != nil && h.OnProgressText != nil {
				h.OnProgressText(ctx, "我幫你看一下 log")
			}
			return &agent.Result{Text: "查完了，服務正常。", ToolCalls: 1}, nil
		},
	}
	msg := core.IncomingMessage{
		AccountID: "a1", ChatID: 1001, ChatType: "private",
		SenderID: 1001, SenderName: "op", Text: "幫我看一下", MsgID: 77, IsOperator: true,
	}
	acct, _ := env.svc.LoadAccount("a1")
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err != nil {
		t.Fatal(err)
	}

	// 1 send for opening progress + 1 failed edit + 1 fallback send for final reply.
	if len(spy.sends) != 2 {
		t.Fatalf("expected 2 sends (progress + fallback final), got %+v", spy.sends)
	}
	if spy.sends[0].text != "我幫你看一下 log" || spy.sends[1].text != "查完了，服務正常。" {
		t.Fatalf("unexpected sends: %+v", spy.sends)
	}
	if len(spy.edits) != 1 {
		t.Fatalf("expected 1 attempted edit, got %+v", spy.edits)
	}
	// History must contain ONLY the final assistant reply, not the progress line.
	entries, _ := env.svc.Memory.After("a1", 1001, 0)
	var assistantMsgs []string
	for _, e := range entries {
		if e.Role == "assistant" {
			assistantMsgs = append(assistantMsgs, e.Content)
		}
	}
	if len(assistantMsgs) != 1 || assistantMsgs[0] != "查完了，服務正常。" {
		t.Fatalf("expected 1 assistant history entry with final reply, got %v", assistantMsgs)
	}
}

func TestPipelineEndToEndProgressEditAndPlanExecWiring(t *testing.T) {
	env := newTestEnv(t)
	spy := &editSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	var capturedPlan *agent.PlanExecConfig
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, toolList []agent.Tool) (*agent.Result, error) {
			h := agent.RunHooksFromContext(ctx)
			if h != nil {
				capturedPlan = h.PlanExec
				if h.OnProgressText != nil {
					h.OnProgressText(ctx, "我先幫你看一下")
				}
			}
			return &agent.Result{Text: "已查完，是設定問題。", ToolCalls: 2}, nil
		},
	}
	msg := core.IncomingMessage{
		AccountID: "a1", ChatID: 1001, ChatType: "private",
		SenderID: 1001, SenderName: "op", Text: "為什麼剛剛結算失敗？幫我查一下 log 跟資料庫",
		MsgID: 88, IsOperator: true,
	}
	acct, _ := env.svc.LoadAccount("a1")
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err != nil {
		t.Fatal(err)
	}

	if capturedPlan == nil || !capturedPlan.Enabled {
		t.Fatalf("expected PlanExec to be enabled in pipeline RunHooks, got %+v", capturedPlan)
	}
	if capturedPlan.UserQuery != msg.Text {
		t.Fatalf("PlanExec.UserQuery = %q, want %q", capturedPlan.UserQuery, msg.Text)
	}
	// 1 SendText (progress) + 1 EditText (marked complete) + 1 SendText (NEW final reply).
	if len(spy.sends) != 2 || len(spy.edits) != 1 {
		t.Fatalf("expected 2 sends + 1 edit, got sends=%+v edits=%+v", spy.sends, spy.edits)
	}
	if spy.edits[0].msgID != spy.sends[0].msgID || !strings.Contains(spy.edits[0].text, "完成") {
		t.Fatalf("progress completion edit mismatch: %+v", spy.edits[0])
	}
	if spy.sends[1].text != "已查完，是設定問題。" {
		t.Fatalf("final new message mismatch: %+v", spy.sends[1])
	}
	// Memory has only the final reply as assistant message.
	entries, _ := env.svc.Memory.After("a1", 1001, 0)
	var assistantMsgs []string
	for _, e := range entries {
		if e.Role == "assistant" {
			assistantMsgs = append(assistantMsgs, e.Content)
		}
	}
	if len(assistantMsgs) != 1 || assistantMsgs[0] != "已查完，是設定問題。" {
		t.Fatalf("assistant history = %v, want [已查完，是設定問題。]", assistantMsgs)
	}
}

func TestAutonomyRulesInInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	inst := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{}, true)
	for _, want := range []string{"查到底、直接解決", "先驗證再開口", "短問題與長任務"} {
		if !strings.Contains(inst, want) {
			t.Fatalf("instruction missing %q", want)
		}
	}
}
