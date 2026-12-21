package scheduler

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseCronAndNextTaipei(t *testing.T) {
	loc, err := LoadLocation("Asia/Taipei")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ParseCron("0 9 * * *")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-12-21 08:30 Taipei -> same day 09:00 Taipei
	ref := time.Date(2026, 12, 21, 8, 30, 0, 0, loc)
	next := spec.Next(ref, loc)
	want := time.Date(2026, 12, 21, 9, 0, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("got %s, want %s", next, want)
	}
	// 2026-12-21 09:00 Taipei -> next day 09:00 Taipei
	next2 := spec.Next(want, loc)
	want2 := time.Date(2026, 12, 22, 9, 0, 0, 0, loc)
	if !next2.Equal(want2) {
		t.Fatalf("got %s, want %s", next2, want2)
	}

	// Weekday cron: 30 8 * * 1-5 (Mon-Fri). 2026-12-25 is Fri -> next after 09:00 is Mon 2026-12-28 08:30
	wdSpec, err := ParseCron("30 8 * * 1-5")
	if err != nil {
		t.Fatal(err)
	}
	fri := time.Date(2026, 12, 25, 9, 0, 0, 0, loc)
	gotMon := wdSpec.Next(fri, loc)
	wantMon := time.Date(2026, 12, 28, 8, 30, 0, 0, loc)
	if !gotMon.Equal(wantMon) {
		t.Fatalf("weekday next got %s, want %s", gotMon, wantMon)
	}

	if _, err := ParseCron("bad cron"); err == nil {
		t.Fatal("invalid cron should fail")
	}
	if _, err := ParseCron("99 * * * *"); err == nil {
		t.Fatal("out-of-range minute should fail")
	}
}

func TestOneShotRunAtAutoDisables(t *testing.T) {
	s := newTestService(t)
	loc, _ := LoadLocation("Asia/Taipei")
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, loc)
	s.nowFn = func() time.Time { return now }

	var runs atomic.Int32
	done := make(chan struct{}, 2)
	s.Run = func(ctx context.Context, r Routine) error {
		runs.Add(1)
		done <- struct{}{}
		return nil
	}

	// Relative +5m one-shot (no 15m floor!)
	r, err := s.CreateFull(Routine{
		AccountID: "a1", Name: "remind", Kind: "routine",
		Prompt: "提醒開會", RunAt: "+5m", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Timezone != DefaultTimezone {
		t.Fatalf("timezone = %q, want %q", r.Timezone, DefaultTimezone)
	}

	// Not due yet at +4m
	now = now.Add(4 * time.Minute)
	s.tick(context.Background())
	time.Sleep(30 * time.Millisecond)
	if runs.Load() != 0 {
		t.Fatalf("should not fire before run_at")
	}

	// Due at +5m
	now = now.Add(1 * time.Minute)
	s.tick(context.Background())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("one-shot routine did not run")
	}

	// Second tick must not re-fire; routine must be disabled
	s.tick(context.Background())
	time.Sleep(30 * time.Millisecond)
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	got, err := s.Get("a1", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled || got.NextRunAt != "" {
		t.Fatalf("one-shot should be disabled after run: %+v", got)
	}
}

func TestCronTickUpdateAndToggle(t *testing.T) {
	s := newTestService(t)
	loc, _ := LoadLocation("Asia/Taipei")
	now := time.Date(2026, 12, 21, 8, 55, 0, 0, loc)
	s.nowFn = func() time.Time { return now }

	out, err := s.CreateRoutineFullJSON("a1", `{"name":"daily","prompt":"早安回報","cron_expr":"0 9 * * *","timezone":"Asia/Taipei"}`)
	if err != nil {
		t.Fatal(err)
	}
	var created Routine
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatal(err)
	}
	if created.CronExpr != "0 9 * * *" {
		t.Fatalf("cron_expr = %q", created.CronExpr)
	}

	// Pause & resume via SetEnabledJSON
	if _, err := s.SetEnabledJSON("a1", created.ID, false); err != nil {
		t.Fatal(err)
	}
	paused, _ := s.Get("a1", created.ID)
	if paused.Enabled || paused.NextRunAt != "" {
		t.Fatalf("expected paused: %+v", paused)
	}
	if _, err := s.SetEnabledJSON("a1", created.ID, true); err != nil {
		t.Fatal(err)
	}

	// Update cron expression
	updJSON, err := s.UpdateRoutineJSON("a1", created.ID, `{"cron_expr":"30 9 * * *"}`)
	if err != nil {
		t.Fatal(err)
	}
	var upd Routine
	_ = json.Unmarshal([]byte(updJSON), &upd)
	if upd.CronExpr != "30 9 * * *" {
		t.Fatalf("updated cron_expr = %q", upd.CronExpr)
	}
	wantNext := time.Date(2026, 12, 21, 9, 30, 0, 0, loc).UTC().Format(time.RFC3339)
	if upd.NextRunAt != wantNext {
		t.Fatalf("next_run_at = %q, want %q", upd.NextRunAt, wantNext)
	}
}
