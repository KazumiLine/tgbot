package jobs

import (
	"context"
	"path/filepath"
	"testing"

	"tgagent/internal/store"
)

func TestCancelJobMarksCancelingAndDedupsSteps(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := New(st)
	ctx, jobID := hub.StartJob(context.Background(), store.AgentJob{ID: "job-c", AccountID: "a"})

	for i := 0; i < 10; i++ {
		if !hub.CancelJob(jobID) {
			t.Fatalf("cancel #%d returned false", i)
		}
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("context not canceled")
	}
	// Status flips to canceling immediately, before the run finishes.
	j, steps, err := hub.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if j.Status != "canceling" {
		t.Fatalf("status=%q want canceling", j.Status)
	}
	n := 0
	for _, s := range steps {
		if s.Summary == "管理員從後台手動中止任務" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("cancel steps=%d want 1", n)
	}
	// Later status transitions must not hide the pending cancel.
	hub.SetStatus(jobID, "running", "")
	j, _, _ = hub.GetJob(jobID)
	if j.Status != "canceling" {
		t.Fatalf("status after SetStatus=%q want canceling", j.Status)
	}
	hub.FinishJob(jobID, "canceled", "", "已中止")
	j, _, _ = hub.GetJob(jobID)
	if j.Status != "canceled" {
		t.Fatalf("final status=%q", j.Status)
	}
	if hub.CancelJob(jobID) {
		t.Fatal("cancel of finished job should return false")
	}
}
