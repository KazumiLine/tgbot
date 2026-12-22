package jobs

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tgagent/internal/store"
)

func TestHubLifecycleCancelAndSSE(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := New(st)
	ch, unsub := hub.Subscribe()
	defer unsub()

	ctx, jobID := hub.StartJob(context.Background(), store.AgentJob{
		ID:            "job-1",
		AccountID:     "acct-1",
		ChatID:        100,
		ChatTitle:     "Test Chat",
		TriggerSource: "telegram_dm",
		UserPrompt:    "check api_key=sk-supersecret1234567890",
	})
	if jobID != "job-1" {
		t.Fatalf("jobID=%q", jobID)
	}
	if !hub.IsActive(jobID) {
		t.Fatal("expected job active")
	}

	hub.RecordStep(jobID, 1, "model_start", "", "iteration 1", 0, false)
	hub.RecordStep(jobID, 1, "tool_start", "vault_set", `{"name":"cf","password":"my-secret-password","domain":"cf.com"}`, 0, false)
	hub.RecordStep(jobID, 1, "tool_end", "browser_read", "ok Bearer eyJhbGciOiJIUzI1NiJ9.abcdef", 42, false)
	hub.SetStatus(jobID, "waiting_input", "waiting for user")

	if !hub.CancelJob(jobID) {
		t.Fatal("expected CancelJob to return true")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected job context to be canceled")
	}

	hub.FinishJob(jobID, "canceled", "", "canceled by admin")
	if hub.IsActive(jobID) {
		t.Fatal("expected job inactive after FinishJob")
	}

	gotJob, steps, err := hub.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if gotJob.Status != "canceled" || gotJob.IterationCount != 1 || gotJob.ToolCallCount != 1 {
		t.Fatalf("unexpected job state: %+v", gotJob)
	}
	if strings.Contains(gotJob.UserPrompt, "sk-supersecret") {
		t.Fatalf("secret leaked in user_prompt: %q", gotJob.UserPrompt)
	}
	if len(steps) < 4 {
		t.Fatalf("expected >=4 steps, got %d", len(steps))
	}
	for _, s := range steps {
		if strings.Contains(s.Summary, "my-secret-password") || strings.Contains(s.Summary, "eyJhbGci") {
			t.Fatalf("secret leaked in step %+v", s)
		}
	}

	var sawStart, sawStep, sawFinish bool
	deadline := time.After(time.Second)
	for !(sawStart && sawStep && sawFinish) {
		select {
		case ev := <-ch:
			if ev.Type == "job_started" {
				sawStart = true
			}
			if ev.Type == "step" {
				sawStep = true
			}
			if ev.Type == "job_finished" {
				sawFinish = true
			}
		case <-deadline:
			t.Fatalf("missing SSE events: start=%v step=%v finish=%v", sawStart, sawStep, sawFinish)
		}
	}

	if err := st.CreateAgentJob(store.AgentJob{
		ID:            "job-stale",
		AccountID:     "acct-1",
		TriggerSource: "cron",
		Status:        "running",
	}); err != nil {
		t.Fatal(err)
	}
	n, err := hub.RecoverStale()
	if err != nil || n != 1 {
		t.Fatalf("RecoverStale: n=%d err=%v", n, err)
	}
	stale, _, err := hub.GetJob("job-stale")
	if err != nil || stale.Status != "failed" || !strings.Contains(stale.ErrorText, "restart") {
		t.Fatalf("unexpected stale job after recover: %+v err=%v", stale, err)
	}
}
