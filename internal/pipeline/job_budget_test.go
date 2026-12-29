package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"tgagent/internal/tools"
)

func TestJobBudgetExtendAndCancel(t *testing.T) {
	b := newJobBudget(80 * time.Millisecond)
	b.ExtendFor(2 * time.Second)
	time.Sleep(200 * time.Millisecond)
	if b.Err() != nil {
		t.Fatalf("extended budget expired early: %v", b.Err())
	}
	b.Cancel()
	select {
	case <-b.Done():
	case <-time.After(time.Second):
		t.Fatal("cancel did not close Done")
	}
	if !errors.Is(b.Err(), context.Canceled) {
		t.Fatalf("err=%v want canceled", b.Err())
	}
	b2 := newJobBudget(30 * time.Millisecond)
	<-b2.Done()
	if !errors.Is(b2.Err(), context.DeadlineExceeded) {
		t.Fatalf("err=%v want deadline", b2.Err())
	}
}

func TestCursorRunContextIgnoresTurnDeadlineButHonoursCancel(t *testing.T) {
	b := newJobBudget(40 * time.Millisecond)
	ctx := tools.WithDeadlineExtender(b, b)
	cctx, cancel := tools.CursorRunContextForTest(ctx, 5*time.Second)
	defer cancel()
	time.Sleep(120 * time.Millisecond)
	if cctx.Err() != nil {
		t.Fatalf("cursor context died with the turn deadline: %v", cctx.Err())
	}
	if b.Err() != nil {
		t.Fatalf("turn budget was not extended while cursor ran: %v", b.Err())
	}
	b.Cancel()
	select {
	case <-cctx.Done():
	case <-time.After(time.Second):
		t.Fatal("explicit cancel did not stop cursor context")
	}
}

func TestParseCursorBudget(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 30 * time.Minute, "abc": 30 * time.Minute, "0": 30 * time.Minute, "-5": 30 * time.Minute, "45": 45 * time.Minute} {
		if got := tools.ParseCursorBudget(in); got != want {
			t.Errorf("ParseCursorBudget(%q)=%v want %v", in, got, want)
		}
	}
}
