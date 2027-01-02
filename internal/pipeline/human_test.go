package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

// eventBridge records sends, typing and read receipts with timestamps.
type eventBridge struct {
	fakeBridge
	emu    sync.Mutex
	events []string
	texts  []string
	reads  []int
}

func (b *eventBridge) SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error) {
	b.emu.Lock()
	b.events = append(b.events, "send")
	b.texts = append(b.texts, text)
	b.emu.Unlock()
	return b.fakeBridge.SendText(ctx, chatID, text, replyTo)
}

func (b *eventBridge) SendTyping(context.Context, int64) error {
	b.emu.Lock()
	b.events = append(b.events, "typing")
	b.emu.Unlock()
	return nil
}

func (b *eventBridge) MarkRead(ctx context.Context, chatID int64, maxID int) error {
	b.emu.Lock()
	b.events = append(b.events, "read")
	b.reads = append(b.reads, maxID)
	b.emu.Unlock()
	return nil
}

func useBridge(env *testEnv, b core.Bridge) {
	env.svc.BridgeFor = func(string) (core.Bridge, bool) { return b, true }
}

func errorLogs(t *testing.T, env *testEnv, like string) int {
	t.Helper()
	var n int
	_ = env.st.DB().QueryRow(`SELECT COUNT(*) FROM app_logs WHERE level='error' AND message LIKE ?`, "%"+like+"%").Scan(&n)
	return n
}

func TestAgentRunErrorLoggedNotSentToChat(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return nil, errors.New("[NodeRunError] error, status code: 402, status: 402 Payment Required, message: Estimated max cost $0.0057 exceeds balance $0.00.")
	}
	acct, _ := env.svc.LoadAccount("a1")
	profile, _ := env.svc.LoadProfile("p1")
	// Operator message in a group chat (the reported case).
	msg := core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group",
		SenderID: 7, SenderName: "op", Text: "推送中", MsgID: 113, IsOperator: true}
	_, err := env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
	if err == nil {
		t.Fatal("expected error")
	}
	// Provider error details stay out of the chat; the chat only gets a
	// brief generic failure notice so it is not left silent.
	if len(eb.texts) != 1 || eb.texts[0] != failureFallbackNotice {
		t.Fatalf("expected only the generic failure notice, got %v", eb.texts)
	}
	if strings.Contains(eb.texts[0], "402") || strings.Contains(eb.texts[0], "balance") {
		t.Fatalf("error leaked to chat: %v", eb.texts)
	}
	var acctID string
	var chatID int64
	var message string
	if err := env.st.DB().QueryRow(`SELECT account_id, chat_id, message FROM app_logs WHERE level='error' ORDER BY id DESC LIMIT 1`).
		Scan(&acctID, &chatID, &message); err != nil {
		t.Fatalf("no error log: %v", err)
	}
	if acctID != "a1" || chatID != -5147910407 || !strings.Contains(message, "402") {
		t.Fatalf("log attribution wrong: %s %d %s", acctID, chatID, message)
	}

	// Unattended routine failure: also only logged.
	eb.texts = nil
	r, _ := env.sched.Create("a1", "job", "routine", "do", 7, 60)
	if err := env.svc.RunRoutine(context.Background(), *r); err == nil {
		t.Fatal("expected routine error")
	}
	if len(eb.texts) != 0 {
		t.Fatalf("routine error leaked to chat: %v", eb.texts)
	}
	if errorLogs(t, env, "agent run failed") < 2 {
		t.Fatal("routine failure not logged")
	}
}

func TestModelEchoedProviderErrorNotSent(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "抱歉\n[NodeRunError] status code: 402 Payment Required\nnode path: [node_1, ChatModel]"}, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	profile, _ := env.svc.LoadProfile("p1")
	msg := operatorMsg("在嗎")
	_, _ = env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{}, runOptions{initiator: "operator"})
	joined := strings.Join(eb.texts, "\n")
	if strings.Contains(joined, "402") || strings.Contains(joined, "NodeRunError") {
		t.Fatalf("provider error echoed to chat: %q", joined)
	}
	if errorLogs(t, env, "suppressed internal error") == 0 {
		t.Fatal("suppressed error not logged")
	}
}

func TestNoModelProfileLoggedNotSent(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)
	_, _ = env.st.DB().Exec(`UPDATE accounts SET model_profile_id='' WHERE id='a1'`)
	msg := operatorMsg("hi")
	msg.MsgID = 5
	env.svc.process([]core.IncomingMessage{msg}, chatPolicy{Found: true, Accepted: true})
	if len(eb.texts) != 0 {
		t.Fatalf("config error leaked to chat: %v", eb.texts)
	}
	if errorLogs(t, env, "no model profile") == 0 {
		t.Fatal("missing profile not logged")
	}
}

func TestSplitBubblesCasualAndStructured(t *testing.T) {
	got := SplitBubbles("今天有點忙\n\n晚點再跟你說\n\n先這樣")
	if len(got) != 3 || got[1] != "晚點再跟你說" {
		t.Fatalf("casual paragraphs: %v", got)
	}
	got = SplitBubbles("一\n\n二\n\n三\n\n四\n\n五")
	if len(got) != 3 || !strings.Contains(got[2], "五") {
		t.Fatalf("cap at 3: %v", got)
	}
	code := "這樣寫：\n\nBBB\nfmt.Println(1)\nBBB\n\n再看看"
	code = strings.ReplaceAll(code, "BBB", strings.Repeat(string(rune(96)), 3))
	if got := SplitBubbles(code); len(got) != 1 {
		t.Fatalf("code block should stay one message: %v", got)
	}
	report := "進度：\n- api 正常\n- game 正常\n- table 正常"
	if got := SplitBubbles(report); len(got) != 1 {
		t.Fatalf("list report should stay one message: %v", got)
	}
	if got := SplitBubbles("第一句\n第二句\n\n第三句"); len(got) != 2 {
		t.Fatalf("paragraph grouping: %v", got)
	}
}

func TestHumanPacingReadTypingAndBubbles(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)
	env.svc.Pacing = &PacingConfig{
		ReadMin: 5 * time.Millisecond, ReadMax: 10 * time.Millisecond,
		TypeMin: 20 * time.Millisecond, TypeMax: 40 * time.Millisecond,
		TypePerRune: time.Millisecond,
		BubbleMin:   5 * time.Millisecond, BubbleMax: 10 * time.Millisecond,
	}
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "好啊\n\n等等我看一下\n\n晚點回你"}, nil
	}
	msg := operatorMsg("在嗎")
	msg.MsgID = 42
	start := time.Now()
	env.svc.process([]core.IncomingMessage{msg}, chatPolicy{Found: true, Accepted: true})
	elapsed := time.Since(start)
	if len(eb.texts) != 3 {
		t.Fatalf("want 3 bubbles, got %v", eb.texts)
	}
	if len(eb.reads) != 1 || eb.reads[0] != 42 {
		t.Fatalf("read receipts: %v", eb.reads)
	}
	ev := strings.Join(eb.events, ",")
	if !strings.HasPrefix(ev, "read,typing,") || !strings.Contains(ev, "typing,send") {
		t.Fatalf("event order: %s", ev)
	}
	if strings.Index(ev, "read") > strings.Index(ev, "send") {
		t.Fatalf("read must precede send: %s", ev)
	}
	// read pause (>=5ms) + 2 bubble pauses (>=5ms each). The pre-send
	// typing wait is skipped because the turn's typing refresher already
	// showed typing while thinking.
	if elapsed < 15*time.Millisecond {
		t.Fatalf("reply too fast: %v (%s)", elapsed, ev)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("pacing test too slow: %v", elapsed)
	}
}

func TestDefaultPacingZeroInTests(t *testing.T) {
	env := newTestEnv(t)
	p := env.svc.pacing()
	if p != (PacingConfig{}) {
		t.Fatalf("tests must not sleep by default: %+v", p)
	}
	d := DefaultPacing
	if d.ReadMin < 800*time.Millisecond || d.ReadMax > 2*time.Second ||
		d.TypeMin < 1200*time.Millisecond || d.TypeMax > 4500*time.Millisecond {
		t.Fatalf("default pacing out of spec: %+v", d)
	}
	for _, n := range []int{1, 30, 500} {
		if x := typingDuration(d, n); x < d.TypeMin || x > d.TypeMax {
			t.Fatalf("typingDuration(%d)=%v", n, x)
		}
	}
}

func TestSplitBubblesBareCodeKeepsIndentation(t *testing.T) {
	// Unfenced Python (CTRB f4-code-2 shape): <= 8 lines, no fence,
	// indented return lines must survive verbatim in a single bubble.
	clamp := "def clamp(x, lo, hi):\n    if x < lo:\n        return lo\n    if x > hi:\n        return hi\n    return x"
	if got := SplitBubbles(clamp); len(got) != 1 || got[0] != clamp {
		t.Fatalf("bare python should stay one bubble verbatim: %q", got)
	}
	oneLiner := "def clamp(x, lo, hi):\n    return max(lo, min(x, hi))"
	if got := SplitBubbles(oneLiner); len(got) != 1 || got[0] != oneLiner {
		t.Fatalf("bare python one-liner: %q", got)
	}
	snippet := "if x > 10:\n    print(x)"
	if got := SplitBubbles(snippet); len(got) != 1 || got[0] != snippet {
		t.Fatalf("bare if/print snippet: %q", got)
	}
	// Casual chat still splits into bubbles.
	if got := SplitBubbles("今天有點忙\n晚點再跟你說"); len(got) != 2 {
		t.Fatalf("casual lines should still split: %q", got)
	}
	// Indented prose is not code: no strong code line, still casual.
	prose := "重點如下\n    明天要交報告\n    後天要開會"
	if got := SplitBubbles(prose); len(got) != 3 {
		t.Fatalf("indented prose should stay casual bubbles: %q", got)
	}
	proseEN := "please remember\n    return the book tomorrow\n    call me when you are free"
	if got := SplitBubbles(proseEN); len(got) != 3 {
		t.Fatalf("indented english prose should stay casual bubbles: %q", got)
	}
}

func TestSplitBubblesBareCodeUnindentedAndMixed(t *testing.T) {
	// Unindented multi-line code: no indentation to protect, but
	// splitting into per-line bubbles still destroys the artifact
	// as a copyable unit.
	flat := "x = 1\ny = x + 1\nprint(y)"
	if got := SplitBubbles(flat); len(got) != 1 || got[0] != flat {
		t.Fatalf("unindented bare code should stay one bubble: %q", got)
	}
	// Explanation mixed with bare code stays together verbatim.
	mixed := "這樣寫：\ndef f(x):\n    if x > 0:\n        return x\n    return -x\n這樣就好"
	if got := SplitBubbles(mixed); len(got) != 1 || got[0] != mixed {
		t.Fatalf("mixed explanation+code should stay one bubble verbatim: %q", got)
	}
	mixedFlat := "這樣寫：\nx = 1\nprint(x)"
	if got := SplitBubbles(mixedFlat); len(got) != 1 || got[0] != mixedFlat {
		t.Fatalf("mixed explanation+flat code: %q", got)
	}
	// Short nested function (<=8 lines, no fence).
	nested := "def outer(xs):\n    total = 0\n    for x in xs:\n        if x > 0:\n            total += x\n    return total"
	if got := SplitBubbles(nested); len(got) != 1 || got[0] != nested {
		t.Fatalf("nested bare code: %q", got)
	}
	// Casual chat with an equals sign is not code.
	chat := "價格 = 100 元\n明天再買好了"
	if got := SplitBubbles(chat); len(got) != 2 {
		t.Fatalf("casual equals chat should still split: %q", got)
	}
}
