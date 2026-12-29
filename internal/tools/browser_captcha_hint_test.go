package tools

import (
	"context"
	"encoding/json"

	"github.com/cloudwego/eino/schema"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestDetectCaptchaMarker(t *testing.T) {
	for _, s := range []string{
		`{"geetest":true}`, "Please complete the reCAPTCHA", "hCaptcha challenge", "cf-turnstile",
		"Verify you are human", "頁面跳出驗證碼", "请完成安全验证",
	} {
		if detectCaptchaMarker(s) == "" {
			t.Errorf("expected marker in %q", s)
		}
	}
	for _, s := range []string{"", "Account Login Log in with Google", "clicked"} {
		if m := detectCaptchaMarker(s); m != "" {
			t.Errorf("unexpected marker %q in %q", m, s)
		}
	}
}

func TestBrowserCaptchaHintInjectedOnce(t *testing.T) {
	d := &Deps{}
	tc := core.ToolContext{AccountID: "a", ChatID: 1, RunID: "run-captcha", FullAccess: true}
	spec := guardSpec("browser_read", false, func(json.RawMessage) string {
		return "https://passport.example.com/login 請完成驗證 geetest"
	})
	out, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "browser_handoff") || !strings.Contains(out, "系統提示") {
		t.Fatalf("expected handoff hint, got %q", out)
	}
	out2, _ := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"x":1}`))
	if strings.Contains(out2, "系統提示") {
		t.Fatalf("hint should be injected once per run, got %q", out2)
	}
	used, captcha, _, called := d.BrowserHandoffState("run-captcha")
	if !used || captcha == "" || called {
		t.Fatalf("state used=%v captcha=%q called=%v", used, captcha, called)
	}

	plain := guardSpec("browser_read", false, func(json.RawMessage) string { return "https://example.com hello" })
	out3, _ := Execute(context.Background(), d, core.ToolContext{AccountID: "a", RunID: "run-plain"}, plain, json.RawMessage(`{}`))
	if strings.Contains(out3, "系統提示") {
		t.Fatalf("no hint expected, got %q", out3)
	}
}

func TestBrowserRetryLimitAsksForHandoff(t *testing.T) {
	d := &Deps{}
	tc := core.ToolContext{AccountID: "a", RunID: "run-retry-handoff", FullAccess: true}
	var last string
	for i := 0; i < 6 && d.LoopStopReason("run-retry-handoff") == ""; i++ {
		n := string(rune('0' + i))
		last, _ = Execute(context.Background(), d, tc, guardSpec("browser_click", false, nil), json.RawMessage(`{"i":`+n+`}`))
		last, _ = Execute(context.Background(), d, tc, guardSpec("browser_eval", false, nil), json.RawMessage(`{"i":`+n+`}`))
		shot := guardSpec("browser_screenshot", false, nil)
		shot.RunMulti = func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (*schema.ToolResult, error) {
			return &schema.ToolResult{Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: "Screenshot saved to /tmp/s.png [image/png]"}}}, nil
		}
		res, err := ExecuteMulti(context.Background(), d, tc, shot, json.RawMessage(`{"i":`+n+`}`))
		if err != nil {
			t.Fatal(err)
		}
		last = summarizeToolResult(res)
	}
	if d.LoopStopReason("run-retry-handoff") != stopBrowserRetry {
		t.Fatalf("expected retry stop, got %q (last=%q)", d.LoopStopReason("run-retry-handoff"), last)
	}
	if !strings.Contains(last, "browser_handoff") || strings.Contains(last, "請停止再試，直接回覆使用者") {
		t.Fatalf("retry-limit warning should ask for browser_handoff, got %q", last)
	}
	_, _, stopped, _ := d.BrowserHandoffState("run-retry-handoff")
	if !stopped {
		t.Fatal("BrowserHandoffState should report retry stop")
	}
}
