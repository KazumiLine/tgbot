package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

func TestTerminalNonTimeoutFailureSendsNoticeButCancelDoesNot(t *testing.T) {
	env := newTestEnv(t)
	eb := &eventBridge{}
	useBridge(env, eb)
	acct, _ := env.svc.LoadAccount("a1")
	profile, _ := env.svc.LoadProfile("p1")
	msg := core.IncomingMessage{
		AccountID: "a1", ChatID: -5147910407, ChatType: "group",
		SenderID: 7, SenderName: "op", Text: "整理一下群組問題", MsgID: 800, IsOperator: true,
	}

	env.runner.runFunc = func(int, []*agent.Message) (*agent.Result, error) {
		return nil, errors.New("[NodeRunError] received empty choices from OpenAI API response")
	}
	if _, err := env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err == nil {
		t.Fatal("expected error")
	}
	if len(eb.texts) != 1 || !strings.Contains(eb.texts[0], "失敗") {
		t.Fatalf("expected visible failure notice, got %v", eb.texts)
	}

	eb.texts = nil
	env.runner.runFunc = func(int, []*agent.Message) (*agent.Result, error) {
		return nil, context.Canceled
	}
	_, _ = env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"})
	if len(eb.texts) != 0 {
		t.Fatalf("canceled job must stay silent, got %v", eb.texts)
	}

	eb.texts = nil
	env.runner.runFunc = func(int, []*agent.Message) (*agent.Result, error) {
		return nil, errors.New("provider exploded")
	}
	_, _ = env.svc.runAgent(context.Background(), acct, profile, msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator", suppressSend: true})
	if len(eb.texts) != 0 {
		t.Fatalf("suppressSend must stay silent, got %v", eb.texts)
	}
}

func TestTimeoutFallbackDoesNotAskForTableVenue(t *testing.T) {
	if strings.Contains(timeoutFallbackNotice, "桌號") || strings.Contains(timeoutFallbackNotice, "場館") {
		t.Fatalf("timeout notice still asks for 桌號/場館: %s", timeoutFallbackNotice)
	}
}
