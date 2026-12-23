package jobs

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/store"
)

func TestRecordStepKeepsLongPlanDetails(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := New(st)
	_, jobID := hub.StartJob(context.Background(), store.AgentJob{ID: "job-plan", AccountID: "a"})
	long := "step=1 tool_calls=1 stop= err=\nresult:\n" + strings.Repeat("結", 1500)
	hub.RecordStep(jobID, 1, "plan_step_end", "", long, 0, false)
	hub.RecordStep(jobID, 1, "tool_end", "bash", strings.Repeat("x", 1500), 0, false)
	_, steps, err := st.GetAgentJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("steps=%d", len(steps))
	}
	if utf8.RuneCountInString(steps[0].Summary) < 1500 {
		t.Fatalf("plan detail truncated to %d runes", utf8.RuneCountInString(steps[0].Summary))
	}
	if utf8.RuneCountInString(steps[1].Summary) > 601 {
		t.Fatalf("tool summary limit changed: %d", utf8.RuneCountInString(steps[1].Summary))
	}
}
