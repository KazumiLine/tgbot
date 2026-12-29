package agent

import (
	"context"
	"strings"
	"testing"
)

func TestPlanExecCursorGuidancePlansAndVerifies(t *testing.T) {
	info, err := (&submitPlanTool{}).Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"guide": planDecisionGuide, "tool": info.Desc} {
		a := strings.Index(text, "釐清需求並規劃改動")
		b := strings.Index(text, "cursor_task")
		c := strings.LastIndex(text, "驗收")
		if a < 0 || b < a || c < b {
			t.Fatalf("%s must order clarification, delegation and verification: %s", name, text)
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
