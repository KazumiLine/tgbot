package pipeline

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

func bridgeSent(env *testEnv) []string {
	env.bridge.mu.Lock()
	defer env.bridge.mu.Unlock()
	return append([]string(nil), env.bridge.sent...)
}

func sentContains(env *testEnv, sub string) bool {
	for _, s := range bridgeSent(env) {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestTakeoverPhraseWhileRunningCancelsImmediatelyAndAcks(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, _, release, started := setupRunningGroup(t, dec, 5*time.Second, 5)
	defer close(release)

	_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", 555, "皮爾卡松", "user", "收工結算餘額要確認", 956, 0, "", "", "")
	startFirst(env, gmsg(956, 555, "皮爾卡松", "這你確認一下", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 && sessionCount(env) == 1 }) {
		t.Fatal("job did not start")
	}

	start := time.Now()
	env.svc.OnMessage(gmsg(958, 7, "毛毛", "我正在改", 0, true))
	if !waitUntil(t, 2*time.Second, func() bool { return sessionCount(env) == 0 }) {
		t.Fatal("takeover did not cancel the running job")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("takeover waited for the debounce window")
	}
	if !waitUntil(t, 2*time.Second, func() bool { return sentContains(env, takeoverAckText) }) {
		t.Fatalf("ack not sent: %v", bridgeSent(env))
	}
	if len(dec.snapshot()) != 0 {
		t.Fatal("router model should not be needed for a clear takeover")
	}
	rec, ok := env.svc.loadTakeover("a1", routeGroup)
	if !ok || rec.MsgID != 958 || rec.ByID != 7 {
		t.Fatalf("takeover not recorded: %+v ok=%v", rec, ok)
	}
	if isTakeoverText("我看看") {
		t.Fatal("我看看 must not be a hard takeover keyword")
	}
}

func TestTakeoverInBatchAfterJobEndedIsRecordedAndBlocksResume(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, rl, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	close(release)

	_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", 555, "皮爾卡松", "user", "這你確認一下收工結算餘額", 956, 0, "", "", "")
	// Job already finished; the debounce batch with the takeover is judged now.
	batch := []core.IncomingMessage{
		gmsg(957, 7, "毛毛", "對就是一樣的問題", 0, true),
		gmsg(958, 7, "毛毛", "我正在改", 0, true),
	}
	for _, m := range batch {
		_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", m.SenderID, m.SenderName, "user", m.Text, m.MsgID, 0, "", "", "")
	}
	env.svc.dispatchTurnBatch(batch, env.svc.policy("a1", routeGroup))
	time.Sleep(300 * time.Millisecond)
	if started.Load() != 0 {
		t.Fatalf("takeover batch started a job: %s", rl.all())
	}
	if _, ok := env.svc.loadTakeover("a1", routeGroup); !ok {
		t.Fatal("takeover was not recorded")
	}

	// A later sample of the same topic must not resume it.
	env.svc.dispatchTurnBatch([]core.IncomingMessage{gmsg(956, 555, "皮爾卡松", "這你確認一下收工結算餘額", 0, false)}, env.svc.policy("a1", routeGroup))
	time.Sleep(300 * time.Millisecond)
	if started.Load() != 0 {
		t.Fatalf("follow-up resumed a topic the operator took over: %s", rl.all())
	}
}

func TestRecheckBeforeReplySuppressesResultAfterTakeover(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, _, release, started := setupRunningGroup(t, dec, 5*time.Second, 5)
	defer close(release)
	// Simulate the operator message being stored while the job runs but
	// not going through OnMessage (e.g. recorded by another path).
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			started.Add(1)
			_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", 7, "毛毛", "user", "我接手了", 958, 0, "", "", "")
			return &agent.Result{Text: "查到了，收工餘額的結論是這樣。"}, nil
		},
	}
	startFirst(env, gmsg(956, 555, "皮爾卡松", "這你確認一下", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("job did not start")
	}
	time.Sleep(400 * time.Millisecond)
	if sentContains(env, "查到了") {
		t.Fatalf("result was sent after operator takeover: %v", bridgeSent(env))
	}
	if !sentContains(env, takeoverAckText) {
		t.Fatalf("takeover ack missing: %v", bridgeSent(env))
	}
}

func TestOpenerOnlyFinalReplyIsNotSentAsIs(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			started.Add(1)
			return &agent.Result{Text: "我來看一下收工結算的程式碼，確認餘額計算邏輯。"}, nil
		},
	}
	startFirst(env, gmsg(956, 555, "皮爾卡松", "這你確認一下", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 2 }) {
		t.Fatalf("opener-only reply was not followed up, runs=%d", started.Load())
	}
	time.Sleep(300 * time.Millisecond)
	for _, s := range bridgeSent(env) {
		if strings.TrimSpace(s) == "我來看一下收工結算的程式碼，確認餘額計算邏輯。" {
			t.Fatalf("opener sent as final reply: %v", bridgeSent(env))
		}
	}
}

func TestToolErrorTextStrippedFromReply(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			started.Add(1)
			return &agent.Result{Text: "收工時應該用扣除已下注後的餘額。\n\n⚠ Could not execute tool(s): \"arguments\": expected object, got string (not valid JSON)"}, nil
		},
	}
	startFirst(env, gmsg(956, 555, "皮爾卡松", "這你確認一下", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return sentContains(env, "扣除已下注") }) {
		t.Fatalf("reply not sent: %v", bridgeSent(env))
	}
	if sentContains(env, "Could not execute") || sentContains(env, "not valid JSON") {
		t.Fatalf("tool error leaked: %v", bridgeSent(env))
	}
}

func TestToolErrorOnlyReplyIsRetriedNotSent(t *testing.T) {
	dec := &routeRecorder{answer: func(string) string { return RouteActionIgnore }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	var calls atomic.Int32
	env.svc.Runner = &hookCaptureRunner{
		run: func(ctx context.Context, history []*agent.Message, tools []agent.Tool) (*agent.Result, error) {
			started.Add(1)
			if calls.Add(1) == 1 {
				return &agent.Result{Text: "⚠ Could not execute tool(s): \"chat_id\": expected integer, got string"}, nil
			}
			for _, m := range history {
				if m != nil && strings.Contains(m.Content, "[tool error]") {
					return &agent.Result{Text: "帳房提案管理目前沒有查看終端餘額的功能。"}, nil
				}
			}
			return &agent.Result{Text: "retry missing tool error"}, nil
		},
	}
	startFirst(env, gmsg(970, 555, "皮爾卡松", "就目前電投賬房這塊的一些建議和問題咨詢", 0, false))
	if !waitUntil(t, 3*time.Second, func() bool { return sentContains(env, "終端餘額") }) {
		t.Fatalf("retry answer not sent: %v", bridgeSent(env))
	}
	if sentContains(env, "Could not execute") || sentContains(env, "expected integer") {
		t.Fatalf("tool error leaked: %v", bridgeSent(env))
	}
}
