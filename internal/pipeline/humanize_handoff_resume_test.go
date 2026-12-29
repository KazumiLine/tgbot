package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

func TestHumanizedProgressWording(t *testing.T) {
	if got := sanitizeAckText("⏳ 好，我重開一下 SurferCloud 的登入頁 ✅"); got != "好，我重開一下 SurferCloud 的登入頁" {
		t.Fatalf("sanitizeAckText = %q", got)
	}
	for _, bad := range []string{"", "⏳✅", strings.Repeat("很長", 30)} {
		if got := sanitizeAckText(bad); got != "" {
			t.Fatalf("sanitizeAckText(%q) = %q, want empty", bad, got)
		}
	}
	ok := false
	got := fallbackAckText()
	for _, f := range casualAckFallbacks {
		if got == f {
			ok = true
		}
	}
	if !ok {
		t.Fatal("fallback ack not from list")
	}

	env := newTestEnv(t)
	spy := &editSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	acct, _ := env.svc.LoadAccount("a1")
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 1001, ChatType: "private", SenderID: 7, Text: "查一下", MsgID: 9}
	pf := &progressForwarder{s: env.svc, acct: acct, msg: msg, sessionMode: SessionModePlanExecute, now: time.Now}
	defer pf.close()
	pf.startProgressMessage(context.Background(), "好，我重開一下 SurferCloud 的登入頁", "重新開啟登入")
	if len(spy.sends) != 1 || spy.sends[0].text != "好，我重開一下 SurferCloud 的登入頁" {
		t.Fatalf("start message = %+v", spy.sends)
	}
	pf.onPlanEvent(context.Background(), "plan_created", "1. 查日誌\n2. 查資料庫")
	pf.mu.Lock()
	pf.completedStep = 1
	mid := pf.formatPlanCardLocked("進行中")
	pf.completedStep = 2
	last := pf.formatPlanCardLocked("進行中")
	pf.mu.Unlock()
	if mid != "剛弄好查日誌，接著處理查資料庫" {
		t.Fatalf("mid progress = %q", mid)
	}
	if last != "剛弄好查資料庫，我整理一下結果" {
		t.Fatalf("last progress = %q", last)
	}
	for _, s := range []string{mid, last, spy.sends[0].text} {
		for _, sym := range []string{"⏳", "✅", "🔄", "❌", "⬜", "/"} {
			if strings.Contains(s, sym) {
				t.Fatalf("progress %q contains symbol %q", s, sym)
			}
		}
	}
	pf.deliverFailure(context.Background(), "這個我卡住了", false)
	if n := len(spy.edits); n == 0 || spy.edits[n-1].text != progressFailedText {
		t.Fatalf("failure edit = %+v", spy.edits)
	}

	inst := env.svc.buildInstruction(acct, msg, chatPolicy{}, false)
	if !strings.Contains(inst, "像真人在 Telegram 打字") {
		t.Fatal("instruction missing human typing rule")
	}
}

func TestContextSelectionAckText(t *testing.T) {
	res, ok := parseContextSelectionJSON(`{"should_handle":true,"selected_message_ids":[1],"mode":"plan_execute","task_summary":"重開登入頁","ack_text":"⏳好，我重開一下登入頁"}`, nil, nil)
	if !ok || res.AckText != "好，我重開一下登入頁" {
		t.Fatalf("ack = %q ok=%v", res.AckText, ok)
	}
}

func TestBrowserHandoffContinuationHint(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("browser_handoff_pending:a1:1001", `{"reason":"captcha","message":"幫我點一下驗證碼","at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`)
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 1001, ChatType: "private", SenderID: 7, Text: "好了我接手 解決驗證 登入進去了", MsgID: 867}
	hint := env.svc.browserHandoffContinuationHint("a1", msg, "operator", runOptions{})
	if !strings.Contains(hint, "原本任務的延續") || !strings.Contains(hint, "captcha") {
		t.Fatalf("hint = %q", hint)
	}
	if again := env.svc.browserHandoffContinuationHint("a1", msg, "operator", runOptions{}); again != "" {
		t.Fatalf("pending handoff should be consumed once, got %q", again)
	}
	_ = env.st.SetSetting("browser_handoff_pending:a1:1001", `{"reason":"captcha","at":"`+time.Now().Add(-7*time.Hour).UTC().Format(time.RFC3339)+`"}`)
	if h := env.svc.browserHandoffContinuationHint("a1", msg, "operator", runOptions{}); h != "" {
		t.Fatalf("expired pending should be ignored, got %q", h)
	}
	_ = tools.HasBrowserHandoffPending(env.st, "a1", 1001, time.Hour)
}

func insertJob(t *testing.T, st *store.Store, id string, chatID int64, trigger, prompt, status, errText string, started time.Time) {
	t.Helper()
	ts := started.UTC().Format(time.RFC3339)
	if _, err := st.DB().Exec(`INSERT INTO agent_jobs(id,account_id,chat_id,trigger_source,user_prompt,status,error_text,started_at,updated_at,finished_at)
		VALUES(?,'a1',?,?,?,?,?,?,?,?)`, id, chatID, trigger, prompt, status, errText, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func TestResumeInterruptedJobsOnce(t *testing.T) {
	env := newTestEnv(t)
	spy := &editSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	now := time.Now()

	// Recent interrupted DM job whose message is still unanswered.
	_ = env.svc.Memory.RecordWithMeta("a1", 1001, "private", 7, "毛毛", "user", "好了我接手 解決驗證 登入進去了", 867, 0, "", "", "")
	_, _ = env.st.DB().Exec(`UPDATE messages SET created_at=? WHERE tg_msg_id=867`, now.Add(-3*time.Minute).UTC().Format(time.RFC3339))
	insertJob(t, env.st, "j1", 1001, "telegram_dm", "好了我接手 解決驗證 登入進去了", "failed", "interrupted by service restart", now.Add(-2*time.Minute))

	// Old interrupted job: outside the 15 minute window.
	insertJob(t, env.st, "j2", 1002, "telegram_dm", "舊的", "failed", "interrupted by service restart", now.Add(-40*time.Minute))
	// Routine job: not from a chat message.
	insertJob(t, env.st, "j3", 1003, "cron", "排程", "failed", "interrupted by service restart", now.Add(-2*time.Minute))

	if n := env.svc.ResumeInterruptedJobs(now); n != 1 {
		t.Fatalf("resumed %d jobs, want 1", n)
	}
	spy.mu.Lock()
	notice := false
	for _, s := range spy.sends {
		if s.text == restartResumeNotice && s.chatID == 1001 {
			notice = true
		}
	}
	spy.mu.Unlock()
	if !notice {
		t.Fatalf("expected resume notice, sends=%+v", spy.sends)
	}
	if n := env.svc.ResumeInterruptedJobs(now); n != 0 {
		t.Fatalf("second startup resumed %d jobs, want 0", n)
	}
	if env.st.GetSetting(resumedMsgKey("a1", 1001, 867)) == "" {
		t.Fatal("resumed message marker missing")
	}
	if got := env.svc.resumedTriggerSource("a1", 1001, 867, "telegram_dm"); got != "telegram_dm:resumed" {
		t.Fatalf("trigger = %q", got)
	}
	// A job that was itself a resume is not eligible again.
	insertJob(t, env.st, "j4", 1001, "telegram_dm:resumed", "好了我接手 解決驗證 登入進去了", "failed", "interrupted by service restart", now.Add(-1*time.Minute))
	if n := env.svc.ResumeInterruptedJobs(now); n != 0 {
		t.Fatalf("resumed job interrupted again was resumed %d times", n)
	}
	var _ = agent.Result{}
}
