package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/memory"
)

func TestTimeoutFallbackSentToChatAndNotOnCancelOrRoutine(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)

	acct, _ := env.svc.LoadAccount("a1")
	profile, _ := env.svc.LoadProfile("p1")

	// 1. Interactive turn hitting DeadlineExceeded -> polite fallback sent.
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return nil, context.DeadlineExceeded
	}
	msg := core.IncomingMessage{
		AccountID: "a1", ChatID: -5147910407, ChatType: "group",
		SenderID: 7, SenderName: "op", Text: "雲頂電投手有在跑嗎", MsgID: 738, IsOperator: true,
	}
	_, err := env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
	if err == nil {
		t.Fatal("expected deadline exceeded error")
	}
	if len(eb.texts) != 1 || !strings.Contains(eb.texts[0], "逾時") {
		t.Fatalf("expected timeout fallback message in chat, got %v", eb.texts)
	}

	// 2. Interactive turn canceled -> NO timeout fallback.
	eb.texts = nil
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return nil, context.Canceled
	}
	_, _ = env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
	if len(eb.texts) != 0 {
		t.Fatalf("canceled turn should not send timeout fallback, got %v", eb.texts)
	}

	// 3. Unattended routine hitting DeadlineExceeded -> NO chat fallback.
	eb.texts = nil
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return nil, context.DeadlineExceeded
	}
	r, _ := env.sched.Create("a1", "job", "routine", "do", 7, 60)
	_ = env.svc.RunRoutine(context.Background(), *r)
	if len(eb.texts) != 0 {
		t.Fatalf("unattended routine timeout should not send fallback, got %v", eb.texts)
	}
}

func TestSelectiveConditionsRecentContextAndOperatorMention(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_selective_reply", "true")
	_ = env.st.SetSetting("decision_reply_threshold", "0.7")

	acct, _ := env.svc.LoadAccount("a1")
	opName, opUser, opRole, opTrust := "毛毛 林", "kazumi_0801", "系統管理員", "owner"
	_, err := env.svc.Memory.UpsertPerson("a1", acct.OperatorUserID, memory.PersonPatch{
		DisplayName: &opName,
		Username:    &opUser,
		Role:        &opRole,
		TrustLevel:  &opTrust,
	}, "admin_ui")
	if err != nil {
		t.Fatalf("upsert operator: %v", err)
	}

	// Insert an old message (>60s ago) and a recent message (<60s ago) plus current batch msg.
	oldAt := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)
	recentAt := time.Now().UTC().Add(-20 * time.Second).Format(time.RFC3339)
	_, _ = env.st.DB().Exec(`INSERT INTO messages(account_id,chat_id,chat_type,sender_id,sender_name,role,content,tg_msg_id,created_at,turn_state)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, "a1", -5147910407, "group", 42, "皮爾卡松", "user", "很久以前的閒聊", 700, oldAt, "silent")
	_, _ = env.st.DB().Exec(`INSERT INTO messages(account_id,chat_id,chat_type,sender_id,sender_name,role,content,tg_msg_id,created_at,turn_state)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, "a1", -5147910407, "group", 42, "皮爾卡松", "user", "[圖片]", 739, recentAt, "silent")
	_, _ = env.st.DB().Exec(`INSERT INTO messages(account_id,chat_id,chat_type,sender_id,sender_name,role,content,tg_msg_id,created_at,turn_state)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, "a1", -5147910407, "group", 42, "皮爾卡松", "user", "點數不一致", 740, recentAt, "pending")

	var gotReq decision.Request
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				gotReq = req
				return &decision.Response{
					Provider: "gemini",
					Model:    "gemini-decision-2",
					Answers: map[string]decision.Answer{
						"cond_1":          {Type: "noul", Noul: 0.95},
						"specific_person": {Type: "noul", Noul: 0.02},
					},
				}, nil
			},
		},
	}

	pol := chatPolicy{
		Found: true, Accepted: true, Selective: true,
		SelectiveConditions: "與系統異常相關時可以回覆",
	}
	msgs := []core.IncomingMessage{
		{AccountID: "a1", ChatID: -5147910407, ChatType: "group", MsgID: 740, SenderID: 42, SenderName: "皮爾卡松", Text: "點數不一致"},
		{AccountID: "a1", ChatID: -5147910407, ChatType: "group", MsgID: 741, SenderID: 42, SenderName: "皮爾卡松", Text: "@kazumi_0801"},
	}
	if !env.svc.judgeSelectiveConditions(context.Background(), acct, msgs, pol) {
		t.Fatal("expected reply")
	}
	if !strings.Contains(gotReq.State, "@kazumi_0801") || !strings.Contains(gotReq.State, "毛毛 林") {
		t.Fatalf("state missing operator identity note: %s", gotReq.State)
	}
	if !strings.Contains(gotReq.State, "【近 60 秒群組前文") || !strings.Contains(gotReq.State, "[圖片]") {
		t.Fatalf("state missing recent 60s context: %s", gotReq.State)
	}
	if strings.Contains(gotReq.State, "很久以前的閒聊") {
		t.Fatalf("state leaked >60s old message: %s", gotReq.State)
	}
	if strings.Count(gotReq.State, "點數不一致") != 1 {
		t.Fatalf("current batch msg duplicated into recent context: %s", gotReq.State)
	}
	if !strings.Contains(gotReq.Questions["specific_person"].Instructions, "@kazumi_0801") {
		t.Fatalf("specific_person question missing operator handle: %s", gotReq.Questions["specific_person"].Instructions)
	}
}
