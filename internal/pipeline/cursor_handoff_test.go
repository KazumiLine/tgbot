package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/tools"
)

func TestCursorHandoffInstructionPresent(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	ins := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{Found: true})
	for _, want := range []string{"程式碼變動交給 Cursor", "不要自己先讀程式碼", "原話", "原文轉發"} {
		if !strings.Contains(ins, want) {
			t.Fatalf("instruction missing %q", want)
		}
	}
}

func TestTurnUserTextVerbatim(t *testing.T) {
	msg := core.IncomingMessage{Text: "再一次 給cursor修改"}
	if got := turnUserText(msg, runOptions{}); got != "再一次 給cursor修改" {
		t.Fatalf("got %q", got)
	}
	batch := []core.IncomingMessage{{Text: "第一句"}, {Text: "第二句  保留空白"}}
	if got := turnUserText(batch[1], runOptions{batch: batch}); got != "第一句\n第二句  保留空白" {
		t.Fatalf("batch got %q", got)
	}
	if got := turnUserText(msg, runOptions{overridePrompt: "routine"}); got != "" {
		t.Fatalf("override should give empty, got %q", got)
	}
}

func TestCursorReplyForwardedVerbatim(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	cursorText := "已完成修改。\n\n## 總結\n- 改了 A\n- 測試通過"
	cursorOutcomeTestHook = func(runID string) { deps.NoteCursorOutcomeForTest(runID, cursorText, "") }
	defer func() { cursorOutcomeTestHook = nil }()
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "模型自己整理過的版本", ToolCalls: 1}, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("請修改程式")
	msg.MsgID = 5
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err != nil {
		t.Fatal(err)
	}
	j := env.bridge.joined()
	if !strings.Contains(j, "## 總結") || strings.Contains(j, "模型自己整理過的版本") {
		t.Fatalf("cursor reply not forwarded verbatim: %q", j)
	}
}

func TestCursorFailureAbortsRunButIsReported(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	cursorOutcomeTestHook = func(runID string) {
		deps.NoteCursorOutcomeForTest(runID, "Cursor 中斷前的總結", "cursor exit: signal: killed")
	}
	defer func() { cursorOutcomeTestHook = nil }()
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return nil, errors.New("[NodeRunError] failed to invoke tool[name:cursor_task]: cursor exit: signal: killed")
	}
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("再一次 給cursor修改")
	msg.MsgID = 6
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err == nil {
		t.Fatal("expected error")
	}
	j := env.bridge.joined()
	if !strings.Contains(j, "signal: killed") || !strings.Contains(j, "Cursor 中斷前的總結") {
		t.Fatalf("cursor failure not reported to chat: %q", j)
	}
}

func mustProfile(t *testing.T, env *testEnv) *agent.Profile {
	t.Helper()
	acct, _ := env.svc.LoadAccount("a1")
	p, err := env.svc.LoadProfile(acct.ModelProfileID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCursorOutcomeText(t *testing.T) {
	if got := cursorOutcomeText(tools.CursorOutcome{Reply: "Cursor 原文"}); got != "Cursor 原文" {
		t.Fatalf("got %q", got)
	}
	got := cursorOutcomeText(tools.CursorOutcome{Reply: "部分結果", Err: "cursor exit: signal: killed"})
	if !strings.Contains(got, "signal: killed") || !strings.Contains(got, "部分結果") {
		t.Fatalf("got %q", got)
	}
	if got := cursorOutcomeText(tools.CursorOutcome{Err: "boom"}); !strings.Contains(got, "boom") {
		t.Fatalf("got %q", got)
	}
}

func TestCursorFailureAfterRunErrorIsSent(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("再一次 給cursor修改")
	msg.MsgID = 9
	env.svc.sendCursorOutcomeAfterFailure(acct, msg, tools.CursorOutcome{Reply: "Cursor 已完成的總結", Err: "cursor exit: signal: killed"})
	j := env.bridge.joined()
	if !strings.Contains(j, "signal: killed") || !strings.Contains(j, "Cursor 已完成的總結") {
		t.Fatalf("failure outcome not sent: %q", j)
	}
	_ = errors.New
}
