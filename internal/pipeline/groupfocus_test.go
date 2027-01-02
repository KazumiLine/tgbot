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

func grp(sender int64, name, text string, mid int) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group", SenderID: sender,
		SenderName: name, Text: text, MsgID: mid, At: time.Now()}
}

func TestMentionFastTrackNotResetByChatter(t *testing.T) {
	env := newTestEnv(t)
	rec := &judgeRecorder{decision: "reply"}
	env.svc.Runner = rec
	env.svc.Debounce = &DebounceConfig{Min: 1500 * time.Millisecond, Max: 1500 * time.Millisecond,
		FastTrack: 150 * time.Millisecond, MaxWait: -1}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,selective,created_at)
		VALUES('g1','a1',-5147910407,'group',1,0,?)`, "now")

	m := grp(7, "op", "@bot 發一個詢問按鈕訊息給我", 175)
	m.Mentioned = true
	m.IsOperator = true
	env.svc.OnMessage(m)
	// Time from enqueue, not from before the (cold-start) ingest. Chatter
	// runs in a goroutine so the flush moment is observed as it happens;
	// measuring after a synchronous chatter loop only measures the loop.
	start := time.Now()
	go func() {
		// Unrelated chatter every 80ms for ~1s must not push the
		// fast-track flush back.
		for i := 0; i < 12; i++ {
			time.Sleep(80 * time.Millisecond)
			env.svc.OnMessage(grp(42, "皮爾卡松", "閒聊", 176+i))
		}
	}()
	var flushed time.Duration
	for time.Now().Before(start.Add(5 * time.Second)) {
		if runs, _ := rec.counts(); runs > 0 {
			flushed = time.Since(start)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if flushed == 0 {
		t.Fatal("fast-tracked @mention batch never flushed while chatter kept arriving")
	}
	if flushed > 1400*time.Millisecond {
		t.Fatalf("flush took %v; chatter reset the fast-track timer", flushed)
	}
}

func TestMaxWaitCapFlushesBusyGroup(t *testing.T) {
	env := newTestEnv(t)
	rec := &judgeRecorder{decision: "reply"}
	env.svc.Runner = rec
	env.svc.Debounce = &DebounceConfig{Min: 2 * time.Second, Max: 2 * time.Second, MaxWait: 500 * time.Millisecond}
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,accepted,selective,created_at)
		VALUES('g1','a1',-5147910407,'group',1,0,?)`, "now")
	// First message synchronously: pays the cold-start ingest cost so the
	// clock measures the max-wait cap, not schema setup.
	env.svc.OnMessage(grp(42, "A", "聊聊", 300))
	start := time.Now()
	done := make(chan struct{})
	go func() {
		for i := 1; i < 30; i++ {
			time.Sleep(100 * time.Millisecond)
			env.svc.OnMessage(grp(42, "A", "聊聊", 300+i))
		}
		close(done)
	}()
	var flushed time.Duration
	flushedWhileBusy := false
	for time.Now().Before(start.Add(10 * time.Second)) {
		if runs, _ := rec.counts(); runs > 0 {
			flushed = time.Since(start)
			select {
			case <-done:
			default:
				flushedWhileBusy = true
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	<-done
	if flushed == 0 {
		t.Fatal("busy group starved the batch: no flush")
	}
	// Semantic assertion, not an absolute wall-clock threshold: without the
	// max-wait cap the 2s quiet window keeps resetting under chatter, so no
	// flush can happen until ~2s after chatter stops. A flush observed
	// while chatter is still arriving proves the cap fired; the absolute
	// latency also includes slow-DB dispatch work after the timer.
	if !flushedWhileBusy {
		t.Fatalf("max-wait cap not enforced: first flush after %v, only once chatter stopped", flushed)
	}
}

// targetRecorder captures the tail/history and reply behaviour of runs.
type targetRecorder struct {
	mu      sync.Mutex
	prompts []string
	steered [][]agent.SteeringMessage
	release chan struct{}
	runs    int
}

func (r *targetRecorder) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error) {
	r.mu.Lock()
	r.runs++
	var sb strings.Builder
	for _, h := range history {
		sb.WriteString(h.Content + "\n")
	}
	r.prompts = append(r.prompts, sb.String())
	rel := r.release
	r.mu.Unlock()
	if rel != nil {
		<-rel
	}
	if h := agent.RunHooksFromContext(ctx); h != nil && h.DrainSteering != nil {
		st := h.DrainSteering()
		r.mu.Lock()
		r.steered = append(r.steered, st)
		r.mu.Unlock()
	}
	return &agent.Result{Text: "好"}, nil
}

func (r *targetRecorder) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	return "reply", nil
}

func TestGroupReplyTargetsAddressedMessage(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{}
	env.svc.Runner = tr
	eb := &eventBridge{}
	useBridge(env, eb)
	mention := grp(7, "毛毛 林", "@bot 發一個詢問按鈕訊息給我", 175)
	mention.Mentioned = true
	batch := []core.IncomingMessage{mention, grp(42, "皮爾卡松", "那我們拿什麼線", 181), grp(42, "皮爾卡松", "root上面不能再有一個嗎", 184)}
	for _, m := range batch {
		_ = env.svc.Memory.RecordWithMeta(m.AccountID, m.ChatID, m.ChatType, m.SenderID, m.SenderName, "user", m.Text, m.MsgID, 0, "", "", "")
	}
	env.svc.process(batch, chatPolicy{Found: true, Accepted: true, Selective: true})
	if len(eb.texts) == 0 {
		t.Fatal("no reply sent")
	}
	eb.emu.Lock()
	// eventBridge does not record replyTo; check via spy below instead.
	eb.emu.Unlock()
	p := tr.prompts[0]
	focus := p[strings.Index(p, "[本輪回覆目標]"):]
	if !strings.Contains(focus, "直接叫你") || !strings.Contains(focus, "@bot 發一個詢問按鈕訊息給我") {
		t.Fatalf("focus block missing addressed message: %q", focus)
	}
	if !strings.Contains(focus, "不要改去回答它們") || !strings.Contains(focus, "root上面不能再有一個嗎") {
		t.Fatalf("focus block should list background chatter: %q", focus)
	}
}

func TestGroupReplyToUsesAddressedMsgID(t *testing.T) {
	env := newTestEnv(t)
	tr := &targetRecorder{}
	env.svc.Runner = tr
	sb := &spyBridge{}
	useBridge(env, sb)
	mention := grp(7, "毛毛 林", "@bot 查一下", 175)
	mention.Mentioned = true
	batch := []core.IncomingMessage{mention, grp(42, "皮爾卡松", "閒聊", 184)}
	env.svc.process(batch, chatPolicy{Found: true, Accepted: true})
	if rt := sb.replyTos(); len(rt) != 1 || rt[0] != 175 {
		t.Fatalf("replyTo = %v, want [175] (the message that addressed the bot)", rt)
	}
}

func TestSelectiveGroupSteeringFiltersOtherMembers(t *testing.T) {
	env := newTestEnv(t)
	rel := make(chan struct{})
	tr := &targetRecorder{release: rel}
	env.svc.Runner = tr
	pol := chatPolicy{Found: true, Accepted: true, Selective: true}
	mention := grp(7, "毛毛 林", "@bot 查一下", 175)
	mention.Mentioned = true
	// Simulate a running, steerable turn answering the operator's @mention.
	q := &chatQueue{running: true, steerable: true, activeSender: 7}
	env.svc.queues = map[string]*chatQueue{"a1:-5147910407": q}

	other := grp(42, "皮爾卡松", "root上面不能再有一個嗎", 184)
	sameSender := grp(7, "毛毛 林", "順便看 log", 185)
	otherMention := grp(42, "皮爾卡松", "@bot 這個呢", 186)
	otherMention.Mentioned = true
	for _, m := range []core.IncomingMessage{other, sameSender, otherMention} {
		q.mu.Lock()
		allowed := env.svc.steeringAllowed(q, pol, m)
		q.mu.Unlock()
		switch m.MsgID {
		case 184:
			if allowed {
				t.Error("other member's chatter must not steer a selective group turn")
			}
		case 185, 186:
			if !allowed {
				t.Errorf("message %d should be allowed to steer", m.MsgID)
			}
		}
	}
	// Reply by the requester to another member should not steer.
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 42, "皮爾卡松", "user", "那我們拿什麼線", 181, 0, "", "", "")
	replyOther := grp(7, "毛毛 林", "root只有一個", 187)
	replyOther.ReplyToID = 181
	q.mu.Lock()
	allowed := env.svc.steeringAllowed(q, pol, replyOther)
	q.mu.Unlock()
	if allowed {
		t.Error("requester replying to another member must not steer")
	}
	// Non-selective chats keep steering everything.
	q.mu.Lock()
	allowed = env.svc.steeringAllowed(q, chatPolicy{Selective: false}, other)
	q.mu.Unlock()
	if !allowed {
		t.Error("non-selective chat should keep steering")
	}
	_ = rel
	_ = tr
}

func TestSpeakerNameFallbackForEmptyNames(t *testing.T) {
	env := newTestEnv(t)
	if got := env.svc.speakerName("a1", 7818297399, ""); got != "user#7818297399" {
		t.Fatalf("fallback = %q", got)
	}
	_ = env.svc.Memory.TouchPersonSeen("a1", 555, "皮爾卡松", "sx51688")
	if got := env.svc.speakerName("a1", 555, ""); got != "皮爾卡松" {
		t.Fatalf("people fallback = %q", got)
	}
	acct, _ := env.svc.LoadAccount("a1")
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 7818297399, "", "user", "喔喔好", 179, 0, "", "", "")
	var sb strings.Builder
	for _, h := range env.svc.buildHistory(acct, grp(7818297399, "", "喔喔好", 179)) {
		sb.WriteString(h.Content + "\n")
	}
	if !strings.Contains(sb.String(), "[user#7818297399] 喔喔好") {
		t.Fatalf("history should attribute empty-name sender: %q", sb.String())
	}
}

func TestJudgeReplyPromptConservativeAndErrorIgnores(t *testing.T) {
	env := newTestEnv(t)
	var sys string
	env.runner.genFunc = func(system, user string) (string, error) {
		sys = system
		return "", errors.New("utility down")
	}
	acct, _ := env.svc.LoadAccount("a1")
	if d := env.svc.judgeReply(context.Background(), acct, []core.IncomingMessage{grp(42, "", "對", 1)}); d != "ignore" {
		t.Fatalf("judge error should default to ignore, got %q", d)
	}
	for _, want := range []string{"strong default is ignore", "human-to-human", "react:<emoji> rarely"} {
		if !strings.Contains(sys, want) {
			t.Errorf("judge prompt missing %q: %s", want, sys)
		}
	}
}
