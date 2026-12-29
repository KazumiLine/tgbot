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
	ins := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{Found: true}, true)
	for _, want := range []string{"交給 Cursor，或交給其他 coding agent 實作", "/var/www/html/dc-cog-clone", "其他專案使用該專案自己的路徑", "委派完成後要驗收結果", "原話"} {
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

func TestCursorReplySummarizedShort(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	cursorText := "已完成修改。\n\n## 總結\n- 改了 A\n- 測試通過"
	cursorOutcomeTestHook = func(runID string) { deps.NoteCursorOutcomeForTest(runID, cursorText, "") }
	defer func() { cursorOutcomeTestHook = nil }()
	var summaryInput string
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "整理成簡短回覆") {
			summaryInput = user
			return "改好了，還沒部署。", nil
		}
		return "{}", nil
	}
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
	if !strings.Contains(j, "改好了，還沒部署。") || strings.Contains(j, "## 總結") || strings.Contains(j, "模型自己整理過的版本") {
		t.Fatalf("cursor reply not replaced by short summary: %q", j)
	}
	if !strings.Contains(summaryInput, "## 總結") {
		t.Fatalf("summary model did not receive Cursor's report: %q", summaryInput)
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
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "整理成簡短回覆") {
			return "", errors.New("utility down")
		}
		return "{}", nil
	}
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
	if !strings.Contains(j, "Cursor 沒跑完") || strings.Contains(j, "signal: killed") {
		t.Fatalf("cursor failure not reported briefly to chat: %q", j)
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
	env.runner.genFunc = func(system, user string) (string, error) {
		return "", errors.New("utility down")
	}
	env.svc.sendCursorOutcomeAfterFailure(context.Background(), acct, msg, tools.CursorOutcome{Reply: "Cursor 已完成的總結", Err: "cursor exit: signal: killed"})
	j := env.bridge.joined()
	if !strings.Contains(j, "Cursor 沒跑完") || strings.Contains(j, "Cursor 已完成的總結") {
		t.Fatalf("failure outcome not sent briefly: %q", j)
	}
	_ = errors.New
}

func TestCursorFailureSummaryIsShort(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("再一次 給cursor修改")
	msg.MsgID = 10
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "整理成簡短回覆") {
			if !strings.Contains(user, "signal: killed") {
				t.Errorf("summary input missing failure: %q", user)
			}
			return "Cursor 中途停了，沒跑完。", nil
		}
		return "{}", nil
	}
	env.svc.sendCursorOutcomeAfterFailure(context.Background(), acct, msg, tools.CursorOutcome{Reply: "Cursor 已完成的總結", Err: "cursor exit: signal: killed"})
	j := env.bridge.joined()
	if !strings.Contains(j, "Cursor 中途停了，沒跑完。") || strings.Contains(j, "Cursor 已完成的總結") {
		t.Fatalf("failure outcome not summarized: %q", j)
	}
}

func TestShortReplyStyleInInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	ins := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{Found: true}, true)
	if !strings.Contains(ins, "一兩句話講完") {
		t.Fatal("short reply style missing from instruction")
	}
}

func TestCursorUserTextIncludesRepliedMessage(t *testing.T) {
	env := newTestEnv(t)
	msg := operatorMsg("你幫我跑SQL指令")
	if got := env.svc.cursorUserText(msg, runOptions{}); got != "你幫我跑SQL指令" {
		t.Fatalf("no reply should stay verbatim, got %q", got)
	}
	msg.ReplyQuote = "UPDATE table_settings SET play='traditional' WHERE table_id='NP13';"
	got := env.svc.cursorUserText(msg, runOptions{})
	if !strings.HasPrefix(got, "【對方原話】\n你幫我跑SQL指令") || !strings.Contains(got, "UPDATE table_settings") {
		t.Fatalf("replied message not attached: %q", got)
	}
}

func TestNoPermissionHandoffRulePresent(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	ins := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{Found: true}, true)
	for _, want := range []string{"未經毛毛明確同意，絕不 commit、push、寫入正式資料庫", "唯一例外是前端改動", "推送到專案的預設分支", "事後再回報毛毛", "正式機安全規則同樣適用於 Cursor 和其他受委派的 coding agent", "不得透過委派規避安全規則或核准要求"} {
		if !strings.Contains(ins, want) {
			t.Fatalf("instruction missing %q", want)
		}
	}
}
