package pipeline

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
)

func TestDefaultDebounceIsRandom10To20s(t *testing.T) {
	if DefaultDebounce.Min != 10*time.Second || DefaultDebounce.Max != 20*time.Second {
		t.Fatalf("DefaultDebounce = %+v, want 10s-20s", DefaultDebounce)
	}
	svc := &Service{Debounce: &DefaultDebounce} // production values, even under go test
	seen := map[time.Duration]bool{}
	for i := 0; i < 500; i++ {
		d := svc.debounceDelay()
		if d < 10*time.Second || d > 20*time.Second {
			t.Fatalf("debounce delay %v outside [10s,20s]", d)
		}
		seen[d] = true
	}
	if len(seen) < 10 {
		t.Fatalf("debounce delay barely varies: %d distinct values", len(seen))
	}
	// Under go test the default (unset) window is zero so tests stay fast.
	if d := (&Service{}).debounceDelay(); d != 0 {
		t.Fatalf("test-mode debounce = %v, want 0", d)
	}
}

// histRecorder captures the history handed to the runner.
type histRecorder struct {
	mu      sync.Mutex
	hist    string
	runs    int
	ignores bool
	gens    int
}

func (h *histRecorder) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs++
	var sb strings.Builder
	for _, m := range history {
		sb.WriteString(m.Content)
		for _, part := range m.UserInputMultiContent {
			sb.WriteString(part.Text)
		}
		sb.WriteString("\n")
	}
	h.hist = sb.String()
	return &agent.Result{Text: "ok"}, nil
}

func (h *histRecorder) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gens++
	if h.ignores {
		return "ignore", nil
	}
	return "reply", nil
}

func TestMultiSpeakerBatchInjectsAllCardsWithoutPrivateLeak(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	for _, p := range []struct {
		id         int64
		name, role string
	}{{42, "Alice", "老闆"}, {43, "Bob", "主管"}, {44, "Carol", "前端工程師"}, {7, "op", "系統管理員"}} {
		if _, err := mem.UpsertPerson("a1", p.id, memory.PersonPatch{DisplayName: ptr(p.name), Role: ptr(p.role),
			PrivateNotes: ptr("SECRET-" + p.name)}, "operator:7"); err != nil {
			t.Fatal(err)
		}
	}
	rec := &histRecorder{}
	env.svc.Runner = rec
	g := func(id int64, name, text string, mid int) core.IncomingMessage {
		m := core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "group", SenderID: id, SenderName: name,
			Text: text, MsgID: mid, IsOperator: id == 7}
		_ = mem.RecordWithMeta(m.AccountID, m.ChatID, m.ChatType, m.SenderID, m.SenderName, "user", m.Text, m.MsgID, 0, "", "", "")
		return m
	}
	batch := []core.IncomingMessage{g(42, "Alice", "a", 1), g(43, "Bob", "b", 2), g(42, "Alice", "again", 3), g(44, "Carol", "c", 4)}
	env.svc.process(batch, chatPolicy{Found: true, Accepted: true})
	if rec.runs != 1 {
		t.Fatalf("runs=%d", rec.runs)
	}
	for _, id := range []string{"tg_user_id=42", "tg_user_id=43", "tg_user_id=44"} {
		if n := strings.Count(rec.hist, id+" "); n != 1 {
			t.Errorf("%s appears %d times in history: %q", id, n, rec.hist)
		}
	}
	if strings.Contains(rec.hist, "SECRET-") {
		t.Fatalf("private_notes leaked in group batch: %q", rec.hist)
	}

	// Operator speaks in the group batch: still no private notes.
	rec.hist = ""
	env.svc.process([]core.IncomingMessage{g(7, "op", "x", 5), g(43, "Bob", "y", 6)}, chatPolicy{Found: true, Accepted: true})
	if !strings.Contains(rec.hist, "tg_user_id=7 ") || !strings.Contains(rec.hist, "tg_user_id=43 ") {
		t.Fatalf("operator+member batch missing cards: %q", rec.hist)
	}
	if strings.Contains(rec.hist, "SECRET-") {
		t.Fatalf("private_notes leaked in operator group batch: %q", rec.hist)
	}

	// Operator private DM batch keeps private notes (existing rule).
	acct, _ := env.svc.LoadAccount("a1")
	dm := core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private", SenderID: 7, SenderName: "op", IsOperator: true}
	var sb strings.Builder
	for _, m := range env.svc.buildHistoryBatch(context.Background(), acct, dm, []core.IncomingMessage{dm}) {
		sb.WriteString(m.Content)
	}
	if !strings.Contains(sb.String(), "SECRET-op") {
		t.Fatalf("operator private DM should include private notes: %q", sb.String())
	}
}

func TestOperatorInBatchDoesNotBypassSelective(t *testing.T) {
	env := newTestEnv(t)
	rec := &histRecorder{ignores: true}
	env.svc.Runner = rec
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}
	op := core.IncomingMessage{AccountID: "a1", ChatID: -200, ChatType: "group", SenderID: 7, SenderName: "op", Text: "看一下", MsgID: 1, IsOperator: true}
	member := core.IncomingMessage{AccountID: "a1", ChatID: -200, ChatType: "group", SenderID: 42, SenderName: "Alice", Text: "哈哈", MsgID: 2}

	// Member-only batch in a selective group without configured reply
	// conditions: ignored by default, no judge call, no run.
	env.svc.process([]core.IncomingMessage{member}, pol)
	if rec.runs != 0 || rec.gens != 0 {
		t.Fatalf("member-only selective: runs=%d gens=%d", rec.runs, rec.gens)
	}
	// Operator messages that do not address the bot are context only; once
	// the operator joined the discussion the batch stays silent without a run.
	pol.SelectiveConditions = "有人請助理幫忙"
	env.svc.process([]core.IncomingMessage{op, member}, pol)
	if rec.runs != 0 {
		t.Fatalf("operator-in-batch selective: runs=%d gens=%d", rec.runs, rec.gens)
	}

	// Non-operator group with pol.FullAccess=false stays member-initiated.
	if batchHasOperator([]core.IncomingMessage{member}) {
		t.Fatal("member batch reported operator")
	}
}
