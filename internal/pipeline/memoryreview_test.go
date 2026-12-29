package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
	"tgagent/internal/tools"
)

type fakeHelper struct {
	configured bool
	username   string
	prepErr    error
	mu         sync.Mutex
	texts      []string
	rows       [][][]inlinebot.Button
	chats      []int64
	cancelled  int
}

func (f *fakeHelper) Configured() bool { return f.configured }
func (f *fakeHelper) EnsureUsername(context.Context) (string, error) {
	if f.username == "" {
		return "", errors.New("no username")
	}
	return f.username, nil
}
func (f *fakeHelper) PrepareInline(accountID string, chatID int64, text string, rows [][]inlinebot.Button) (string, error) {
	if f.prepErr != nil {
		return "", f.prepErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	f.rows = append(f.rows, rows)
	f.chats = append(f.chats, chatID)
	return "q:tok", nil
}
func (f *fakeHelper) SendButtons(context.Context, string, int64, string, [][]inlinebot.Button) (int, error) {
	return 0, errors.New("direct send not used")
}
func (f *fakeHelper) CancelInline(string) { f.mu.Lock(); f.cancelled++; f.mu.Unlock() }

type inlineSpyBridge struct {
	fakeBridge
	sendErr error
	mu2     sync.Mutex
	inlines []string // chatID|bot|query
}

func (b *inlineSpyBridge) SendInlineBotMsg(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) (int, error) {
	if b.sendErr != nil {
		return 0, b.sendErr
	}
	b.mu2.Lock()
	defer b.mu2.Unlock()
	b.inlines = append(b.inlines, botUsername+"|"+query)
	return 700 + len(b.inlines), nil
}

func (b *inlineSpyBridge) inlineCount() int {
	b.mu2.Lock()
	defer b.mu2.Unlock()
	return len(b.inlines)
}

func withHelper(env *testEnv, h tools.InlineButtonsIface) {
	st, mem := env.st, env.svc.Memory
	env.svc.ToolsDeps = func(accountID string) *tools.Deps {
		return &tools.Deps{Store: st, Memory: mem, ToolThreshold: 1000, InlineButtons: h}
	}
}

func proposeMemory(t *testing.T, env *testEnv, content string) string {
	t.Helper()
	lt, err := env.svc.Memory.Propose("a1", "private", 7, content, "test")
	if err != nil {
		t.Fatal(err)
	}
	return lt.ID
}

func memStatus(t *testing.T, env *testEnv, id string) string {
	t.Helper()
	lt, err := env.svc.Memory.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return lt.Status
}

func buttonPress(sender int64, chatType, value string) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: chatType, SenderID: sender,
		Text: "[按鈕選擇] " + value, IsButtonCallback: true, At: time.Now()}
}

func TestMemoryReviewNoticeSentWithButtons(t *testing.T) {
	env := newTestEnv(t)
	br := &inlineSpyBridge{}
	useBridge(env, br)
	h := &fakeHelper{configured: true, username: "helper_bot"}
	withHelper(env, h)

	if err := env.svc.NotifyMemoryReview(context.Background(), "a1", "abc123", "private", "內容"); err != nil {
		t.Fatal(err)
	}
	if br.inlineCount() != 1 || br.joined() != "" {
		t.Fatalf("inline=%d plain=%q", br.inlineCount(), br.joined())
	}
	if len(h.texts) != 1 || h.chats[0] != 7 || !strings.Contains(h.texts[0], "記憶待審 id=abc123 scope=private") ||
		!strings.Contains(h.texts[0], "approve abc123") {
		t.Fatalf("prepared text=%q chats=%v", h.texts, h.chats)
	}
	rows := h.rows[0]
	var got []string
	for _, r := range rows {
		for _, b := range r {
			got = append(got, b.Label+"="+b.Value)
		}
	}
	want := []string{"核准一次=memreview:approve abc123", "拒絕=memreview:deny abc123",
		"本對話自動核准=memreview:approve abc123 chat", "永遠自動核准=memreview:approve abc123 always"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("buttons=%q", got)
	}
}

func TestMemoryReviewNoticeFallsBackToPlainText(t *testing.T) {
	plain := MemoryReviewNotice("abc123", "private", "內容")
	if plain != "記憶待審 id=abc123 scope=private\n內容\n回覆 approve abc123 [once|chat|always] 或 deny abc123" {
		t.Fatalf("plain notice changed: %q", plain)
	}
	cases := map[string]func(env *testEnv) core.Bridge{
		"no helper configured": func(env *testEnv) core.Bridge {
			withHelper(env, &fakeHelper{configured: false, username: "h"})
			return &inlineSpyBridge{}
		},
		"no helper at all": func(env *testEnv) core.Bridge { return &inlineSpyBridge{} },
		"bridge without inline mode": func(env *testEnv) core.Bridge {
			withHelper(env, &fakeHelper{configured: true, username: "h"})
			return &fakeBridge{}
		},
		"username unknown": func(env *testEnv) core.Bridge {
			withHelper(env, &fakeHelper{configured: true})
			return &inlineSpyBridge{}
		},
		"prepare fails": func(env *testEnv) core.Bridge {
			withHelper(env, &fakeHelper{configured: true, username: "h", prepErr: errors.New("bad")})
			return &inlineSpyBridge{}
		},
		"inline send fails": func(env *testEnv) core.Bridge {
			h := &fakeHelper{configured: true, username: "h"}
			withHelper(env, h)
			t.Cleanup(func() {
				if h.cancelled != 1 {
					t.Errorf("pending inline not cancelled: %d", h.cancelled)
				}
			})
			return &inlineSpyBridge{sendErr: errors.New("BOT_INLINE_DISABLED")}
		},
	}
	for name, setup := range cases {
		env := newTestEnv(t)
		br := setup(env)
		useBridge(env, br)
		if err := env.svc.NotifyMemoryReview(context.Background(), "a1", "abc123", "private", "內容"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var sent string
		switch b := br.(type) {
		case *inlineSpyBridge:
			sent = b.joined()
			if b.inlineCount() != 0 {
				t.Fatalf("%s: unexpected inline send", name)
			}
		case *fakeBridge:
			sent = b.joined()
		}
		if sent != plain {
			t.Fatalf("%s: fallback sent %q", name, sent)
		}
	}
}

func TestMemoryReviewButtonsRunOperatorCommands(t *testing.T) {
	env := newTestEnv(t)
	fb := &fakeBridge{}
	useBridge(env, fb)

	id := proposeMemory(t, env, "m1")
	env.svc.OnButtonClick(buttonPress(7, "private", "memreview:approve "+id))
	if st := memStatus(t, env, id); st != "approved" {
		t.Fatalf("approve once: %s", st)
	}
	if !strings.Contains(fb.joined(), "記憶已approved") {
		t.Fatalf("reply=%q", fb.joined())
	}

	id = proposeMemory(t, env, "m2")
	env.svc.OnButtonClick(buttonPress(7, "private", "memreview:deny "+id))
	if st := memStatus(t, env, id); st != "rejected" {
		t.Fatalf("deny: %s", st)
	}

	id = proposeMemory(t, env, "m3")
	env.svc.OnButtonClick(buttonPress(7, "private", "memreview:approve "+id+" chat"))
	if st := memStatus(t, env, id); st != "approved" || !env.svc.CheckGrant("a1", 7, "memory", MemoryPattern("private")) {
		t.Fatalf("approve chat: %s", st)
	}

	env2 := newTestEnv(t)
	useBridge(env2, &fakeBridge{})
	id = proposeMemory(t, env2, "m4")
	env2.svc.OnButtonClick(buttonPress(7, "private", "memreview:approve "+id+" always"))
	if st := memStatus(t, env2, id); st != "approved" || !env2.svc.CheckGrant("a1", 999, "memory", MemoryPattern("private")) {
		t.Fatalf("approve always: %s", st)
	}

	time.Sleep(200 * time.Millisecond)
	if n := runsOf(env) + runsOf(env2); n != 0 {
		t.Fatalf("button presses started agent turns: %d", n)
	}
}

func TestMemoryReviewButtonsIgnoreNonOperator(t *testing.T) {
	env := newTestEnv(t)
	fb := &fakeBridge{}
	useBridge(env, fb)
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,selective_conditions)
		VALUES('a1',7,1,0,0,'','')`)
	id := proposeMemory(t, env, "m1")
	env.svc.OnButtonClick(buttonPress(4242, "private", "memreview:approve "+id))
	env.svc.OnButtonClick(buttonPress(4242, "private", "memreview:deny "+id))
	if st := memStatus(t, env, id); st != "pending" {
		t.Fatalf("non-operator press changed memory: %s", st)
	}
	// Operator pressing outside a private chat is ignored too.
	env.svc.OnButtonClick(buttonPress(7, "group", "memreview:approve "+id))
	if st := memStatus(t, env, id); st != "pending" {
		t.Fatalf("group press changed memory: %s", st)
	}
	time.Sleep(300 * time.Millisecond)
	if n := runsOf(env); n != 0 {
		t.Fatalf("ignored presses started agent turns: %d", n)
	}
	if fb.joined() != "" {
		t.Fatalf("ignored presses replied: %q", fb.joined())
	}
}

func TestMemoryReviewTypedTextStillWorks(t *testing.T) {
	env := newTestEnv(t)
	useBridge(env, &fakeBridge{})
	id := proposeMemory(t, env, "m1")
	env.svc.OnMessage(operatorMsg("approve " + id))
	if st := memStatus(t, env, id); st != "approved" {
		t.Fatalf("typed approve: %s", st)
	}
	// A typed (not pressed) message carrying the tag is not a button press.
	if _, ok := memoryReviewButtonCommand(core.IncomingMessage{Text: "[按鈕選擇] memreview:approve " + id}); ok {
		t.Fatal("non-callback message treated as button press")
	}
}

func TestLearningSavesPendingMemoryAndSendsReview(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("learning_enabled", "1")
	br := &inlineSpyBridge{}
	useBridge(env, br)
	h := &fakeHelper{configured: true, username: "helper_bot"}
	withHelper(env, h)
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"memories":["操作者每週一開會"],"skills":[{"name":"weekly-report","summary":"週報流程","content":"步驟一二三"}]}`, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	env.svc.learnFromRun(context.Background(), acct, operatorMsg("以後週一開會"), "好")
	list, _ := env.svc.Memory.List("a1")
	if len(list) != 1 || list[0].Status != "pending" || !strings.HasPrefix(list[0].Source, "learning:operator:") {
		t.Fatalf("memories=%+v", list)
	}
	if br.inlineCount() != 1 || len(h.texts) != 1 || !strings.Contains(h.texts[0], "記憶待審 id="+list[0].ID) {
		t.Fatalf("review notice not sent with buttons: inline=%d texts=%q", br.inlineCount(), h.texts)
	}
	// Operator approves via button.
	env.svc.OnButtonClick(buttonPress(7, "private", "memreview:approve "+list[0].ID))
	if st := memStatus(t, env, list[0].ID); st != "approved" {
		t.Fatalf("button approve learned memory: %s", st)
	}
	// Skills are still auto-enabled.
	var enabled int
	if err := env.st.DB().QueryRow(`SELECT enabled FROM skills WHERE account_id='a1' AND name='weekly-report'`).Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("skill enabled=%d err=%v", enabled, err)
	}
}

func TestLearningMemoryGrantStillAutoApproves(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("learning_enabled", "1")
	fb := &fakeBridge{}
	useBridge(env, fb)
	if err := env.svc.CreateGrant("a1", "account", 0, "memory", MemoryPattern("private")); err != nil {
		t.Fatal(err)
	}
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"memories":["操作者喜歡簡潔回覆"],"skills":[]}`, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	env.svc.learnFromRun(context.Background(), acct, operatorMsg("簡單講就好"), "好")
	list, _ := env.svc.Memory.List("a1")
	if len(list) != 1 || list[0].Status != "approved" {
		t.Fatalf("memories=%+v", list)
	}
	if fb.joined() != "" {
		t.Fatalf("grant hit still notified: %q", fb.joined())
	}
}
