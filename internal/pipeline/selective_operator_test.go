package pipeline

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

// judgeRecorder records judge (Generate) inputs and agent runs, and
// returns a configurable judge decision.
type judgeRecorder struct {
	mu       sync.Mutex
	decision string
	runs     int
	gens     int
	systems  []string
	users    []string
}

func (j *judgeRecorder) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error) {
	j.mu.Lock()
	j.runs++
	j.mu.Unlock()
	return &agent.Result{Text: "收到"}, nil
}

func (j *judgeRecorder) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.gens++
	j.systems = append(j.systems, system)
	j.users = append(j.users, user)
	if j.decision == "" {
		return "reply", nil
	}
	return j.decision, nil
}

func (j *judgeRecorder) counts() (int, int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.runs, j.gens
}

func groupOp(text string, mid int) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: -300, ChatType: "supergroup", SenderID: 7, SenderName: "op",
		Text: text, MsgID: mid, IsOperator: true, At: time.Now()}
}

func TestSelectiveGroupOperatorContextOnlyStaysSilent(t *testing.T) {
	pol := chatPolicy{Found: true, Accepted: true, Selective: true, SelectiveConditions: "有人請助理幫忙"}

	// operator message not addressing the bot: context only, silent, no judge
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: `{"decision":"ignore","reason":"閒聊"}`}
	env.svc.Runner = jr
	env.svc.process([]core.IncomingMessage{groupOp("明天再說", 1)}, pol)
	if runs, gens := jr.counts(); runs != 0 || gens != 0 {
		t.Fatalf("operator context-only: runs=%d gens=%d", runs, gens)
	}
	if len(jr.users) > 0 && !strings.Contains(jr.users[0], "(operator)") {
		t.Fatalf("judge input should mark operator: %q", jr.users[0])
	}
	if len(jr.systems) > 0 && !strings.Contains(jr.systems[0], "configured these conditions") {
		t.Fatalf("judge prompt missing conditions rule: %q", jr.systems[0])
	}

	// non-explicit answer (e.g. react) -> judged, treated as ignore, no run
	env = newTestEnv(t)
	jr = &judgeRecorder{decision: "react:👍"}
	env.svc.Runner = jr
	eb := &eventBridge{}
	useBridge(env, eb)
	env.svc.process([]core.IncomingMessage{groupOp("好喔", 2)}, pol)
	if runs, gens := jr.counts(); runs != 0 || gens != 0 {
		t.Fatalf("operator react: runs=%d gens=%d", runs, gens)
	}

	// operator message that does not address the bot -> context only, silent
	env = newTestEnv(t)
	jr = &judgeRecorder{decision: `{"decision":"reply","reason":"請助理幫忙"}`}
	env.svc.Runner = jr
	env.svc.process([]core.IncomingMessage{groupOp("幫我查一下", 3)}, pol)
	if runs, gens := jr.counts(); runs != 0 || gens != 0 {
		t.Fatalf("operator unaddressed: runs=%d gens=%d", runs, gens)
	}
}

func TestSelectiveGroupOperatorAddressedBypassesJudge(t *testing.T) {
	pol := chatPolicy{Found: true, Accepted: true, Selective: true, SelectiveConditions: "有人請助理幫忙"}

	env := newTestEnv(t)
	jr := &judgeRecorder{decision: "ignore"}
	env.svc.Runner = jr
	m := groupOp("@bot 查一下", 10)
	m.Mentioned = true
	env.svc.process([]core.IncomingMessage{m}, pol)
	if runs, gens := jr.counts(); runs != 1 || gens != 0 {
		t.Fatalf("operator @mention: runs=%d gens=%d", runs, gens)
	}

	// Reply to the bot's own message.
	_ = env.svc.Memory.RecordWithMeta("a1", -300, "supergroup", 0, "bot", "assistant", "我查好了", 500, 0, "", "", "")
	r := groupOp("那第二個呢", 11)
	r.ReplyToID = 500
	env.svc.process([]core.IncomingMessage{r}, pol)
	if runs, gens := jr.counts(); runs != 2 || gens != 0 {
		t.Fatalf("operator reply-to-bot: runs=%d gens=%d", runs, gens)
	}

	// Reply to another member's message: judged, and the judge sees the target.
	_ = env.svc.Memory.RecordWithMeta("a1", -300, "supergroup", 42, "Alice", "user", "今天幾點開會", 600, 0, "", "", "")
	jr.decision = `{"decision":"ignore","reason":"回答別人"}`
	o := groupOp("三點", 12)
	o.ReplyToID = 600
	env.svc.process([]core.IncomingMessage{o}, pol)
	if runs, gens := jr.counts(); runs != 2 || gens != 0 {
		t.Fatalf("operator reply-to-member should stay silent: runs=%d gens=%d", runs, gens)
	}
	if len(jr.users) > 0 {
		last := jr.users[len(jr.users)-1]
		if !strings.Contains(last, "replying to another member Alice") || !strings.Contains(last, "今天幾點開會") {
			t.Fatalf("judge did not see reply target: %q", last)
		}
	}
}

func TestPrivateChatOperatorSkipsJudge(t *testing.T) {
	env := newTestEnv(t)
	jr := &judgeRecorder{decision: "ignore"}
	env.svc.Runner = jr
	env.svc.process([]core.IncomingMessage{operatorMsg("在嗎")}, chatPolicy{Found: true, Accepted: true, Selective: false})
	if runs, gens := jr.counts(); runs != 1 || gens != 0 {
		t.Fatalf("private operator: runs=%d gens=%d", runs, gens)
	}
}
