package pipeline

import (
	"context"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/store"
)

type readCall struct {
	chatID int64
	maxID  int
	at     time.Time
}

type readSpyBridge struct {
	fakeBridge
	mu    sync.Mutex
	reads []readCall
}

func (b *readSpyBridge) MarkRead(ctx context.Context, chatID int64, maxID int) error {
	b.mu.Lock()
	b.reads = append(b.reads, readCall{chatID, maxID, time.Now()})
	b.mu.Unlock()
	return nil
}

func (b *readSpyBridge) snapshot() []readCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]readCall(nil), b.reads...)
}

func waitReads(b *readSpyBridge, n int, timeout time.Duration) []readCall {
	deadline := time.Now().Add(timeout)
	for {
		r := b.snapshot()
		if len(r) >= n || time.Now().After(deadline) {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPromptReadReceiptBeforeDebounce(t *testing.T) {
	env := newTestEnv(t)
	rb := &readSpyBridge{}
	useBridge(env, rb)
	t.Cleanup(env.svc.CloseReadReceipts)
	// Long debounce window: the receipt must arrive well before it ends.
	env.svc.Debounce = &DebounceConfig{Min: 3 * time.Second, Max: 3 * time.Second}
	env.svc.ReadReceipt = &ReadReceiptConfig{Min: 20 * time.Millisecond, Max: 40 * time.Millisecond, Timeout: time.Second}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,full_access,selective,created_at)
		VALUES('cp1','a1',555,'private',1,0,0,?)`, store.Now())

	start := time.Now()
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: 555, ChatType: "private",
		SenderID: 555, SenderName: "member", Text: "在嗎", MsgID: 101, At: time.Now()})
	reads := waitReads(rb, 1, 2*time.Second)
	if len(reads) == 0 {
		t.Fatal("no read receipt on receipt")
	}
	if reads[0].chatID != 555 || reads[0].maxID != 101 {
		t.Fatalf("unexpected read: %+v", reads[0])
	}
	if d := reads[0].at.Sub(start); d > time.Second {
		t.Fatalf("read receipt too late: %v", d)
	}
	env.runner.mu.Lock()
	ran := env.runner.runCalls
	env.runner.mu.Unlock()
	if ran > 0 {
		t.Fatal("agent ran before debounce finished")
	}
}

func TestPromptReadReceiptSkipsUnacceptedAndSelf(t *testing.T) {
	env := newTestEnv(t)
	rb := &readSpyBridge{}
	useBridge(env, rb)
	t.Cleanup(env.svc.CloseReadReceipts)
	env.svc.ReadReceipt = &ReadReceiptConfig{Timeout: time.Second}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,full_access,selective,created_at)
		VALUES('cp2','a1',-777,'group',0,0,0,?)`, store.Now())
	_, _ = env.st.DB().Exec(`UPDATE accounts SET tg_user_id=99 WHERE id='a1'`)

	// Unaccepted group from a non-operator.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: -777, ChatType: "group",
		SenderID: 12, SenderName: "x", Text: "hi", MsgID: 5, At: time.Now()})
	// Unknown chat (no policy) from a non-operator.
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: 888, ChatType: "private",
		SenderID: 888, SenderName: "y", Text: "hi", MsgID: 6, At: time.Now()})
	// Own outgoing message (self-chat / operator is this account).
	env.svc.OnMessage(core.IncomingMessage{AccountID: "a1", ChatID: 99, ChatType: "private",
		SenderID: 99, SenderName: "me", Text: "note", MsgID: 7, At: time.Now()})
	time.Sleep(150 * time.Millisecond)
	if r := rb.snapshot(); len(r) != 0 {
		t.Fatalf("unexpected read receipts: %+v", r)
	}

	// Operator DM is accepted even without a policy.
	op := operatorMsg("你好")
	op.MsgID = 9
	env.svc.OnMessage(op)
	reads := waitReads(rb, 1, time.Second)
	if len(reads) == 0 || reads[0].chatID != 7 {
		t.Fatalf("operator DM should be marked read: %+v", reads)
	}
}

func TestButtonClickBypassesDebounce(t *testing.T) {
	env := newTestEnv(t)
	env.svc.Debounce = &DebounceConfig{Min: 5 * time.Second, Max: 5 * time.Second}
	done := make(chan string, 1)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		all := ""
		for _, h := range history {
			all += h.Content + "\n"
		}
		done <- all
		return &agent.Result{Text: "收到"}, nil
	}
	env.svc.OnButtonClick(core.IncomingMessage{AccountID: "a1", ChatID: 7, ChatType: "private",
		SenderID: 7, SenderName: "op", Text: "[按鈕選擇] 確認", At: time.Now()})
	select {
	case got := <-done:
		if !contains(got, "[按鈕選擇] 確認") {
			t.Fatalf("click content not in history: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("button click waited for debounce")
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})())
}
