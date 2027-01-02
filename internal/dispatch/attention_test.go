package dispatch

import (
	"testing"
	"time"
)

func TestAssessAttentionStagesAndRanks(t *testing.T) {
	now := time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	cases := []struct {
		name      string
		task      *Task
		wantStage Stage
		wantRank  int // -1 = no attention
		wantCode  string
		overdue   bool
	}{
		{"approval", &Task{Status: StatusWaitingApproval, UpdatedAt: ts(-time.Hour), WakeAt: ts(time.Hour)},
			StageWaitingApproval, 0, "waiting_approval", false},
		{"approval overdue", &Task{Status: StatusWaitingApproval, UpdatedAt: ts(-25 * time.Hour), WakeAt: ts(-time.Hour)},
			StageWaitingApproval, 0, "waiting_approval", true},
		{"input", &Task{Status: StatusWaitingInput, UpdatedAt: ts(-time.Hour), WakeAt: ts(time.Hour)},
			StageWaitingInput, 1, "waiting_input", false},
		{"failed undelivered", &Task{Status: StatusFailed, FinishedAt: ts(-time.Hour)},
			StageFinished, 2, "failure_needs_human", false},
		{"failed delivered leaves list", &Task{Status: StatusFailed, FinishedAt: ts(-time.Hour), DeliveredAt: ts(-time.Minute)},
			StageFinished, -1, "", false},
		{"paused budget class", &Task{Status: StatusPaused, ErrorClass: "budget", UpdatedAt: ts(-time.Hour)},
			StageWaitingBudget, 3, "paused_budget", false},
		{"paused token exhausted", &Task{Status: StatusPaused, TokenBudget: 100, TokenUsed: 100, UpdatedAt: ts(-time.Hour)},
			StageWaitingBudget, 3, "paused_budget", false},
		{"paused iter exhausted", &Task{Status: StatusPaused, IterBudget: 5, IterUsed: 5, UpdatedAt: ts(-time.Hour)},
			StageWaitingBudget, 3, "paused_budget", false},
		{"paused other needs decision", &Task{Status: StatusPaused, ErrorClass: "transient", UpdatedAt: ts(-time.Hour)},
			StageWaitingInput, 5, "paused_needs_decision", false},
		{"running healthy", &Task{Status: StatusRunning, ProgressAt: ts(-time.Minute), LeaseUntil: ts(time.Minute)},
			StageRunning, -1, "", false},
		{"running stale", &Task{Status: StatusRunning, ProgressAt: ts(-20 * time.Minute), LeaseUntil: ts(time.Minute)},
			StageRunning, 4, "stale_running", true},
		{"running lease expired", &Task{Status: StatusRunning, ProgressAt: ts(-time.Minute), LeaseUntil: ts(-time.Minute)},
			StageRunning, 4, "lease_expired", true},
		{"running deadline soon", &Task{Status: StatusRunning, ProgressAt: ts(-time.Minute), LeaseUntil: ts(time.Minute), DeadlineAt: ts(10 * time.Minute)},
			StageRunning, 4, "deadline_soon", false},
		{"queued fresh", &Task{Status: StatusQueued, CreatedAt: ts(-time.Minute)},
			StageQueued, -1, "", false},
		{"queued stuck", &Task{Status: StatusQueued, CreatedAt: ts(-time.Hour)},
			StageQueued, 4, "queued_stuck", true},
		{"queued backoff not stuck", &Task{Status: StatusQueued, CreatedAt: ts(-time.Hour), WakeAt: ts(time.Hour)},
			StageQueued, -1, "", false},
		{"queued deadline overdue", &Task{Status: StatusQueued, CreatedAt: ts(-time.Minute), DeadlineAt: ts(-time.Minute)},
			StageQueued, 4, "deadline_overdue", true},
		{"done delivered", &Task{Status: StatusDone, FinishedAt: ts(-time.Hour), DeliveredAt: ts(-time.Minute)},
			StageFinished, -1, "", false},
		{"done undelivered past grace", &Task{Status: StatusDone, FinishedAt: ts(-time.Hour)},
			StageFinished, 5, "undelivered_result", true},
		{"done undelivered within grace", &Task{Status: StatusDone, FinishedAt: ts(-time.Minute)},
			StageFinished, -1, "", false},
		{"cancelled silent", &Task{Status: StatusCancelled, FinishedAt: ts(-time.Hour)},
			StageFinished, -1, "", false},
	}
	for _, c := range cases {
		stage, att := AssessAttention(c.task, now)
		if stage != c.wantStage {
			t.Errorf("%s: stage=%s want %s", c.name, stage, c.wantStage)
		}
		if c.wantRank < 0 {
			if att != nil {
				t.Errorf("%s: attention=%+v want nil", c.name, att)
			}
			continue
		}
		if att == nil || att.Rank != c.wantRank || att.ReasonCode != c.wantCode || att.Overdue != c.overdue {
			t.Errorf("%s: attention=%+v want rank=%d code=%s overdue=%v",
				c.name, att, c.wantRank, c.wantCode, c.overdue)
		}
	}
}

func TestSortAttentionPriorityThenLongestWaiting(t *testing.T) {
	now := time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)
	mk := func(id string, status Status, updatedAgo time.Duration) AttentionItem {
		task := &Task{ID: id, Status: status,
			CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339),
			UpdatedAt: now.Add(-updatedAgo).Format(time.RFC3339),
			WakeAt:    now.Add(time.Hour).Format(time.RFC3339)}
		stage, att := AssessAttention(task, now)
		return AttentionItem{Task: task, Stage: stage, Attention: att}
	}
	items := []AttentionItem{
		mk("stale", StatusRunning, 0),
		mk("input-new", StatusWaitingInput, 10*time.Minute),
		mk("approval", StatusWaitingApproval, 5*time.Minute),
		mk("input-old", StatusWaitingInput, time.Hour),
	}
	// Make the running one stale via old progress.
	items[0].Task.ProgressAt = now.Add(-time.Hour).Format(time.RFC3339)
	items[0].Task.LeaseUntil = now.Add(time.Minute).Format(time.RFC3339)
	_, items[0].Attention = AssessAttention(items[0].Task, now)

	SortAttention(items)
	want := []string{"approval", "input-old", "input-new", "stale"}
	for i, id := range want {
		if items[i].Task.ID != id {
			t.Fatalf("order[%d]=%s want %s (all: %v)", i, items[i].Task.ID, id, items)
		}
	}
}
