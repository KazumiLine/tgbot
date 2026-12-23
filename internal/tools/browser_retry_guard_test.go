package tools

import (
	"context"
	"sync/atomic"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"tgagent/internal/core"
)

var shotSeq atomic.Int64

func guardSpec(name string, fail bool, out func(args json.RawMessage) string) Spec {
	return Spec{
		Name: name, Category: CatChat, ReadOnly: true,
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			if fail {
				return "", errors.New("boom " + string(args))
			}
			if out != nil {
				return out(args), nil
			}
			return name + " ok " + string(args), nil
		},
	}
}

type guardCall struct {
	tool string
	args string
	fail bool
	out  string
}

// replayGuard runs calls in order and returns the 1-based index of the call
// after which LoopStopReason became non-empty (0 if never), plus the reason.
func replayGuard(t *testing.T, d *Deps, runID string, calls []guardCall) (int, string) {
	t.Helper()
	tc := core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true, RunID: runID}
	for i, c := range calls {
		args := c.args
		if args == "" {
			args = fmt.Sprintf(`{"i":%d}`, i)
		}
		spec := guardSpec(c.tool, c.fail, nil)
		if c.out != "" {
			o := c.out
			spec = guardSpec(c.tool, false, func(json.RawMessage) string { return o })
		}
		if c.tool == "browser_screenshot" && !c.fail {
			n := i
			spec.RunMulti = func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (*schema.ToolResult, error) {
				return &schema.ToolResult{Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText,
					Text: fmt.Sprintf("Screenshot saved to /tmp/screenshot-%s-%d.png [image/png]", tc.RunID, shotSeq.Add(1)+int64(n)*0)}}}, nil
			}
			if _, err := ExecuteMulti(context.Background(), d, tc, spec, json.RawMessage(args)); err != nil {
				t.Fatalf("call %d %s: %v", i, c.tool, err)
			}
		} else {
			_, _ = Execute(context.Background(), d, tc, spec, json.RawMessage(args))
		}
		if r := d.LoopStopReason(runID); r != "" {
			return i + 1, r
		}
	}
	return 0, ""
}

func rep(tool string, n int) []guardCall {
	var out []guardCall
	for i := 0; i < n; i++ {
		out = append(out, guardCall{tool: tool})
	}
	return out
}

func TestBrowserRetryGuardCaptchaLoopStopsEarly(t *testing.T) {
	// screenshot + 1 eval alternating, like the real Geetest runs.
	var calls []guardCall
	calls = append(calls, guardCall{tool: "browser_navigate", args: `{"url":"https://passport.example.com/login"}`})
	for i := 0; i < 20; i++ {
		calls = append(calls, guardCall{tool: "browser_screenshot", args: `{}`})
		calls = append(calls, guardCall{tool: "browser_eval"})
	}
	at, reason := replayGuard(t, &Deps{}, "run-captcha-alt", calls)
	if reason != stopBrowserRetry {
		t.Fatalf("reason=%q want %s (stopped at call %d)", reason, stopBrowserRetry, at)
	}
	if at == 0 || at > 8 {
		t.Fatalf("stopped at call %d, want within first ~7 browser calls", at)
	}

	// screenshot rounds with >= 2 eval/click attempts in between.
	calls = []guardCall{{tool: "browser_navigate", args: `{"url":"https://example.com/a"}`}}
	for i := 0; i < 10; i++ {
		calls = append(calls, guardCall{tool: "browser_screenshot", args: `{}`},
			guardCall{tool: "browser_eval"}, guardCall{tool: "browser_click"})
	}
	at, reason = replayGuard(t, &Deps{}, "run-captcha-rounds", calls)
	if reason != stopBrowserRetry || at > 11 {
		t.Fatalf("rounds: reason=%q at=%d", reason, at)
	}

	// eval-only clicking (no screenshots between many evals) then screenshots.
	calls = []guardCall{{tool: "browser_read", out: "https://example.com/reg\nTitle\ntext"}}
	calls = append(calls, rep("browser_eval", 12)...)
	calls = append(calls, guardCall{tool: "browser_screenshot", args: `{}`}, guardCall{tool: "browser_screenshot", args: `{}`}, guardCall{tool: "browser_screenshot", args: `{}`})
	_, reason = replayGuard(t, &Deps{}, "run-eval-only", calls)
	if reason != stopBrowserRetry {
		t.Fatalf("eval-only backstop: reason=%q", reason)
	}
}

func TestBrowserRetryGuardResetsOnNavigation(t *testing.T) {
	// Legit multi-page workflow: navigate -> screenshot -> click -> navigate -> fill -> click submit ...
	var calls []guardCall
	for p := 0; p < 6; p++ {
		calls = append(calls,
			guardCall{tool: "browser_navigate", args: fmt.Sprintf(`{"url":"https://example.com/p%d"}`, p)},
			guardCall{tool: "browser_screenshot", args: `{}`},
			guardCall{tool: "browser_eval"},
			guardCall{tool: "browser_click"},
			guardCall{tool: "browser_screenshot", args: `{}`},
			guardCall{tool: "browser_type"},
			guardCall{tool: "browser_click"},
		)
	}
	if at, reason := replayGuard(t, &Deps{}, "run-multipage", calls); reason != "" {
		t.Fatalf("multi-page workflow falsely stopped at call %d: %s", at, reason)
	}

	// URL change observed through browser_read (click led to a new page) resets too.
	calls = nil
	for p := 0; p < 6; p++ {
		calls = append(calls,
			guardCall{tool: "browser_click"},
			guardCall{tool: "browser_read", out: fmt.Sprintf("https://example.com/page%d\nTitle\ntext", p)},
			guardCall{tool: "browser_screenshot", args: `{}`},
			guardCall{tool: "browser_eval"},
			guardCall{tool: "browser_screenshot", args: `{}`},
			guardCall{tool: "browser_click"},
		)
	}
	if at, reason := replayGuard(t, &Deps{}, "run-urlchange", calls); reason != "" {
		t.Fatalf("URL-change workflow falsely stopped at call %d: %s", at, reason)
	}

	// Live location change probed after a click resets too.
	d := &Deps{}
	rid := "run-probe"
	d.noteBrowserURL(rid, "https://example.com/a")
	at, _ := replayGuard(t, d, rid, []guardCall{{tool: "browser_screenshot", args: `{}`}, {tool: "browser_eval"},
		{tool: "browser_screenshot", args: `{}`}, {tool: "browser_click"}})
	if at != 0 {
		t.Fatalf("premature stop at %d", at)
	}
	d.noteBrowserURL(rid, "https://example.com/b#section")
	if at, reason := replayGuard(t, d, rid, []guardCall{{tool: "browser_screenshot", args: `{}`}, {tool: "browser_eval"},
		{tool: "browser_screenshot", args: `{}`}}); reason != "" {
		t.Fatalf("after URL change stopped at %d: %s", at, reason)
	}
}

func TestBrowserRetryGuardNormalInspectionNotStopped(t *testing.T) {
	// Registration form inspection: a couple of screenshots and many evals that make progress.
	calls := []guardCall{
		{tool: "browser_read", out: "https://example.com/register\nT\nx"},
		{tool: "browser_eval"}, {tool: "browser_fill_credential"}, {tool: "browser_eval"},
		{tool: "browser_eval"}, {tool: "browser_click"}, {tool: "browser_read", out: "https://example.com/register\nT\nx"},
		{tool: "browser_screenshot", args: `{}`}, {tool: "view_image"}, {tool: "browser_eval"},
		{tool: "browser_eval"}, {tool: "browser_type"}, {tool: "browser_click"}, {tool: "browser_eval"},
		{tool: "browser_eval"}, {tool: "browser_click"}, {tool: "browser_read", out: "https://example.com/register\nT\nx"},
		{tool: "browser_screenshot", args: `{}`}, {tool: "view_image"}, {tool: "browser_eval"},
	}
	if at, reason := replayGuard(t, &Deps{}, "run-normal", calls); reason != "" {
		t.Fatalf("normal inspection falsely stopped at call %d: %s", at, reason)
	}
}

func TestSameToolFailureEarlyStop(t *testing.T) {
	calls := []guardCall{{tool: "bash"}, {tool: "browser_eval", fail: true}, {tool: "browser_eval", fail: true}, {tool: "bash"},
		{tool: "browser_eval", fail: true}, {tool: "browser_eval", fail: true}, {tool: "browser_eval", fail: true}}
	at, reason := replayGuard(t, &Deps{}, "run-fail3", calls)
	if reason != stopSameToolFails || at != 7 {
		t.Fatalf("reason=%q at=%d want %s at 7", reason, at, stopSameToolFails)
	}
	// Success resets the streak.
	calls = []guardCall{{tool: "bash", fail: true}, {tool: "bash", fail: true}, {tool: "bash"}, {tool: "bash", fail: true}, {tool: "bash", fail: true}}
	if _, reason := replayGuard(t, &Deps{}, "run-fail-reset", calls); reason == stopSameToolFails {
		t.Fatalf("streak should reset on success")
	}
}

func TestBrowserRetryGuardRunsAreIsolated(t *testing.T) {
	d := &Deps{}
	calls := rep("browser_screenshot", 4)
	for i := range calls {
		calls[i].args = "{}"
	}
	if _, reason := replayGuard(t, d, "iso-1", calls); reason != stopBrowserRetry {
		t.Fatalf("iso-1 reason=%q", reason)
	}
	if r := d.LoopStopReason("iso-2"); r != "" {
		t.Fatalf("iso-2 polluted: %q", r)
	}
	_ = strings.TrimSpace
}
