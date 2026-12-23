package pipeline

import (
	"context"
	"sync"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

func insertAsk(t *testing.T, env *testEnv, id string, chatID int64, msgID int, expires string) {
	t.Helper()
	_, err := env.st.DB().Exec(`INSERT INTO approvals(id,kind,ref_id,payload,status,created_at,expires_at,chat_id,tg_msg_id)
		VALUES(?,'ask_person','a1','要用哪個帳號登入？','pending',?,?,?,?)`, id, store.Now(), expires, chatID, msgID)
	if err != nil {
		t.Fatal(err)
	}
}

func askRow(env *testEnv, id string) (string, string) {
	var st, ans string
	_ = env.st.DB().QueryRow(`SELECT status,answer FROM approvals WHERE id=?`, id).Scan(&st, &ans)
	return st, ans
}

func opDM(text string, mid, replyTo int) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, SenderName: "op",
		Text: text, MsgID: mid, ReplyToID: replyTo, IsOperator: true, At: time.Now()}
}

func runsOf(env *testEnv) int {
	env.runner.mu.Lock()
	defer env.runner.mu.Unlock()
	return env.runner.runCalls
}

func future() string { return time.Now().UTC().Add(5 * time.Minute).Format(time.RFC3339) }

func TestAskPersonReplyToResolvesImmediatelyWithoutTurn(t *testing.T) {
	env := newTestEnv(t)
	fb := &fakeBridge{}
	useBridge(env, fb)
	env.svc.Debounce = &DebounceConfig{Min: 10 * time.Second, Max: 10 * time.Second}
	insertAsk(t, env, "q1", 7, 900, future())
	insertAsk(t, env, "q2", 7, 901, future()) // second pending: DM auto-match must not apply

	env.svc.OnMessage(opDM("用 Google 登入", 950, 901))
	if st, ans := askRow(env, "q2"); st != "approved" || ans != "用 Google 登入" {
		t.Fatalf("reply-to match: status=%q answer=%q", st, ans)
	}
	if st, _ := askRow(env, "q1"); st != "pending" {
		t.Fatalf("other question changed: %q", st)
	}
	time.Sleep(200 * time.Millisecond)
	if n := runsOf(env); n != 0 {
		t.Fatalf("answer triggered a duplicate agent turn: runs=%d", n)
	}
}

func TestAskPersonSinglePendingDMAutoMatchAndDecline(t *testing.T) {
	env := newTestEnv(t)
	useBridge(env, &fakeBridge{})
	env.svc.Debounce = &DebounceConfig{Min: 10 * time.Second, Max: 10 * time.Second}
	insertAsk(t, env, "q1", 7, 900, future())
	env.svc.OnMessage(opDM("user@example.com", 951, 0))
	if st, ans := askRow(env, "q1"); st != "approved" || ans != "user@example.com" {
		t.Fatalf("single pending auto-match: status=%q answer=%q", st, ans)
	}

	insertAsk(t, env, "q2", 7, 902, future())
	env.svc.OnMessage(opDM("先不要", 952, 0))
	if st, ans := askRow(env, "q2"); st != "rejected" || ans != "" {
		t.Fatalf("decline keyword: status=%q answer=%q", st, ans)
	}

	// A longer sentence containing a decline word is an answer, not a decline.
	insertAsk(t, env, "q3", 7, 903, future())
	env.svc.OnMessage(opDM("先不要用 Google，改用 Email", 953, 0))
	if st, ans := askRow(env, "q3"); st != "approved" || ans != "先不要用 Google，改用 Email" {
		t.Fatalf("sentence with decline word: status=%q answer=%q", st, ans)
	}
	time.Sleep(200 * time.Millisecond)
	if n := runsOf(env); n != 0 {
		t.Fatalf("answers triggered duplicate agent turns: runs=%d", n)
	}
}

func TestAskPersonNoMatchFallsThrough(t *testing.T) {
	env := newTestEnv(t)
	useBridge(env, &fakeBridge{})
	// Two pending: plain DM text is ambiguous and must not be consumed.
	insertAsk(t, env, "q1", 7, 900, future())
	insertAsk(t, env, "q2", 7, 901, future())
	if env.svc.matchAskReply(opDM("隨便", 960, 0)) {
		t.Fatal("ambiguous DM text must not match")
	}
	// Expired single pending is not matched.
	_, _ = env.st.DB().Exec(`UPDATE approvals SET status='expired'`)
	insertAsk(t, env, "q3", 7, 902, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
	if env.svc.matchAskReply(opDM("hello", 961, 0)) {
		t.Fatal("expired question must not match")
	}
	// Reply to an unrelated message is not consumed.
	_, _ = env.st.DB().Exec(`UPDATE approvals SET status='expired'`)
	insertAsk(t, env, "q4", 7, 903, future())
	if env.svc.matchAskReply(opDM("回覆別則", 962, 555)) {
		t.Fatal("reply to unrelated message must not match")
	}
}

func TestAskPersonLegacyCommandsStillWork(t *testing.T) {
	env := newTestEnv(t)
	useBridge(env, &fakeBridge{})
	insertAsk(t, env, "q1", 7, 900, future())
	env.svc.OnMessage(opDM("answer q1 選 A", 970, 0))
	if st, ans := askRow(env, "q1"); st != "answered" || ans != "選 A" {
		t.Fatalf("legacy answer: status=%q answer=%q", st, ans)
	}
	insertAsk(t, env, "q2", 7, 901, future())
	env.svc.OnMessage(opDM("deny q2", 971, 0))
	if st, _ := askRow(env, "q2"); st != "rejected" {
		t.Fatalf("legacy deny: status=%q", st)
	}
}

func TestAskPersonButtonResolvesPendingWithoutTurn(t *testing.T) {
	env := newTestEnv(t)
	useBridge(env, &fakeBridge{})
	insertAsk(t, env, "qb", 7, 910, future())
	env.svc.OnButtonClick(core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7,
		Text: "[按鈕選擇] " + AskPersonButtonPrefix + "qb:用 Email 註冊", IsButtonCallback: true, At: time.Now()})
	if st, ans := askRow(env, "qb"); st != "approved" || ans != "用 Email 註冊" {
		t.Fatalf("button answer: status=%q answer=%q", st, ans)
	}
	// Decline option.
	insertAsk(t, env, "qc", 7, 911, future())
	env.svc.OnButtonClick(core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7,
		Text: "[按鈕選擇] " + AskPersonButtonPrefix + "qc:先取消", IsButtonCallback: true, At: time.Now()})
	if st, _ := askRow(env, "qc"); st != "rejected" {
		t.Fatalf("button decline: status=%q", st)
	}
	time.Sleep(200 * time.Millisecond)
	if n := runsOf(env); n != 0 {
		t.Fatalf("button answers triggered duplicate turns: runs=%d", n)
	}
	// Already answered: falls back to a normal button message (tag stripped).
	got := stripAskButtonTag(core.IncomingMessage{Text: "[按鈕選擇] " + AskPersonButtonPrefix + "qb:用 Email 註冊"})
	if got.Text != "[按鈕選擇] 用 Email 註冊" {
		t.Fatalf("strip tag = %q", got.Text)
	}
	if env.svc.matchAskButton(core.IncomingMessage{AccountID: "a1", ChatID: 7, Text: "[按鈕選擇] " + AskPersonButtonPrefix + "qb:x", IsButtonCallback: true}) {
		t.Fatal("answered approval must not be consumed again")
	}
}

type askBridgeSpy struct {
	fakeBridge
	smu   sync.Mutex
	texts []string
}

func (b *askBridgeSpy) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.smu.Lock()
	b.texts = append(b.texts, text)
	n := 800 + len(b.texts)
	b.smu.Unlock()
	return n, nil
}

func TestAskPersonToolSendsNaturalQuestionAndStoresMessageID(t *testing.T) {
	env := newTestEnv(t)
	spy := &askBridgeSpy{}
	useBridge(env, spy)
	chatID, msgID, err := env.svc.SendOperatorQuestion(context.Background(), "a1", "qx", "要用哪個帳號登入？", nil)
	if err != nil || chatID != 7 || msgID == 0 {
		t.Fatalf("send = (%d,%d,%v)", chatID, msgID, err)
	}
	// Options without helper bot: plain question + bullet list, no ids.
	_, _, _ = env.svc.SendOperatorQuestion(context.Background(), "a1", "qy", "要怎麼登入？", []string{"用 Google 登入", "用 Email 註冊", "先取消"})
	spy.smu.Lock()
	defer spy.smu.Unlock()
	if len(spy.texts) != 2 || spy.texts[0] != "要用哪個帳號登入？" {
		t.Fatalf("sent texts = %q", spy.texts)
	}
	if spy.texts[1] != "要怎麼登入？\n• 用 Google 登入\n• 用 Email 註冊\n• 先取消" {
		t.Fatalf("fallback options text = %q", spy.texts[1])
	}
	for _, tx := range spy.texts {
		if contains(tx, "id=") || contains(tx, "answer ") || contains(tx, "❓") {
			t.Fatalf("boilerplate leaked: %q", tx)
		}
	}
}
