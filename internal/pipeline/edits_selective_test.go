package pipeline

import (
	"strings"
	"testing"
	"time"

	"tgagent/internal/core"
)

func storedMsg(t *testing.T, env *testEnv, chat int64, mid int) (content, editedAt, state string) {
	t.Helper()
	err := env.st.DB().QueryRow(`SELECT content, edited_at, turn_state FROM messages
		WHERE account_id='a1' AND chat_id=? AND tg_msg_id=? AND role='user' ORDER BY id DESC LIMIT 1`, chat, mid).
		Scan(&content, &editedAt, &state)
	if err != nil {
		t.Fatalf("stored msg %d: %v", mid, err)
	}
	return
}

func countLogs(t *testing.T, env *testEnv, like string) int {
	t.Helper()
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM app_logs WHERE message LIKE ?`, "%"+like+"%").Scan(&n)
	return n
}

func insertGroupPolicy(t *testing.T, env *testEnv, conditions string) {
	t.Helper()
	_, err := env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,full_access,selective,selective_conditions,created_at)
		VALUES('gp','a1',-5147910407,'group',1,0,1,?,?)`, conditions, "now")
	if err != nil {
		t.Fatal(err)
	}
}

func edited(m core.IncomingMessage, text string) core.IncomingMessage {
	m.Text = text
	m.Edited = true
	return m
}

func waitRuns(rec *targetRecorder, want int, d time.Duration) int {
	deadline := time.Now().Add(d)
	for {
		rec.mu.Lock()
		n := rec.runs
		rec.mu.Unlock()
		if n >= want || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- selective default ----

func TestSelectiveGroupUnaddressedDefaultNoReplyWithoutConditions(t *testing.T) {
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: `{"decision":"reply","reason":"x"}`}
	env.svc.Runner = jr
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}
	m := grp(42, "Alice", "顯示一份草稿在李媽媽", 290)
	env.svc.process([]core.IncomingMessage{m}, pol)
	if runs, gens := jr.counts(); runs != 0 || gens != 0 {
		t.Fatalf("no conditions: runs=%d gens=%d, want 0/0", runs, gens)
	}
	if countLogs(t, env, "selective_decision") != 1 || countLogs(t, env, "no selective reply conditions configured") != 1 {
		t.Fatal("selective decision not logged")
	}
}

func TestSelectiveGroupConditionsGate(t *testing.T) {
	pol := chatPolicy{Found: true, Accepted: true, Selective: true, SelectiveConditions: "有人詢問系統狀況"}
	cases := []struct {
		decision string
		wantRun  int
	}{
		{`{"messages":[{"id":10,"label":"open_question","in_scope":true,"already_handled":false,"reason":"詢問系統狀況"}]}`, 1},
		{`{"decision":"ignore","reason":"不符合"}`, 0},
		{"reply", 0},       // non-explicit (not JSON) -> ignore
		{"sure, reply", 0}, // non-explicit -> ignore
		{`{"decision":"maybe"}`, 0},
		{"", 0},
	}
	for i, c := range cases {
		env := newTestEnv(t)
		jr := &judgeRecorder{decision: c.decision}
		if c.decision == "" {
			jr.decision = " "
		}
		env.svc.Runner = jr
		env.svc.process([]core.IncomingMessage{grp(42, "Alice", "系統狀況如何", 10+i)}, pol)
		runs, gens := jr.counts()
		if gens != 1 || runs != c.wantRun {
			t.Fatalf("case %d decision %q: runs=%d gens=%d want runs=%d", i, c.decision, runs, gens, c.wantRun)
		}
		if !strings.Contains(jr.systems[0], "有人詢問系統狀況") {
			t.Fatalf("judge did not receive configured conditions: %q", jr.systems[0])
		}
	}
}

func TestSelectiveGroupAddressedStillRepliesWithoutConditions(t *testing.T) {
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: "ignore"}
	env.svc.Runner = jr
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}
	m := grp(7, "毛毛 林", "@bot 在嗎", 20)
	m.Mentioned = true
	env.svc.process([]core.IncomingMessage{m}, pol)
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 0, "bot", "assistant", "在", 21, 0, "", "", "")
	r := grp(7, "毛毛 林", "那明天呢", 22)
	r.ReplyToID = 21
	env.svc.process([]core.IncomingMessage{r}, pol)
	if runs, gens := jr.counts(); runs != 2 || gens != 0 {
		t.Fatalf("addressed: runs=%d gens=%d want 2/0", runs, gens)
	}
}

func TestPrivateFullAccessUnaffected(t *testing.T) {
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: "ignore"}
	env.svc.Runner = jr
	env.svc.process([]core.IncomingMessage{operatorMsg("在嗎")}, chatPolicy{Found: true, Accepted: true, FullAccess: true})
	if runs, gens := jr.counts(); runs != 1 || gens != 0 {
		t.Fatalf("private: runs=%d gens=%d", runs, gens)
	}
}

func TestPolicyLoadsSelectiveConditions(t *testing.T) {
	env := newTestEnv(t)
	insertGroupPolicy(t, env, "條件A")
	if p := env.svc.policy("a1", -5147910407); p.SelectiveConditions != "條件A" || !p.Selective {
		t.Fatalf("policy = %+v", p)
	}
}

// ---- edits ----

func TestEditWhileQueuedUsesEditedText(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{}
	env.svc.Runner = tr
	sb := &spyBridge{}
	useBridge(env, sb)
	env.svc.Debounce = &DebounceConfig{Min: 300 * time.Millisecond, Max: 300 * time.Millisecond, MaxWait: -1}
	insertGroupPolicy(t, env, "")

	m := grp(7, "毛毛 林", "顯示一份草稿在李媽媽", 290)
	m.IsOperator = true
	m.Mentioned = true // addressed so the turn runs regardless of conditions
	env.svc.OnMessage(m)
	time.Sleep(50 * time.Millisecond)
	e := edited(m, "@bot 顯示一份草稿在裡面嗎")
	env.svc.OnEdit(e)

	if n := waitRuns(tr, 1, 10*time.Second); n != 1 {
		t.Fatalf("runs=%d want 1", n)
	}
	time.Sleep(200 * time.Millisecond)
	tr.mu.Lock()
	p := strings.Join(tr.prompts, "\n")
	runs := tr.runs
	tr.mu.Unlock()
	if runs != 1 {
		t.Fatalf("runs=%d want exactly 1", runs)
	}
	if strings.Contains(p, "李媽媽") || !strings.Contains(p, "顯示一份草稿在裡面嗎") {
		t.Fatalf("turn should use edited text only, prompt: %q", p)
	}
	content, editedAt, state := storedMsg(t, env, -5147910407, 290)
	if content != "@bot 顯示一份草稿在裡面嗎" || editedAt == "" || state != "replied" {
		t.Fatalf("stored content=%q edited_at=%q state=%q", content, editedAt, state)
	}
}

func TestEditAfterReplyOnlyUpdatesStoredText(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{}
	env.svc.Runner = tr
	sb := &spyBridge{}
	useBridge(env, sb)
	env.svc.Debounce = &DebounceConfig{Min: 20 * time.Millisecond, Max: 20 * time.Millisecond, MaxWait: -1}
	insertGroupPolicy(t, env, "")

	m := grp(7, "毛毛 林", "@bot 顯示一份草稿在李媽媽", 290)
	m.Mentioned = true
	env.svc.OnMessage(m)
	if n := waitRuns(tr, 1, 10*time.Second); n != 1 {
		t.Fatalf("runs=%d want 1", n)
	}
	time.Sleep(300 * time.Millisecond)
	if _, _, state := storedMsg(t, env, -5147910407, 290); state != "replied" {
		t.Fatalf("state=%q want replied", state)
	}
	env.svc.OnEdit(edited(m, "@bot 顯示一份草稿在裡面嗎"))
	time.Sleep(400 * time.Millisecond)
	tr.mu.Lock()
	runs := tr.runs
	tr.mu.Unlock()
	if runs != 1 {
		t.Fatalf("edit after reply caused another run: runs=%d", runs)
	}
	content, editedAt, _ := storedMsg(t, env, -5147910407, 290)
	if content != "@bot 顯示一份草稿在裡面嗎" || editedAt == "" {
		t.Fatalf("stored content=%q edited_at=%q", content, editedAt)
	}
}

func TestEditAfterSilentReevaluatesWithSelectiveRules(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{}
	env.svc.Runner = tr
	sb := &spyBridge{}
	useBridge(env, sb)
	env.svc.Debounce = &DebounceConfig{Min: 20 * time.Millisecond, Max: 20 * time.Millisecond, MaxWait: -1}
	insertGroupPolicy(t, env, "") // no conditions: unaddressed -> silent

	m := grp(7, "毛毛 林", "顯示一份草稿在李媽媽", 290)
	env.svc.OnMessage(m)
	if !waitUntil(t, 10*time.Second, func() bool {
		_, _, state := storedMsg(t, env, -5147910407, 290)
		return state == "silent"
	}) {
		_, _, state := storedMsg(t, env, -5147910407, 290)
		t.Fatalf("state=%q want silent", state)
	}
	// Edited but still unaddressed and no conditions: stays silent.
	env.svc.OnEdit(edited(m, "顯示一份草稿在裡面嗎"))
	time.Sleep(400 * time.Millisecond)
	// Edited to address the bot: now answered, using the edited text.
	addr := edited(m, "@bot 顯示一份草稿在裡面嗎")
	addr.Mentioned = true
	env.svc.OnEdit(addr)
	if n := waitRuns(tr, 1, 10*time.Second); n != 1 {
		t.Fatalf("runs=%d want 1", n)
	}
	tr.mu.Lock()
	p := strings.Join(tr.prompts, "\n")
	tr.mu.Unlock()
	if strings.Contains(p, "李媽媽") || !strings.Contains(p, "@bot 顯示一份草稿在裡面嗎") {
		t.Fatalf("re-evaluation should use edited text: %q", p)
	}
	content, _, _ := storedMsg(t, env, -5147910407, 290)
	if content != "@bot 顯示一份草稿在裡面嗎" {
		t.Fatalf("stored content=%q", content)
	}
}

func TestEditDuringRunBeforeReplyWithholdsOriginalReply(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{release: make(chan struct{})}
	env.svc.Runner = tr
	sb := &spyBridge{}
	useBridge(env, sb)
	env.svc.Debounce = &DebounceConfig{Min: 20 * time.Millisecond, Max: 20 * time.Millisecond, MaxWait: -1}
	insertGroupPolicy(t, env, "")

	m := grp(7, "毛毛 林", "@bot 顯示一份草稿在李媽媽", 290)
	m.Mentioned = true
	env.svc.OnMessage(m)
	if n := waitRuns(tr, 1, 10*time.Second); n != 1 {
		t.Fatalf("first run did not start")
	}
	// Turn is blocked inside the model call; edit arrives before any reply.
	env.svc.OnEdit(edited(m, "@bot 顯示一份草稿在裡面嗎"))
	tr.mu.Lock()
	rel := tr.release
	tr.release = nil
	tr.mu.Unlock()
	close(rel)
	if n := waitRuns(tr, 2, 10*time.Second); n != 2 {
		t.Fatalf("runs=%d want 2 (re-evaluation with edited text)", n)
	}
	time.Sleep(300 * time.Millisecond)
	sent := sb.replyTos()
	if len(sent) != 1 {
		t.Fatalf("sent=%v, want exactly one reply (original-text reply withheld)", sent)
	}
	tr.mu.Lock()
	p2 := tr.prompts[1]
	runs := tr.runs
	tr.mu.Unlock()
	if runs != 2 || !strings.Contains(p2, "@bot 顯示一份草稿在裡面嗎") {
		t.Fatalf("second run should use edited text: runs=%d prompt=%q", runs, p2)
	}
}

func TestEditNoTextChangeIgnored(t *testing.T) {
	env := newTestEnv(t)
	insertGroupPolicy(t, env, "")
	m := grp(7, "毛毛 林", "看這個 https://example.com", 300)
	_ = env.svc.Memory.RecordWithMeta(m.AccountID, m.ChatID, m.ChatType, m.SenderID, m.SenderName, "user", m.Text, m.MsgID, 0, "", "", "")
	env.svc.OnEdit(edited(m, m.Text))
	if _, editedAt, _ := storedMsg(t, env, -5147910407, 300); editedAt != "" {
		t.Fatalf("unchanged edit should not stamp edited_at")
	}
}

func TestEditOfAssistantMessageIgnored(t *testing.T) {
	env := newTestEnv(t)
	insertGroupPolicy(t, env, "")
	_ = env.svc.Memory.Record("a1", -5147910407, "group", 0, "bot", "assistant", "原本回覆", 291)
	env.svc.OnEdit(edited(grp(0, "bot", "", 291), "改過的回覆"))
	e, err := env.svc.Memory.FindByTGMsgID("a1", -5147910407, 291)
	if err != nil || e.Content != "原本回覆" {
		t.Fatalf("assistant message changed: %+v %v", e, err)
	}
}
