package agent

import (
	"context"
	"strings"
	"testing"
)

func TestPlanExecCursorGuidanceDelegatesPromptlyAndVerifies(t *testing.T) {
	info, err := (&submitPlanTool{}).Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"guide": planDecisionGuide, "tool": info.Desc} {
		if !strings.Contains(text, "cursor_task") || !strings.Contains(text, "規劃") || strings.Contains(text, "不要在規劃前直接委派") {
			t.Fatalf("%s must delegate promptly via cursor_task and verify afterwards: %s", name, text)
		}
		for _, old := range []string{"不要呼叫 submit_plan，也不要先規劃", "直接用 cursor_task", "寫入或修改資料庫"} {
			if strings.Contains(text, old) {
				t.Fatalf("%s contains outdated wording %q", name, old)
			}
		}
	}
	if !strings.Contains(planDecisionGuide, "自己排查，不必委派") {
		t.Fatal("status questions must remain self-investigated")
	}
}
