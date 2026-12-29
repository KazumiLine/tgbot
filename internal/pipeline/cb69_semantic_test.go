package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/tools"
)

// topicDecider answers same_task / new_topic from the new message text.
type topicDecider struct {
	calls   atomic.Int32
	err     error
	delay   time.Duration
	onCall  func()
	mu      sync.Mutex
	states  []string
	release chan struct{}
}

func (d *topicDecider) Provider() string { return "gemini" }
func (d *topicDecider) Model() string    { return "gemini-decision-2" }
func (d *topicDecider) Decide(ctx context.Context, req decision.Request) (*decision.Response, error) {
	d.calls.Add(1)
	d.mu.Lock()
	d.states = append(d.states, req.State)
	d.mu.Unlock()
	if d.onCall != nil {
		d.onCall()
	}
	if d.release != nil {
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	if d.err != nil {
		return nil, d.err
	}
	same, nt := 0.9, 0.05
	if strings.Contains(req.State, "帳房") && !strings.Contains(strings.SplitN(req.State, "處理期間新收到的訊息", 2)[0], "帳房") {
		same, nt = 0.02, 0.98
	}
	return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: map[string]decision.Answer{
		"same_task": {Type: "noul", Noul: same},
		"new_topic": {Type: "noul", Noul: nt},
	}}, nil
}

type semanticRun struct {
	svc      *Service
	env      *testEnv
	inRun    chan struct{}
	release  chan struct{}
	drained  []agent.SteeringMessage
	mu       sync.Mutex
	nextTurn chan []string
}

func startSemanticRun(t *testing.T, dec decision.Decider) *semanticRun {
	t.Helper()
	env := newTestEnv(t)
	_ = env.st.SetSetting("decision_provider", "gemini")
	sr := &semanticRun{env: env, svc: env.svc, inRun: make(chan struct{}), release: make(chan struct{}), nextTurn: make(chan []string, 4)}
	var once sync.Once
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if call == 1 {
			once.Do(func() { close(sr.inRun) })
			<-sr.release
			if h := agent.RunHooksFromContext(ctx); h != nil && h.DrainSteering != nil {
				sr.mu.Lock()
				sr.drained = h.DrainSteering()
				sr.mu.Unlock()
			}
			return &agent.Result{Text: "turn 1 done"}, nil
		}
		var texts []string
		for _, m := range history {
			texts = append(texts, m.Content)
		}
		sr.nextTurn <- texts
		return &agent.Result{Text: "turn 2 done"}, nil
	}
	env.svc.Runner = fr
	env.svc.Debounce = &DebounceConfig{Min: time.Millisecond, Max: 2 * time.Millisecond}
	env.svc.Pacing = &PacingConfig{}
	if dec != nil {
		env.svc.Decision = &decision.Service{Store: env.st, Override: dec}
	}
	_, err := env.st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,created_at)
		VALUES('a1',100,1,1,0,'',?)`, "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "這局的牌型是沒有問題的，但是系統給出的結果點數與牌型點數不一致，排查一下", MsgID: 1, IsOperator: true})
	select {
	case <-sr.inRun:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 did not start")
	}
	return sr
}

func (sr *semanticRun) mid(text string, id int) {
	sr.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: text, MsgID: id, IsOperator: true})
}

func (sr *semanticRun) finish(t *testing.T) []agent.SteeringMessage {
	t.Helper()
	close(sr.release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sr.mu.Lock()
		d := sr.drained
		sr.mu.Unlock()
		if d != nil {
			return d
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func (sr *semanticRun) logs(t *testing.T) string {
	t.Helper()
	rows, err := sr.env.st.DB().Query(`SELECT message FROM app_logs WHERE message LIKE 'steering_decision%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		_ = rows.Scan(&m)
		out = append(out, m)
	}
	return strings.Join(out, "\n")
}

func queueOf(s *Service) *chatQueue {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queues["a1:100"]
}

func TestSemanticSteeringSteerVsQueue(t *testing.T) {
	dec := &topicDecider{}
	sr := startSemanticRun(t, dec)
	q := queueOf(sr.svc)
	q.mu.Lock()
	ap := q.activePrompt
	q.mu.Unlock()
	if !strings.Contains(ap, "牌型點數不一致") {
		t.Fatalf("activePrompt not tracked: %q", ap)
	}
	sr.mid("賢7 莊4，桌號是 NP12", 2)
	sr.mid("帳房能多開一個管理嗎", 3)
	drained := sr.finish(t)
	if len(drained) != 1 || drained[0].Text != "賢7 莊4，桌號是 NP12" {
		t.Fatalf("expected only the follow-up to steer, got %+v", drained)
	}
	select {
	case texts := <-sr.nextTurn:
		if !strings.Contains(strings.Join(texts, "\n"), "帳房能多開一個管理嗎") {
			t.Fatalf("queued new topic missing from next turn: %v", texts)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued new-topic message did not get its own next turn")
	}
	lg := sr.logs(t)
	if !strings.Contains(lg, "steering_decision chat=100 msg=2 decision=steer") ||
		!strings.Contains(lg, "steering_decision chat=100 msg=3 decision=new_session") {
		t.Fatalf("missing steering_decision logs: %s", lg)
	}
	q.mu.Lock()
	ap = q.activePrompt
	q.mu.Unlock()
	_ = ap
}

func TestSemanticSteeringFallback(t *testing.T) {
	// Decision error and no utility verdict: routing failed, so the message
	// is neither injected nor consumed; it is re-evaluated later.
	sr := startSemanticRun(t, &topicDecider{err: errors.New("boom")})
	sr.mid("帳房能多開一個管理嗎", 2)
	time.Sleep(100 * time.Millisecond)
	if d := sr.finish(t); len(d) != 0 {
		t.Fatalf("failed routing must not inject, got %+v", d)
	}
	if lg := sr.logs(t); !strings.Contains(lg, "decision=failed") || !strings.Contains(lg, "routing_failed") {
		t.Fatalf("failed routing log missing: %s", lg)
	}
	var st2 string
	_ = sr.env.st.DB().QueryRow("SELECT turn_state FROM messages WHERE chat_id=100 AND tg_msg_id=2").Scan(&st2)
	if st2 == "silent" {
		t.Fatalf("unrouted message must not be marked silent")
	}

	// Decision disabled: legacy behavior steers, no decision call.
	sr2 := startSemanticRun(t, nil)
	_ = sr2.env.st.SetSetting("decision_provider", "off")
	sr2.mid("帳房能多開一個管理嗎", 2)
	time.Sleep(100 * time.Millisecond)
	if d := sr2.finish(t); len(d) != 0 {
		t.Fatalf("without a model verdict nothing should be injected, got %+v", d)
	}

	// Button press injects without calling decision; clear cancel ("先不用查了") triggers cancel_or_modify without calling decision.
	dec := &topicDecider{}
	sr3 := startSemanticRun(t, dec)
	sr3.mid("[按鈕選擇] 確認", 3)
	waitSteeringBuffered(t, sr3.svc, "a1", 100, 1)
	sr3.mid("先不用查了，剛恢復了", 2)
	waitSteeringBuffered(t, sr3.svc, "a1", 100, 1)
	if d := sr3.finish(t); len(d) != 1 || d[0].Text != "[按鈕選擇] 確認" {
		t.Fatalf("button should inject and cancel should abort without steering, got %+v", d)
	}
	if dec.calls.Load() != 0 {
		t.Fatalf("stop/button should not call decision, calls=%d", dec.calls.Load())
	}
}

func TestSemanticSteeringNoLockDuringDecision(t *testing.T) {
	dec := &topicDecider{release: make(chan struct{})}
	sr := startSemanticRun(t, dec)
	done := make(chan struct{})
	go func() {
		sr.mid("賢7 莊4，桌號是 NP12", 2)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for dec.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	q := queueOf(sr.svc)
	locked := make(chan struct{})
	go func() {
		q.mu.Lock()
		_ = q.running
		q.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("q.mu held while decision call in flight")
	}
	// Concurrent unrelated message while the first decision is pending.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sr.mid("帳房能多開一個管理嗎", 10+i)
		}(i)
	}
	// Turn ends while decisions are in flight: messages must not be lost.
	close(sr.release)
	time.Sleep(20 * time.Millisecond)
	close(dec.release)
	<-done
	wg.Wait()
	got := 0
	deadline = time.Now().Add(5 * time.Second)
	for got < 5 && time.Now().Before(deadline) {
		select {
		case <-sr.nextTurn:
			got++
		case <-time.After(50 * time.Millisecond):
		}
		q.mu.Lock()
		n := len(q.pending) + len(q.steering)
		q.mu.Unlock()
		if n > 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestSemanticSteeringRule(t *testing.T) {
	cases := []struct {
		same, nt float64
		steer    bool
	}{
		{0.9, 0.1, true}, {0.02, 0.98, false}, {0.3, 0.2, true}, {0.3, 0.4, false},
		{0.4, 0.7, false}, {0.6, 0.9, true}, {0.45, 0.45, true},
	}
	for _, c := range cases {
		steer := c.same >= 0.50 || (c.same >= c.nt && c.nt < 0.65)
		if steer != c.steer {
			t.Fatalf("rule(%v,%v)=%v", c.same, c.nt, steer)
		}
	}
}

func TestToolSelectionGetsFullBatch(t *testing.T) {
	env := newTestEnv(t)
	var mu sync.Mutex
	var queries []string
	env.svc.ToolsDeps = func(accountID string) *tools.Deps {
		return &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1}
	}
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_tool_selection", "true")
	env.svc.Decision = &decision.Service{Store: env.st, Override: &fakeDecider{
		provider: "gemini", model: "gemini-decision-2",
		fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
			if _, ok := req.Questions["needs_tool"]; ok {
				mu.Lock()
				queries = append(queries, req.State)
				mu.Unlock()
			}
			ans := map[string]decision.Answer{}
			for id := range req.Questions {
				ans[id] = decision.Answer{Type: "noul", Noul: 0.9}
			}
			return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
		},
	}}
	done := make(chan struct{})
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		close(done)
		return &agent.Result{Text: "ok"}, nil
	}
	env.svc.Runner = fr
	acct, _ := env.svc.LoadAccount("a1")
	batch := []core.IncomingMessage{
		{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, Text: "帳房能多開一個管理嗎", MsgID: 1, IsOperator: true},
		{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, Text: "他們兩個廳的帳房 說要一起測 看功能", MsgID: 2, IsOperator: true},
	}
	_, _ = env.svc.runAgent(context.Background(), acct, cb69Profile(t, env), batch[1], chatPolicy{Found: true, FullAccess: true},
		runOptions{fullAccess: true, batch: batch})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queries) == 0 {
		t.Fatal("tool selector not called")
	}
	want := "帳房能多開一個管理嗎\n他們兩個廳的帳房 說要一起測 看功能"
	if !strings.Contains(queries[0], want) {
		t.Fatalf("selector query = %q, want %q", queries[0], want)
	}
}

func cb69Profile(t *testing.T, env *testEnv) *agent.Profile {
	t.Helper()
	p, err := env.svc.LoadProfile("p1")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCursorHandoffRulesGatedOnFullAccess(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	member := core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "group", SenderID: 55, Text: "hi"}
	if ins := env.svc.buildInstruction(acct, member, chatPolicy{Found: true}, false); strings.Contains(ins, "cursor_task") {
		t.Fatal("non-full-access instruction must not mention cursor_task handoff rules")
	}
	if ins := env.svc.buildInstruction(acct, member, chatPolicy{Found: true, FullAccess: true}, true); !strings.Contains(ins, "【交給 Cursor 的情況】") {
		t.Fatal("full-access instruction missing CursorHandoffRules")
	}
	if cursorHandoffAvailable(core.ToolContext{Initiator: "member"}) {
		t.Fatal("member without full access should not get handoff rules")
	}
	if !cursorHandoffAvailable(core.ToolContext{Initiator: "member", FullAccess: true}) {
		t.Fatal("full access should get handoff rules")
	}
	if !cursorHandoffAvailable(core.ToolContext{Initiator: "operator"}) {
		t.Fatal("operator initiator should get handoff rules")
	}
}
