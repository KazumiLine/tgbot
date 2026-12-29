package tools

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DeadlineExtender is implemented by a turn context whose deadline can be
// pushed back (pipeline job budget).
type DeadlineExtender interface {
	ExtendFor(d time.Duration)
}

type deadlineExtenderKey struct{}

// WithDeadlineExtender attaches the extender for the turn context.
func WithDeadlineExtender(ctx context.Context, e DeadlineExtender) context.Context {
	return context.WithValue(ctx, deadlineExtenderKey{}, e)
}

// cursorPostRunReserve is the time left to the turn after Cursor returns,
// so the model can verify the change (build/test) and reply before the
// wrap-up reserve.
const cursorPostRunReserve = 10 * time.Minute

// DefaultCursorBudget is the default for the cursor_job_budget_minutes
// setting: the Cursor run's own limit, and the time the job gets from the
// moment cursor_task starts.
const DefaultCursorBudget = 30 * time.Minute

// CursorBudgetSettingKey is the settings key (minutes) for the Cursor budget.
const CursorBudgetSettingKey = "cursor_job_budget_minutes"

// ParseCursorBudget converts a minutes setting to a duration; invalid or
// non-positive values fall back to DefaultCursorBudget.
func ParseCursorBudget(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultCursorBudget
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > 240 {
		return DefaultCursorBudget
	}
	return time.Duration(n) * time.Minute
}

// CursorBudget returns the configured Cursor budget for this Deps.
func (d *Deps) CursorBudget() time.Duration {
	if d == nil || d.Store == nil {
		return DefaultCursorBudget
	}
	return ParseCursorBudget(d.Store.GetSetting(CursorBudgetSettingKey))
}

// cursorRunContext gives a Cursor run its own deadline (timeout),
// independent of the turn's deadline, while still honouring an explicit
// cancellation of the turn (session abort). When the turn context can be
// extended, its budget is pushed to timeout + reserve so the turn does not
// expire while Cursor is running or right after it returns.
func cursorRunContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if e, ok := ctx.Value(deadlineExtenderKey{}).(DeadlineExtender); ok && e != nil {
		e.ExtendFor(timeout + cursorPostRunReserve)
	}
	base := context.WithoutCancel(ctx)
	cctx, cancel := context.WithTimeout(base, timeout)
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	})
	return cctx, func() {
		stop()
		cancel()
	}
}

// CursorRunContextForTest exposes cursorRunContext to tests in other packages.
func CursorRunContextForTest(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return cursorRunContext(ctx, timeout)
}
