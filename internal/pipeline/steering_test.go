package pipeline

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/memory"
	"tgagent/internal/store"
)

// waitSteeringBuffered waits until the debounce window closed and n messages
// were injected into a running session of the chat.
func waitSteeringBuffered(t *testing.T, svc *Service, accountID string, chatID int64, n int) {
	t.Helper()
	q := svc.queueFor(accountID, chatID)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c := 0
		q.mu.Lock()
		for _, sess := range q.sessions {
			sess.mu.Lock()
			c += len(sess.steering)
			sess.mu.Unlock()
		}
		q.mu.Unlock()
		if c >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("steering message was not injected after the debounce window")
}

type steeringFakeRunner struct {
	mu      sync.Mutex
	onRun   func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error)
	calls   int
}

func (f *steeringFakeRunner) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	fn := f.onRun
	f.mu.Unlock()
	return fn(ctx, n, history)
}

func (f *steeringFakeRunner) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	return "reply", nil
}

func TestMidTurnSteeringAndUnreadRequeue(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/steer.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mem := memory.New(st)

	_, err = st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,base_url,model,api_key_enc,temperature,max_tokens,created_at)
		VALUES('p1','p1','openai','http://127.0.0.1','fake','',0.2,1024,'2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,created_at,updated_at)
		VALUES('a1','bot','helpful',100,'p1','p1',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,created_at)
		VALUES('a1',100,1,1,0,'','2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}

	inRun := make(chan struct{})
	releaseRun := make(chan struct{})
	secondRunDone := make(chan []*agent.Message, 1)

	var drainMu sync.Mutex
	var drainedMsgs []agent.SteeringMessage
	turn1Done := make(chan struct{})
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if call == 1 {
			close(inRun)
			<-releaseRun
			// Drain mid-turn steering from context hooks.
			// Use a real DrainSteering call via a small helper:
			if h := agent.RunHooksFromContext(ctx); h != nil && h.DrainSteering != nil {
				drainMu.Lock()
				drainedMsgs = h.DrainSteering()
				drainMu.Unlock()
			}
			close(turn1Done)
			return &agent.Result{Text: "turn 1 done"}, nil
		}
		secondRunDone <- history
		return &agent.Result{Text: "turn 2 done"}, nil
	}

	svc := &Service{
		Store:    st,
		Memory:   mem,
		Runner:   fr,
		Decision: &decision.Service{Store: st, Override: &choiceDecider{choice: func(string) string { return RouteActionInject }}},
		Pacing:   &PacingConfig{},
		Debounce: &DebounceConfig{Min: 1 * time.Millisecond, Max: 2 * time.Millisecond},
	}

	// Send initial message to start turn 1.
	svc.OnMessage(core.IncomingMessage{
		AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "start task", MsgID: 1, IsOperator: true,
	})
	select {
	case <-inRun:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}

	// Send steering message while turn 1 is running.
	svc.OnMessage(core.IncomingMessage{
		AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "change focus to B", MsgID: 2, IsOperator: true,
	})
	waitSteeringBuffered(t, svc, "a1", 100, 1)
	close(releaseRun)

	select {
	case <-turn1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn 1 to finish")
	}
	time.Sleep(20 * time.Millisecond)
	drainMu.Lock()
	gotDrained := append([]agent.SteeringMessage(nil), drainedMsgs...)
	drainMu.Unlock()
	if len(gotDrained) != 1 || gotDrained[0].Text != "change focus to B" {
		t.Fatalf("expected steering message to be drained mid-turn, got %+v", gotDrained)
	}

	// Verify raw user text was stored cleanly in memory (no <system-reminder> wrapper).
	recs, err := mem.Recent("a1", 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundRaw := false
	for _, r := range recs {
		if strings.Contains(r.Content, "<system-reminder>") {
			t.Fatalf("memory should not contain <system-reminder> wrapper: %q", r.Content)
		}
		if r.Content == "change focus to B" {
			foundRaw = true
		}
	}
	if !foundRaw {
		t.Fatalf("expected raw steering message in memory, recs=%+v", recs)
	}

	// Now test unread steering message left when a run finishes is NEVER dropped.
	inRun2 := make(chan struct{})
	releaseRun2 := make(chan struct{})
	gotTurn3 := make(chan struct{}, 1)
	fr.mu.Lock()
	fr.calls = 0
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if call == 1 {
			close(inRun2)
			<-releaseRun2
			// Intentionally do NOT drain steering (simulating final answer already generated).
			return &agent.Result{Text: "turn A done"}, nil
		}
		select {
		case gotTurn3 <- struct{}{}:
		default:
		}
		return &agent.Result{Text: "turn B handled unread"}, nil
	}
	fr.mu.Unlock()

	svc.OnMessage(core.IncomingMessage{
		AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "run A", MsgID: 3, IsOperator: true,
	})
	select {
	case <-inRun2:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for run A")
	}
	svc.OnMessage(core.IncomingMessage{
		AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Text: "late message", MsgID: 4, IsOperator: true,
	})
	close(releaseRun2)

	select {
	case <-gotTurn3:
	case <-time.After(3 * time.Second):
		t.Fatal("unread steering message was dropped instead of triggering next turn")
	}
}
