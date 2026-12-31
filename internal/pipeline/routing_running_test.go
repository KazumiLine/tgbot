package pipeline

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
)

// routeRecorder records router-model inputs and answers by keyword.
type routeRecorder struct {
	mu     sync.Mutex
	states []string
	answer func(state string) string
	err    error
}

func (d *routeRecorder) Provider() string { return "gemini" }
func (d *routeRecorder) Model() string    { return "gemini-decision-2" }
func (d *routeRecorder) Decide(ctx context.Context, req decision.Request) (*decision.Response, error) {
	if _, ok := req.Questions["route"]; !ok {
		// selective-conditions gate or other questions: let it reply.
		return &decision.Response{Answers: map[string]decision.Answer{}}, nil
	}
	d.mu.Lock()
	d.states = append(d.states, req.State)
	d.mu.Unlock()
	if d.err != nil {
		return nil, d.err
	}
	return &decision.Response{Answers: map[string]decision.Answer{
		"route": {Type: "choice", Choice: d.answer(req.State)},
	}}, nil
}

func (d *routeRecorder) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.states...)
}

type runLog struct {
	mu      sync.Mutex
	prompts []string
	hist    []string
}

func (r *runLog) add(p, h string) {
	r.mu.Lock()
	r.prompts = append(r.prompts, p)
	r.hist = append(r.hist, h)
	r.mu.Unlock()
}

func (r *runLog) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.prompts)
}

func (r *runLog) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.prompts, "\n---\n") + "\n===\n" + strings.Join(r.hist, "\n---\n")
}

const routeGroup = int64(-5147910407)

// setupRunningGroup starts one operator job in a selective interval group
// (debounce 300ms in tests) and returns when it is running.
func setupRunningGroup(t *testing.T, dec *routeRecorder, debounce time.Duration, maxConc int) (*testEnv, *runLog, chan struct{}, *atomic.Int32) {
	t.Helper()
	env := newTestEnv(t)
	env.svc.UsePolicyDebounce = true
	env.svc.Decision = &decision.Service{Store: env.st, Override: dec}
	_, err := env.st.DB().Exec("INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,selective_conditions,sampling_mode,sampling_interval_min,debounce_sec,lookback_count,max_concurrent_sessions,created_at) "+
		"VALUES('p_rg','a1',?,'supergroup','G',1,1,1,'','操作者交代的事情',?,5,1,40,?,'2026-01-01T00:00:00Z')",
		routeGroup, SamplingModeInterval, maxConc)
	if err != nil {
		t.Fatal(err)
	}
	// debounce_sec minimum is 1s; override with a test Debounce window.
	env.svc.Debounce = &DebounceConfig{Min: debounce, Max: debounce}
	rl := &runLog{}
	release := make(chan struct{})
	var started atomic.Int32
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			var hs []string
			for _, m := range history {
				if m != nil {
					hs = append(hs, m.Content)
				}
			}
			n := started.Add(1)
			rl.add(strings.Join(hs, "\n"), "")
			if n == 1 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
				}
			}
			if h := agent.RunHooksFromContext(ctx); h != nil && h.DrainSteering != nil {
				for _, sm := range h.DrainSteering() {
					rl.add("STEERED:"+sm.Text, "")
				}
			}
			return &agent.Result{Text: "完成"}, nil
		},
	}
	return env, rl, release, &started
}

func gmsg(id int, sender int64, name, text string, replyTo int, op bool) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: routeGroup, ChatType: "supergroup",
		SenderID: sender, SenderName: name, Text: text, MsgID: id, ReplyToID: replyTo, IsOperator: op}
}

func waitUntil(t *testing.T, d time.Duration, f func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return f()
}

func startFirst(env *testEnv, m core.IncomingMessage) {
	m.Mentioned = true
	env.svc.OnMessage(m)
	env.svc.dispatchTurnBatch([]core.IncomingMessage{m}, env.svc.policy(m.AccountID, m.ChatID))
}

func sessionCount(env *testEnv) int {
	q := env.svc.queueFor("a1", routeGroup)
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.sessions)
}

func watermark(env *testEnv) int {
	return env.svc.getWatermark("a1", routeGroup)
}

func turnState(env *testEnv, id int) string {
	var st string
	_ = env.st.DB().QueryRow("SELECT turn_state FROM messages WHERE account_id='a1' AND chat_id=? AND tg_msg_id=? AND role='user'", routeGroup, id).Scan(&st)
	return st
}

func TestRunningSelectiveGroupOperatorReplyStartsNewSessionAfterDebounce(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string {
		if strings.Contains(state, "YB02") {
			return RouteActionNewSession
		}
		return RouteActionIgnore
	}}
	env, rl, release, started := setupRunningGroup(t, dec, 300*time.Millisecond, 5)
	defer close(release)

	// Another member says something (889), recorded in history.
	_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", 555, "皮爾卡松", "user", "好像是YB02", 889, 0, "", "", "")
	startFirst(env, gmsg(890, 7, "毛毛", "後台交收報表的帳號查詢改用精確搜尋", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		rows, _ := env.st.DB().Query("SELECT message FROM app_logs")
		for rows.Next() {
			var m string
			_ = rows.Scan(&m)
			t.Log("LOG", m)
		}
		t.Fatal("first job did not start")
	}

	// Operator replies to the other member, no @: must not be dropped.
	m892 := gmsg(892, 7, "毛毛", "幫我調閱YB02的AI識別紀錄 看一下為什麼有時候沒有識別到", 889, true)
	m892.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m892)
	time.Sleep(120 * time.Millisecond)
	if len(dec.snapshot()) != 0 {
		t.Fatal("router judged before the debounce window closed")
	}
	if started.Load() != 1 {
		t.Fatal("new session started before the debounce window closed")
	}
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 2 }) {
		t.Fatalf("operator reply to another member did not start a new session; states=%v", dec.snapshot())
	}
	st := dec.snapshot()
	if len(st) != 1 || !strings.Contains(st[0], "好像是YB02") || !strings.Contains(st[0], "操作者") {
		t.Fatalf("router state missing reply content or sender role: %v", st)
	}
	_ = rl
}

func TestRunningDebounceBatchesMessagesAndEdits(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string { return RouteActionNewSession }}
	env, _, release, started := setupRunningGroup(t, dec, 300*time.Millisecond, 5)
	defer close(release)
	startFirst(env, gmsg(900, 7, "毛毛", "第一件工作", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	m901 := gmsg(901, 7, "毛毛", "幫我查 A", 0, true)
	m901.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m901)
	time.Sleep(100 * time.Millisecond)
	m902 := gmsg(902, 7, "毛毛", "還有 B", 0, true)
	m902.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m902)
	time.Sleep(100 * time.Millisecond)
	e := gmsg(901, 7, "毛毛", "幫我查 A 的最新版本", 0, true)
	e.Mentioned = true
	e.Edited = true
	env.svc.OnEdit(e)
	if !waitUntil(t, 3*time.Second, func() bool { return len(dec.snapshot()) >= 1 }) {
		t.Fatal("batch was never routed")
	}
	time.Sleep(400 * time.Millisecond)
	st := dec.snapshot()
	if len(st) != 1 {
		t.Fatalf("expected one merged routing judgment, got %d: %v", len(st), st)
	}
	if !strings.Contains(st[0], "幫我查 A 的最新版本") || !strings.Contains(st[0], "還有 B") {
		t.Fatalf("batch missing edited text or second message: %s", st[0])
	}
	if !waitUntil(t, 2*time.Second, func() bool { return started.Load() >= 2 }) {
		t.Fatal("new session for the batch did not start")
	}
	if started.Load() != 2 {
		t.Fatalf("batch should start exactly one new session, started=%d", started.Load())
	}
}

func TestRunningSupplementInjectedAndMemberChatterJudgedByModel(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string {
		if strings.Contains(state, "補充一下桌號") {
			return RouteActionInject
		}
		return RouteActionIgnore
	}}
	env, rl, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	startFirst(env, gmsg(910, 7, "毛毛", "查桌台狀態", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	m911 := gmsg(911, 7, "毛毛", "補充一下桌號是 NP12", 0, true)
	m911.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m911)
	if !waitUntil(t, 3*time.Second, func() bool {
		q := env.svc.queueFor("a1", routeGroup)
		q.mu.Lock()
		defer q.mu.Unlock()
		for _, s := range q.sessions {
			s.mu.Lock()
			n := len(s.steering)
			s.mu.Unlock()
			if n > 0 {
				return true
			}
		}
		return false
	}) {
		t.Fatal("supplement was not injected")
	}
	// Non-operator off-topic message: goes to the model, which ignores it.
	env.svc.OnMessage(gmsg(912, 555, "皮爾卡松", "晚上吃什麼", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return len(dec.snapshot()) >= 2 }) {
		t.Fatalf("member message was not judged by the router model: %v", dec.snapshot())
	}
	if !waitUntil(t, 2*time.Second, func() bool { return turnState(env, 912) == "silent" }) {
		t.Fatal("model-ignored chatter should be marked silent")
	}
	if started.Load() != 1 {
		t.Fatalf("ignored chatter started a session: %d", started.Load())
	}
	close(release)
	_ = rl
}

func TestRoutingFailureDoesNotAdvanceWatermark(t *testing.T) {
	dec := &routeRecorder{err: context.DeadlineExceeded, answer: func(string) string { return "" }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	startFirst(env, gmsg(920, 7, "毛毛", "第一件工作", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	before := watermark(env)
	m921 := gmsg(921, 7, "毛毛", "幫我調閱YB02的紀錄", 0, true)
	m921.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m921)
	if !waitUntil(t, 3*time.Second, func() bool { return len(dec.snapshot()) >= 1 }) {
		t.Fatal("router was not called")
	}
	time.Sleep(100 * time.Millisecond)
	// A later message that is handled must not drag the watermark past 921.
	if got := watermark(env); got >= 921 {
		t.Fatalf("watermark advanced past unrouted message: before=%d now=%d", before, got)
	}
	if turnState(env, 921) == "silent" {
		t.Fatal("unrouted message marked silent")
	}
	env.svc.advanceWatermark("a1", routeGroup, 925)
	if got := watermark(env); got >= 921 {
		t.Fatalf("later advance skipped held message: %d", got)
	}
}

func TestLongToolInjectFallsBackToNewSession(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string { return RouteActionInject }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	startFirst(env, gmsg(930, 7, "毛毛", "第一件工作", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	q := env.svc.queueFor("a1", routeGroup)
	q.mu.Lock()
	sess := q.sessions[0]
	q.mu.Unlock()
	sess.setCurrentTool("cursor_task")
	m931 := gmsg(931, 7, "毛毛", "幫我調閱YB02的AI識別紀錄", 0, true)
	m931.Mentioned = true // operator follow-up addressed to the bot
	env.svc.OnMessage(m931)
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 2 }) {
		t.Fatal("standalone message was not moved to a new session while cursor_task ran")
	}
	// Pure supplement stays queued for injection and the sender is told.
	env.svc.OnMessage(gmsg(932, 42, "Alice", "補充一下是昨天的", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool {
		env.bridge.mu.Lock()
		defer env.bridge.mu.Unlock()
		for _, s := range env.bridge.sent {
			if strings.Contains(s, supplementWaitNotice) {
				return true
			}
		}
		return false
	}) {
		t.Fatal("supplement waiting notice not sent")
	}
	if started.Load() != 2 {
		t.Fatalf("pure supplement should not start a session, started=%d", started.Load())
	}
}

func TestConcurrencyCapQueuesAndNotifies(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string { return RouteActionNewSession }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 1)
	defer close(release)
	startFirst(env, gmsg(940, 7, "毛毛", "第一件工作", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	env.svc.OnMessage(gmsg(941, 7, "毛毛", "幫我調閱YB02的AI識別紀錄", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool {
		env.bridge.mu.Lock()
		defer env.bridge.mu.Unlock()
		for _, s := range env.bridge.sent {
			if strings.Contains(s, queuedBehindCapNotice) {
				return true
			}
		}
		return false
	}) {
		t.Fatal("queue notice not sent when concurrency cap reached")
	}
	q := env.svc.queueFor("a1", routeGroup)
	q.mu.Lock()
	n := len(q.queuedTurns)
	q.mu.Unlock()
	if n != 1 {
		t.Fatalf("expected 1 queued turn, got %d", n)
	}
}

func TestIdleDebounceStillApplies(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string { return RouteActionNewSession }}
	env, _, release, started := setupRunningGroup(t, dec, 300*time.Millisecond, 5)
	defer close(release)
	// Idle chat, realtime so the message is debounced rather than left for the sampler.
	_, _ = env.st.DB().Exec("UPDATE chat_policies SET sampling_mode='realtime' WHERE chat_id=?", routeGroup)
	im := gmsg(950, 7, "毛毛", "閒置時的訊息", 0, true)
	im.Mentioned = true
	env.svc.OnMessage(im)
	time.Sleep(120 * time.Millisecond)
	if started.Load() != 0 {
		t.Fatal("idle message ran before debounce window closed")
	}
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("idle message did not run after debounce")
	}
}
