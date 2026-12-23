package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

// typingSpyBridge counts typing actions and records the order of typing,
// sends and edits.
type typingSpyBridge struct {
	editSpyBridge
	tmu       sync.Mutex
	typings   int
	order     []string
	typingErr error
	typingFn  func(ctx context.Context) error
}

func (b *typingSpyBridge) SendTyping(ctx context.Context, chatID int64) error {
	b.tmu.Lock()
	fn := b.typingFn
	b.tmu.Unlock()
	if fn != nil {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	b.typings++
	b.order = append(b.order, "typing")
	return b.typingErr
}

func (b *typingSpyBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	id, err := b.editSpyBridge.SendText(ctx, chatID, text, replyTo)
	b.tmu.Lock()
	b.order = append(b.order, "send:"+text)
	b.tmu.Unlock()
	return id, err
}

func (b *typingSpyBridge) EditText(ctx context.Context, chatID int64, msgID int, text string) error {
	err := b.editSpyBridge.EditText(ctx, chatID, msgID, text)
	b.tmu.Lock()
	b.order = append(b.order, "edit:"+text)
	b.tmu.Unlock()
	return err
}

func (b *typingSpyBridge) count() int {
	b.tmu.Lock()
	defer b.tmu.Unlock()
	return b.typings
}

func (b *typingSpyBridge) events() []string {
	b.tmu.Lock()
	defer b.tmu.Unlock()
	return append([]string(nil), b.order...)
}

func shortTypingRefresh(t *testing.T, d time.Duration) {
	t.Helper()
	old := typingRefreshEvery
	typingRefreshEvery = d
	t.Cleanup(func() { typingRefreshEvery = old })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func chatMsg(text string, id int) core.IncomingMessage {
	m := operatorMsg(text)
	m.MsgID = id
	return m
}

func TestTypingShownWhileThinkingAndStopsAfterReply(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	env := newTestEnv(t)
	spy := &typingSpyBridge{}
	useBridge(env, spy)
	entered := make(chan struct{})
	release := make(chan struct{})
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		close(entered)
		<-release
		return &agent.Result{Text: "看好了，沒問題"}, nil
	}
	done := make(chan struct{})
	go func() {
		env.svc.process([]core.IncomingMessage{chatMsg("幫我看一下", 11)}, chatPolicy{Found: true, Accepted: true})
		close(done)
	}()
	<-entered
	// Model is blocked: typing must already be shown and keep refreshing
	// before any reply exists.
	waitFor(t, "refreshed typing during model call", func() bool { return spy.count() >= 3 })
	if n := len(spy.editSpyBridge.sends); n != 0 {
		t.Fatalf("reply sent while model blocked: %d", n)
	}
	close(release)
	<-done
	if len(spy.editSpyBridge.sends) != 1 {
		t.Fatalf("want 1 reply, got %+v", spy.editSpyBridge.sends)
	}
	after := spy.count()
	time.Sleep(150 * time.Millisecond)
	if got := spy.count(); got != after {
		t.Fatalf("typing continued after reply: %d -> %d", after, got)
	}
	ev := spy.events()
	if ev[len(ev)-1] != "send:看好了，沒問題" {
		t.Fatalf("typing after final send: %v", ev)
	}
}

func TestTypingStopsWhenTurnEndsWithoutReply(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	for _, tc := range []struct {
		name string
		run  func(call int, history []*agent.Message) (*agent.Result, error)
	}{
		{"empty reply", func(int, []*agent.Message) (*agent.Result, error) { return &agent.Result{Text: ""}, nil }},
		{"run error", func(int, []*agent.Message) (*agent.Result, error) { return nil, errors.New("boom") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			spy := &typingSpyBridge{}
			useBridge(env, spy)
			env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
				time.Sleep(80 * time.Millisecond)
				return tc.run(call, history)
			}
			env.svc.process([]core.IncomingMessage{chatMsg("嗯", 12)}, chatPolicy{Found: true, Accepted: true})
			if spy.count() < 2 {
				t.Fatalf("typing not refreshed during turn: %d", spy.count())
			}
			after := spy.count()
			time.Sleep(150 * time.Millisecond)
			if got := spy.count(); got != after {
				t.Fatalf("typing continued after turn end: %d -> %d", after, got)
			}
		})
	}
}

func TestNoTypingWhenSelectiveTurnDoesNotReply(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	env := newTestEnv(t)
	spy := &typingSpyBridge{}
	useBridge(env, spy)
	msg := core.IncomingMessage{AccountID: "a1", ChatID: -100555, ChatType: "supergroup",
		SenderID: 9, SenderName: "someone", Text: "大家晚安", MsgID: 3, At: time.Now()}
	env.svc.process([]core.IncomingMessage{msg}, chatPolicy{Found: true, Accepted: true, Selective: true})
	time.Sleep(80 * time.Millisecond)
	if spy.count() != 0 || env.runner.runCalls != 0 {
		t.Fatalf("skipped selective turn typed: typing=%d runs=%d", spy.count(), env.runner.runCalls)
	}
}

func TestNoTypingForRoutineOrSyntheticRuns(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	env := newTestEnv(t)
	spy := &typingSpyBridge{}
	useBridge(env, spy)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		time.Sleep(80 * time.Millisecond)
		return &agent.Result{Text: "排程回報"}, nil
	}
	r, _ := env.sched.Create("a1", "job", "routine", "do", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *r); err != nil {
		t.Fatal(err)
	}
	acct, _ := env.svc.LoadAccount("a1")
	profile, _ := env.svc.LoadProfile("p1")
	// Incoming message without a Telegram id (e.g. button/secret events):
	// not paced before, so no refresher either.
	_, _ = env.svc.runAgent(context.Background(), acct, profile, operatorMsg("x"), chatPolicy{}, runOptions{initiator: "operator"})
	time.Sleep(80 * time.Millisecond)
	if spy.count() != 0 {
		t.Fatalf("unattended/synthetic run typed: %d", spy.count())
	}
}

func TestTypingContinuesUntilProgressEditedIntoFinal(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	env := newTestEnv(t)
	spy := &typingSpyBridge{}
	useBridge(env, spy)
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, toolList []agent.Tool) (*agent.Result, error) {
			h := agent.RunHooksFromContext(ctx)
			if h != nil && h.OnProgressText != nil {
				h.OnProgressText(ctx, "我幫你看一下 log")
			}
			time.Sleep(100 * time.Millisecond)
			return &agent.Result{Text: "查完了，服務正常。", ToolCalls: 1}, nil
		},
	}
	env.svc.process([]core.IncomingMessage{chatMsg("查一下", 13)}, chatPolicy{Found: true, Accepted: true})
	ev := spy.events()
	progIdx, finalIdx, typingAfterProgress := -1, -1, 0
	for i, e := range ev {
		switch {
		case e == "send:我幫你看一下 log":
			progIdx = i
		case e == "edit:查完了，服務正常。":
			finalIdx = i
		case e == "typing" && progIdx >= 0 && finalIdx < 0:
			typingAfterProgress++
		}
	}
	if progIdx < 0 || finalIdx < 0 {
		t.Fatalf("progress/final edit missing: %v", ev)
	}
	if typingAfterProgress == 0 {
		t.Fatalf("typing did not continue between progress and final edit: %v", ev)
	}
	for _, e := range ev[finalIdx+1:] {
		if e == "typing" {
			t.Fatalf("typing after final edit: %v", ev)
		}
	}
}

func TestTypingErrorsAndHangsNeverBlockTurn(t *testing.T) {
	shortTypingRefresh(t, 20*time.Millisecond)
	env := newTestEnv(t)
	spy := &typingSpyBridge{typingErr: errors.New("FLOOD_WAIT")}
	useBridge(env, spy)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "好"}, nil
	}
	env.svc.process([]core.IncomingMessage{chatMsg("在嗎", 14)}, chatPolicy{Found: true, Accepted: true})
	if len(spy.editSpyBridge.sends) != 1 {
		t.Fatalf("typing error blocked reply: %+v", spy.editSpyBridge.sends)
	}

	// A typing call that ignores nothing but blocks until its ctx ends
	// must not hold up the reply beyond the send timeout; here it returns
	// as soon as the refresher is stopped.
	env2 := newTestEnv(t)
	spy2 := &typingSpyBridge{}
	spy2.typingFn = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	useBridge(env2, spy2)
	env2.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "好"}, nil
	}
	start := time.Now()
	env2.svc.process([]core.IncomingMessage{chatMsg("在嗎", 15)}, chatPolicy{Found: true, Accepted: true})
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("blocked typing call delayed turn: %v", d)
	}
	if len(spy2.editSpyBridge.sends) != 1 {
		t.Fatalf("blocked typing call prevented reply: %+v", spy2.editSpyBridge.sends)
	}
}

func TestRefresherSkipsExtraPreSendTypingDelay(t *testing.T) {
	env := newTestEnv(t)
	spy := &typingSpyBridge{}
	useBridge(env, spy)
	env.svc.Pacing = &PacingConfig{TypeMin: 600 * time.Millisecond, TypeMax: 600 * time.Millisecond}
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "好"}, nil
	}
	start := time.Now()
	env.svc.process([]core.IncomingMessage{chatMsg("在嗎", 16)}, chatPolicy{Found: true, Accepted: true})
	if d := time.Since(start); d >= 500*time.Millisecond {
		t.Fatalf("extra pre-send typing delay still applied: %v", d)
	}
}
