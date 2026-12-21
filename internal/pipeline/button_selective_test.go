package pipeline

import (
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

// An inline button press in a selective=1 group must bypass judgeReply,
// skip debounce and produce a reply immediately, even when the judge
// would answer ignore.
func TestSelectiveGroupButtonClickBypassesJudgeAndRepliesImmediately(t *testing.T) {
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: "ignore"}
	env.svc.Runner = jr
	env.svc.Debounce = &DebounceConfig{Min: 5 * time.Second, Max: 5 * time.Second}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,full_access,selective,created_at)
		VALUES('cpb','a1',-5147910407,'group',1,0,1,?)`, store.Now())

	click := core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group",
		SenderID: 7, SenderName: "毛毛 林", Text: "[按鈕選擇] 先不要清空", IsButtonCallback: true, At: time.Now()}
	start := time.Now()
	env.svc.OnButtonClick(click)

	deadline := time.Now().Add(2 * time.Second)
	for {
		runs, _ := jr.counts()
		if runs >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	runs, gens := jr.counts()
	if runs != 1 || gens != 0 {
		t.Fatalf("button click in selective group: runs=%d gens=%d, want runs=1 gens=0 (no judge)", runs, gens)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("button click waited for debounce: %v", d)
	}
	// A reply was sent to the chat.
	deadline = time.Now().Add(2 * time.Second)
	for {
		var n int
		_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_id=-5147910407 AND role='assistant'`).Scan(&n)
		if n >= 1 || time.Now().After(deadline) {
			if n < 1 {
				t.Fatal("no assistant reply recorded for button click")
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The click counts as directly addressing the bot (reply target / steering).
	if !env.svc.addressesBot(click) || !env.svc.isDirectlyAddressed("a1", click.ChatID, []core.IncomingMessage{click}) {
		t.Fatal("button click must count as directly addressing the bot")
	}
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}
	q := &chatQueue{running: true, steerable: true, activeSender: 42}
	if !env.svc.steeringAllowed(q, pol, click) {
		t.Fatal("button click from another member must pass selective mid-turn steering")
	}
	if got := env.svc.pickTurnTarget([]core.IncomingMessage{
		{AccountID: "a1", ChatID: -5147910407, ChatType: "group", SenderID: 42, Text: "閒聊", MsgID: 9},
		click,
	}); got.Text != click.Text {
		t.Fatalf("turn target = %q, want button click", got.Text)
	}
}

// Legacy path: a click recorded without the flag (text prefix only) is
// still treated as addressed.
func TestButtonClickPrefixCountsAsAddressed(t *testing.T) {
	env := newTestEnv(t)
	m := core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group", SenderID: 7, Text: "[按鈕選擇] 開始清空用戶"}
	if !env.svc.isDirectlyAddressed("a1", m.ChatID, []core.IncomingMessage{m}) {
		t.Fatal("[按鈕選擇] prefix should bypass selective judge")
	}
}
