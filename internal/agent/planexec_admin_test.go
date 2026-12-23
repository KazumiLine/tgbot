package agent

import (
	"strings"
	"testing"
)

func TestFormatPlanEventsForAdmin(t *testing.T) {
	got := formatPlanCreated([]string{"查 log", "比對資料庫\n第二行"})
	if got != "steps=2\n1. 查 log\n2. 比對資料庫\n第二行" {
		t.Fatalf("created = %q", got)
	}
	got = formatPlanReplan(1, "第一步\n發現新錯誤", []string{"看錯誤"})
	if got != "count=1 reason=第一步 發現新錯誤\n1. 看錯誤" {
		t.Fatalf("replan = %q", got)
	}
	got = formatPlanStepEnd(executedStep{Index: 2, ToolCalls: 3, Result: " 找到 timeout "})
	if got != "step=2 tool_calls=3 stop= err=\nresult:\n找到 timeout" {
		t.Fatalf("step end = %q", got)
	}
	long := formatPlanStepEnd(executedStep{Index: 1, Result: strings.Repeat("結", planStepResultMaxRunes+10)})
	if !strings.HasSuffix(long, "…（結果過長已截斷）") || strings.Count(long, "結結") != planStepResultMaxRunes/2 {
		t.Fatalf("step result not bounded")
	}
	if got := formatPlanStepEnd(executedStep{Index: 1, Err: "boom"}); got != "step=1 tool_calls=0 stop= err=boom" {
		t.Fatalf("empty result = %q", got)
	}
}
