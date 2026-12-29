package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/jobs"
)

// 1. Policy global default fallback + legacy selective mapping
func TestPolicyGlobalDefaultFallbackAndSelectiveMapping(t *testing.T) {
	env := newTestEnv(t)
	// Configure global defaults in settings.
	_ = env.st.SetSetting("chat_default_sampling_mode", "interval")
	_ = env.st.SetSetting("chat_default_sampling_interval_min", "10")
	_ = env.st.SetSetting("chat_default_debounce_sec", "6")
	_ = env.st.SetSetting("chat_default_lookback_count", "30")
	_ = env.st.SetSetting("chat_default_max_concurrent_sessions", "3")
	_ = env.st.SetSetting("chat_default_reply_strategy", "簡潔回覆")

	// Unconfigured chat inherits all global defaults.
	pUnconf := env.svc.policy("a1", -999)
	if pUnconf.SamplingMode != SamplingModeInterval || pUnconf.SamplingIntervalMin != 10 ||
		pUnconf.DebounceSec != 6 || pUnconf.LookbackCount != 30 ||
		pUnconf.MaxConcurrentSessions != 3 || pUnconf.Rules != "簡潔回覆" {
		t.Fatalf("unconfigured chat policy mismatch: %+v", pUnconf)
	}

	// Legacy selective=0 chat without explicit sampling_mode maps to realtime.
	_, err := env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,created_at)
		VALUES("p_dm","a1",7818297399,"private","DM",1,1,0,"","2026-01-01T00:00:00Z")`)
	if err != nil {
		t.Fatal(err)
	}
	pDM := env.svc.policy("a1", 7818297399)
	if pDM.SamplingMode != SamplingModeRealtime || pDM.DebounceSec != 6 || pDM.LookbackCount != 30 {
		t.Fatalf("selective=0 chat should map to realtime + inherit numeric defaults: %+v", pDM)
	}

	// Explicit per-chat overrides win over global defaults.
	_, err = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,
		sampling_mode,sampling_interval_min,debounce_sec,lookback_count,max_concurrent_sessions,created_at)
		VALUES("p_grp","a1",-5147910407,"group","電投app群",1,1,1,"群規","mention_only",15,4,12,1,"2026-01-01T00:00:00Z")`)
	if err != nil {
		t.Fatal(err)
	}
	pGrp := env.svc.policy("a1", -5147910407)
	if pGrp.SamplingMode != SamplingModeMentionOnly || pGrp.SamplingIntervalMin != 15 ||
		pGrp.DebounceSec != 4 || pGrp.LookbackCount != 12 || pGrp.MaxConcurrentSessions != 1 || pGrp.Rules != "群規" {
		t.Fatalf("per-chat override mismatch: %+v", pGrp)
	}
}

// 2. Sampling modes: mention_only, interval, realtime debounce merge, mention override, and watermark persistence
func TestSamplingModesMentionOverrideAndWatermarkPersistence(t *testing.T) {
	env := newTestEnv(t)
	var mu sync.Mutex
	var ranBatches [][]string
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			var texts []string
			for _, m := range history {
				texts = append(texts, m.Content)
			}
			mu.Lock()
			ranBatches = append(ranBatches, texts)
			mu.Unlock()
			return &agent.Result{Text: "收到"}, nil
		},
	}

	// Case A: mention_only ignores normal chatter, triggers immediately on @mention.
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,sampling_mode,created_at)
		VALUES("p_mo","a1",-1001,"group","MO",1,0,1,"","mention_only","2026-01-01T00:00:00Z")`)
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1001, ChatType: "group", SenderID: 10, SenderName: "A", Text: "隨便聊聊", MsgID: 10})
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	if len(ranBatches) != 0 {
		mu.Unlock()
		t.Fatalf("mention_only should ignore unaddressed message, runs=%d", len(ranBatches))
	}
	mu.Unlock()
	if wm := env.svc.getWatermark("a1", -1001); wm != 10 {
		t.Fatalf("mention_only watermark = %d, want 10", wm)
	}

	// Mention overrides mention_only immediately.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1001, ChatType: "group", SenderID: 10, SenderName: "A", Text: "@bot 幫我看一下", MsgID: 11, Mentioned: true})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ranBatches)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(ranBatches) != 1 {
		mu.Unlock()
		t.Fatalf("mention should trigger immediately, got runs=%d", len(ranBatches))
	}
	mu.Unlock()

	// Case B: interval holds unaddressed messages until SampleIntervalChat; watermark prevents re-judging across restarts.
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,sampling_mode,sampling_interval_min,created_at)
		VALUES("p_int","a1",-1002,"group","INT",1,0,0,"","interval",5,"2026-01-01T00:00:00Z")`)
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1002, ChatType: "group", SenderID: 11, SenderName: "B", Text: "第一則", MsgID: 20})
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1002, ChatType: "group", SenderID: 12, SenderName: "C", Text: "第二則", MsgID: 21})
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	if len(ranBatches) != 1 {
		mu.Unlock()
		t.Fatalf("interval mode should wait for sampler tick, got runs=%d", len(ranBatches))
	}
	mu.Unlock()

	// Trigger interval sample: both messages sampled once, watermark advances to 21.
	nSampled := env.svc.SampleIntervalChat(context.Background(), "a1", -1002)
	if nSampled != 2 {
		t.Fatalf("expected 2 sampled messages, got %d", nSampled)
	}
	if wm := env.svc.getWatermark("a1", -1002); wm != 21 {
		t.Fatalf("interval watermark = %d, want 21", wm)
	}
	// Simulate restart with a fresh Service over the same DB: watermark prevents re-judging.
	freshSvc := &Service{Store: env.st, Memory: env.svc.Memory, Runner: env.svc.Runner}
	if nAgain := freshSvc.SampleIntervalChat(context.Background(), "a1", -1002); nAgain != 0 {
		t.Fatalf("after restart watermark must prevent re-judging, got %d", nAgain)
	}

	// Mention inside an interval chat STILL triggers immediately.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1002, ChatType: "group", SenderID: 11, SenderName: "B", Text: "@bot 急件", MsgID: 22, Mentioned: true})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ranBatches)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(ranBatches) < 3 {
		mu.Unlock()
		t.Fatalf("mention override in interval mode did not trigger, runs=%d", len(ranBatches))
	}
	mu.Unlock()
}

// 3. Realtime debounce merges rapid burst messages into ONE judgement
func TestRealtimeDebounceMergesBurst(t *testing.T) {
	env := newTestEnv(t)
	env.svc.Debounce = &DebounceConfig{Min: 60 * time.Millisecond, Max: 60 * time.Millisecond}
	var runs atomic.Int32
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			runs.Add(1)
			return &agent.Result{Text: "ok"}, nil
		},
	}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,sampling_mode,debounce_sec,created_at)
		VALUES("p_rt","a1",-1003,"private","RT",1,1,0,"","realtime",5,"2026-01-01T00:00:00Z")`)

	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1003, ChatType: "private", SenderID: 7, SenderName: "op", Text: "第一句", MsgID: 1, IsOperator: true})
	time.Sleep(15 * time.Millisecond)
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1003, ChatType: "private", SenderID: 7, SenderName: "op", Text: "第二句補充", MsgID: 2, IsOperator: true})
	time.Sleep(15 * time.Millisecond)
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -1003, ChatType: "private", SenderID: 7, SenderName: "op", Text: "第三句", MsgID: 3, IsOperator: true})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && runs.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("expected 3 burst messages to merge into 1 run, got %d", got)
	}
}

// 4. Context selection: reply chain gathering, structured JSON parsing, attachment metadata, and safe fallback
func TestContextSelectionReplyChainAndFallback(t *testing.T) {
	env := newTestEnv(t)
	// Seed an old message with an attachment outside lookback=2, plus 3 newer messages.
	_ = env.svc.Memory.RecordWithMeta("a1", -2001, "group", 10, "Alice", "user", "這是報表 [檔案附件: report.xlsx, 120KB, msg_id=100]", 100, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -2001, "group", 11, "Bob", "user", "閒聊1", 101, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -2001, "group", 11, "Bob", "user", "閒聊2", 102, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -2001, "group", 10, "Alice", "user", "@bot 幫我比對這份報表", 103, 100, "", "", "")

	batch := []core.IncomingMessage{{AccountID: "a1", ChatID: -2001, ChatType: "group", SenderID: 10, SenderName: "Alice", Text: "@bot 幫我比對這份報表", MsgID: 103, ReplyToID: 100, Mentioned: true}}
	cands := env.svc.gatherContextCandidates("a1", -2001, batch, 2)
	foundOld := false
	for _, c := range cands {
		if c.TGMsgID == 100 {
			foundOld = true
		}
	}
	if !foundOld {
		t.Fatalf("reply chain message msg_id=100 outside lookback=2 was not gathered: %+v", cands)
	}

	// Valid structured output parsing (filters bogus IDs).
	jr := &judgeRecorder{decision: `{"should_handle":true,"selected_message_ids":[100,103,9999],"attachments_to_inspect":[100,101],"mode":"plan_execute","task_summary":"比對報表資料"}`}
	env.svc.Runner = jr
	acct, _ := env.svc.LoadAccount("a1")
	pol := chatPolicy{Found: true, Accepted: true, Selective: true, LookbackCount: 2, SamplingMode: SamplingModeRealtime}
	sel, _ := env.svc.selectContextAndDecide(context.Background(), acct, pol, batch, true)
	if !sel.ShouldHandle || sel.Mode != SessionModePlanExecute || sel.TaskSummary != "比對報表資料" {
		t.Fatalf("unexpected context selection result: %+v", sel)
	}
	if len(sel.SelectedMessageIDs) != 2 || sel.SelectedMessageIDs[0] != 100 || sel.SelectedMessageIDs[1] != 103 {
		t.Fatalf("selected_message_ids should filter invalid 9999: %+v", sel.SelectedMessageIDs)
	}
	if len(sel.AttachmentsToInspect) != 1 || sel.AttachmentsToInspect[0] != 100 {
		t.Fatalf("attachments_to_inspect should only keep msg 100 (has attachment): %+v", sel.AttachmentsToInspect)
	}

	// Invalid JSON fallback: addressed -> handle (react); unaddressed selective -> ignore.
	jr.decision = "not json at all"
	selAddr, _ := env.svc.selectContextAndDecide(context.Background(), acct, pol, batch, true)
	if !selAddr.Fallback || !selAddr.ShouldHandle || selAddr.Mode != SessionModeReact {
		t.Fatalf("addressed fallback mismatch: %+v", selAddr)
	}
	selUnaddr, _ := env.svc.selectContextAndDecide(context.Background(), acct, pol, batch, false)
	if !selUnaddr.Fallback || selUnaddr.ShouldHandle {
		t.Fatalf("unaddressed selective fallback should ignore: %+v", selUnaddr)
	}
}

// 5. Session router: inject at step boundary, ignore, cancel, modify, and concurrent session cap
type choiceDecider struct {
	choice func(state string) string
}
func (c *choiceDecider) Provider() string { return "gemini" }
func (c *choiceDecider) Model() string    { return "gemini-decision-2" }
func (c *choiceDecider) Decide(ctx context.Context, req decision.Request) (*decision.Response, error) {
	return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: map[string]decision.Answer{
		"route": {Type: "choice", Choice: c.choice(req.State)},
	}}, nil
}

func TestSessionRouterCancelModifyAndConcurrentCap(t *testing.T) {
	env := newTestEnv(t)
	env.svc.Jobs = jobs.New(env.st)
	// Policy with max_concurrent_sessions=2.
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,sampling_mode,max_concurrent_sessions,created_at)
		VALUES("p_cap","a1",-3001,"private","CAP",1,1,0,"","realtime",2,"2026-01-01T00:00:00Z")`)

	started := make(chan int, 10)
	release := make(chan struct{})
	var activeNow atomic.Int32
	var maxObserved atomic.Int32
	var canceledCount atomic.Int32

	env.svc.Decision = &decision.Service{
		Store: env.st,
		Override: &choiceDecider{choice: func(state string) string {
			if strings.Contains(state, "無關閒聊") {
				return RouteActionIgnore
			}
			if strings.Contains(state, "補充線索") {
				return RouteActionInject
			}
			return RouteActionNewSession
		}},
	}

	var drainedMu sync.Mutex
	var drainedTexts []string
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			cur := activeNow.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			started <- int(cur)
			defer activeNow.Add(-1)
			select {
			case <-ctx.Done():
				canceledCount.Add(1)
				return nil, ctx.Err()
			case <-release:
			}
			if h := agent.RunHooksFromContext(ctx); h != nil && h.DrainSteering != nil {
				for _, sm := range h.DrainSteering() {
					drainedMu.Lock()
					drainedTexts = append(drainedTexts, sm.Text)
					drainedMu.Unlock()
				}
			}
			return &agent.Result{Text: "完成"}, nil
		},
	}

	// Start session 1.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "任務一", MsgID: 1, IsOperator: true})
	<-started

	// Inject message into session 1 (buffered until step boundary).
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "補充線索", MsgID: 2, IsOperator: true})
	// Ignored chatter.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "無關閒聊", MsgID: 3, IsOperator: true})
	// Start session 2 (under cap=2 -> runs concurrently!).
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "任務二", MsgID: 4, IsOperator: true})
	<-started
	// Start session 3 (at cap=2 -> queued until a slot frees!).
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "任務三", MsgID: 5, IsOperator: true})
	time.Sleep(50 * time.Millisecond)
	if maxObserved.Load() > 2 {
		t.Fatalf("concurrent sessions exceeded cap 2: max=%d", maxObserved.Load())
	}

	// Release sessions 1 & 2 -> session 3 starts automatically from queue.
	close(release)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("queued session 3 did not start after slot freed")
	}
	// Wait briefly for drain.
	time.Sleep(80 * time.Millisecond)
	drainedMu.Lock()
	foundInject := false
	for _, txt := range drainedTexts {
		if txt == "補充線索" {
			foundInject = true
		}
	}
	drainedMu.Unlock()
	if !foundInject {
		t.Fatalf("injected steering message was not drained at step boundary: %v", drainedTexts)
	}

	// Pure cancel ("不用了") cancels active session immediately via Jobs.CancelJob.
	release2 := make(chan struct{})
	started2 := make(chan struct{}, 2)
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			started2 <- struct{}{}
			select {
			case <-ctx.Done():
				canceledCount.Add(1)
				return nil, ctx.Err()
			case <-release2:
				return &agent.Result{Text: "done"}, nil
			}
		},
	}
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "長任務", MsgID: 10, IsOperator: true})
	<-started2
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -3001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "不用了", MsgID: 11, IsOperator: true})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && canceledCount.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if canceledCount.Load() == 0 {
		t.Fatal("pure cancel message did not cancel active session")
	}
	close(release2)
}

// 6. Progress reporting: 👀 reaction for simple ReAct vs start+throttled/coalesced edit+new final message for Plan-Execute
type reactSpyBridge struct {
	editSpyBridge
	reacts []string
}
func (b *reactSpyBridge) React(ctx context.Context, chatID int64, msgID int, emoji string) error {
	b.mu.Lock()
	b.reacts = append(b.reacts, fmt.Sprintf("%d:%s", msgID, emoji))
	b.mu.Unlock()
	return nil
}

func TestProgressReactionForReactVsEditAndNewMessageForPlanExecute(t *testing.T) {
	env := newTestEnv(t)
	spy := &reactSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	acct, _ := env.svc.LoadAccount("a1")
	prof := mustProfile(t, env)

	// Simple ReAct: 👀 reaction, no start message, only final answer sent.
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			if h := agent.RunHooksFromContext(ctx); h != nil {
				if h.PlanExec != nil && h.PlanExec.Enabled {
					return nil, errors.New("PlanExec should be disabled for simple ReAct mode")
				}
				if h.OnProgressText != nil {
					h.OnProgressText(ctx, "不該發出的中間進度")
				}
			}
			return &agent.Result{Text: "簡單答案"}, nil
		},
	}
	msg1 := core.IncomingMessage{AccountID: "a1", ChatID: 1001, ChatType: "private", SenderID: 7, SenderName: "op", Text: "現在幾點", MsgID: 501, IsOperator: true}
	if _, err := env.svc.runAgent(context.Background(), acct, prof, msg1, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator", sessionMode: SessionModeReact}); err != nil {
		t.Fatal(err)
	}
	if len(spy.reacts) != 1 || spy.reacts[0] != "501:👀" {
		t.Fatalf("expected 👀 reaction on msg 501, got %v", spy.reacts)
	}
	if len(spy.sends) != 1 || spy.sends[0].text != "簡單答案" || len(spy.edits) != 0 {
		t.Fatalf("simple ReAct should send only final answer: sends=%+v edits=%+v", spy.sends, spy.edits)
	}

	// Plan-Execute: start message + throttled/coalesced step edits + NEW final message.
	spy2 := &reactSpyBridge{}
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return spy2, true }
	now := time.Now()
	pf := &progressForwarder{
		s: env.svc, acct: acct, msg: msg1, replyTo: 0, sessionMode: SessionModePlanExecute,
		now: func() time.Time { return now },
	}
	defer pf.close()
	pf.startProgressMessage(context.Background(), "", "調查服務異常")
	if len(spy2.sends) != 1 || !strings.Contains(spy2.sends[0].text, "調查服務異常") {
		t.Fatalf("expected start progress message, got %+v", spy2.sends)
	}
	// Rapid updates within 2.5s should be throttled/coalesced rather than spamming edits.
	pf.onPlanEvent(context.Background(), "plan_created", "1. 查日誌\n2. 查資料庫")
	pf.onPlanEvent(context.Background(), "plan_step_end", "step 1 done")
	spy2.mu.Lock()
	editsDuringWindow := len(spy2.edits)
	spy2.mu.Unlock()
	if editsDuringWindow != 0 {
		t.Fatalf("edits within 2.5s window should be throttled/coalesced, got %d", editsDuringWindow)
	}
	// After >=2.5s, next edit applies immediately to the same progress message.
	now = now.Add(progressMinGap + 100*time.Millisecond)
	pf.onPlanEvent(context.Background(), "plan_step_end", "step 2 done")
	spy2.mu.Lock()
	if len(spy2.edits) != 1 || spy2.edits[0].msgID != spy2.sends[0].msgID {
		spy2.mu.Unlock()
		t.Fatalf("expected 1 edit on same msg after 2.5s, got %+v", spy2.edits)
	}
	spy2.mu.Unlock()
	// Final completion sends a NEW message.
	finalID := pf.deliverFinal(context.Background(), "已找到根因並處理完成。", false)
	if finalID == spy2.sends[0].msgID || len(spy2.sends) != 2 || spy2.sends[1].text != "已找到根因並處理完成。" {
		t.Fatalf("final result must be sent as a NEW message: finalID=%d sends=%+v", finalID, spy2.sends)
	}
}
