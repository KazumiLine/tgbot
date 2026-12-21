package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"tgagent/internal/store"
)

func newTestService(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st)
}

func TestEnabledCap20(t *testing.T) {
	s := newTestService(t)
	for i := 0; i < MaxEnabledPerAccount; i++ {
		if _, err := s.Create("a1", fmt.Sprintf("r%d", i), "routine", "do", 0, 60); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := s.Create("a1", "one-too-many", "routine", "do", 0, 60); err == nil {
		t.Fatal("21st enabled routine should be rejected")
	}
	// Tool surface goes through the same check.
	if _, err := s.CreateRoutineJSON("a1", "x", "routine", "do", 0, 60); err == nil {
		t.Fatal("CreateRoutineJSON should enforce cap")
	}
	// Another account is unaffected; disabled routines don't count.
	if _, err := s.Create("a2", "ok", "routine", "do", 0, 60); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateFull(Routine{AccountID: "a1", Name: "off", Kind: "routine",
		Prompt: "do", IntervalMinutes: 60, Enabled: false}); err != nil {
		t.Fatalf("disabled create should pass: %v", err)
	}
}

func TestTriggerAndGoalFields(t *testing.T) {
	s := newTestService(t)
	ev, err := s.CreateFull(Routine{AccountID: "a1", Name: "ev", Kind: "routine", Prompt: "react",
		IntervalMinutes: 60, Enabled: true, TriggerType: "event", TriggerCondition: "有人提到出貨"})
	if err != nil {
		t.Fatal(err)
	}
	if ev.NextRunAt != "" {
		t.Fatalf("event routine must not be timer-scheduled: %q", ev.NextRunAt)
	}
	list, err := s.ListEventRoutines("a1")
	if err != nil || len(list) != 1 || list[0].TriggerCondition != "有人提到出貨" {
		t.Fatalf("event list=%+v err=%v", list, err)
	}
	if _, err := s.CreateFull(Routine{AccountID: "a1", Name: "bad", Kind: "goal",
		Prompt: "x", IntervalMinutes: 60, Enabled: true}); err == nil {
		t.Fatal("goal without outcome should fail")
	}
	if _, err := s.CreateFull(Routine{AccountID: "a1", Name: "bad2", Kind: "routine",
		Prompt: "x", IntervalMinutes: 60, Enabled: true, TriggerType: "event"}); err == nil {
		t.Fatal("event without condition should fail")
	}
	goal, err := s.CreateFull(Routine{AccountID: "a1", Name: "g", Kind: "goal", Prompt: "work",
		Outcome: "報告已寄出", IntervalMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("a1", goal.ID)
	if err != nil || got.Outcome != "報告已寄出" || got.Kind != "goal" {
		t.Fatalf("goal=%+v err=%v", got, err)
	}
}

func TestTriggerRunsAndRoutineNotSelfDisabled(t *testing.T) {
	s := newTestService(t)
	var ran []string
	s.Run = func(ctx context.Context, r Routine) error {
		ran = append(ran, r.Prompt)
		return nil // result text claiming completion is pipeline-side; scheduler never disables
	}
	r, err := s.CreateFull(Routine{AccountID: "a1", Name: "wh", Kind: "routine", Prompt: "base",
		IntervalMinutes: 60, Enabled: true, TriggerType: "webhook"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "a1", r.ID, "[webhook] payload"); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 || !strings.Contains(ran[0], "payload") {
		t.Fatalf("ran=%v", ran)
	}
	got, _ := s.Get("a1", r.ID)
	if !got.Enabled || got.LastStatus != "ok" {
		t.Fatalf("routine should stay enabled: %+v", got)
	}
	if err := s.Trigger(context.Background(), "other", r.ID, ""); err == nil {
		t.Fatal("cross-account trigger should fail")
	}
	if err := s.SetEnabled("a1", r.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "a1", r.ID, ""); err == nil {
		t.Fatal("disabled trigger should fail")
	}
}
