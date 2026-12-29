package tools

import (
	"context"
	"strings"
	"time"

	"github.com/chromedp/chromedp"

	"tgagent/internal/core"
)

// Captcha / human-verification detection.
//
// On 2026-12-29 a SurferCloud login hit a Geetest icon-click CAPTCHA. The
// browser retry guard then stopped the run and told the model to "reply to
// the user with what blocked you and the options", and the graceful wrap-up
// stripped every tool, so browser_handoff could not be called at all. The
// model reported that it stopped instead of offering the remote browser.
//
// This file detects human-only verification steps in browser tool output or
// on the live page and appends a hint telling the model to call
// browser_handoff. The retry-limit stop now also asks for browser_handoff,
// and the wrap-up keeps browser_handoff available.

var captchaMarkers = []string{
	"geetest", "recaptcha", "hcaptcha", "h-captcha", "cf-turnstile", "turnstile",
	"captcha", "verify you are human", "are you human", "i'm not a robot", "i am not a robot",
	"驗證碼", "验证码", "真人驗證", "真人验证", "人機驗證", "人机验证", "滑塊驗證", "滑块验证",
	"請完成安全驗證", "请完成安全验证", "點選圖中", "点击图中",
}

// detectCaptchaMarker returns the first captcha/verification marker found in
// text (case-insensitive), or "".
func detectCaptchaMarker(text string) string {
	if text == "" {
		return ""
	}
	low := strings.ToLower(text)
	for _, m := range captchaMarkers {
		if strings.Contains(low, m) {
			return m
		}
	}
	return ""
}

// captchaProbeJS looks for visible captcha widgets or verification wording on
// the current page and returns the matched marker or "".
const captchaProbeJS = `(() => {
  const vis = (el) => { if (!el) return false; const r = el.getBoundingClientRect(); const st = getComputedStyle(el); return r.width > 20 && r.height > 20 && st.visibility !== 'hidden' && st.display !== 'none'; };
  const sels = [['geetest','[class*="geetest"]'],['recaptcha','iframe[src*="recaptcha"], .g-recaptcha'],['hcaptcha','iframe[src*="hcaptcha"], .h-captcha'],['turnstile','iframe[src*="challenges.cloudflare"], .cf-turnstile, [class*="turnstile"]'],['captcha','iframe[src*="captcha"], [id*="captcha" i], [class*="captcha" i]']];
  for (const [name, sel] of sels) { for (const el of document.querySelectorAll(sel)) { if (vis(el)) return name; } }
  const t = ((document.body && document.body.innerText) || '').toLowerCase().slice(0, 20000);
  for (const m of ['verify you are human','are you human',"i'm not a robot",'驗證碼','验证码','請完成安全驗證','请完成安全验证']) { if (t.includes(m)) return m; }
  return '';
})()`

// captchaProbe is overridable in tests.
var captchaProbe = func(d *Deps) string {
	browserMu.Lock()
	bctx := browserCtx
	browserMu.Unlock()
	if bctx == nil || bctx.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(bctx, 4*time.Second)
	defer cancel()
	out, err := chromedp.Run(ctx, chromedp.Evaluate[string](captchaProbeJS))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

const browserHandoffHint = "\n[系統提示] 頁面出現驗證碼或只有人能完成的驗證（%s）。不要自己反覆嘗試，也不要叫對方自己去開網站；請立刻呼叫 browser_handoff，在這個聊天室送出遠端瀏覽器按鈕讓對方接手，並用一句口語說明要請他做什麼，然後等對方回覆完成再繼續原本的任務。"

// browserHandoffHintFor returns a hint to append to a browser tool result
// when the result or the live page indicates a captcha / human verification.
// At most one hint per run until browser_handoff is called.
func (d *Deps) browserHandoffHintFor(rs *runState, tc core.ToolContext, toolName, args, out string) string {
	if d == nil || rs == nil || !isBrowserTool(toolName) {
		return ""
	}
	d.mu.Lock()
	rs.browserUsed = true
	if toolName == "browser_handoff" {
		rs.browserHandoffCalled = true
	}
	d.mu.Unlock()
	if toolName == "browser_handoff" {
		return ""
	}
	marker := detectCaptchaMarker(out)
	if marker == "" && d.BrowserDir != "" {
		switch toolName {
		case "browser_screenshot", "browser_click", "browser_eval", "browser_read", "browser_navigate", "browser_type", "browser_fill_credential":
			marker = captchaProbe(d)
		}
	}
	if marker == "" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rs.captchaSeen = marker
	if rs.captchaHinted || rs.browserHandoffCalled {
		return ""
	}
	rs.captchaHinted = true
	return strings.Replace(browserHandoffHint, "%s", marker, 1)
}

// BrowserHandoffState reports, for runID, whether browser tools were used,
// whether a captcha/verification marker was seen, whether the browser retry
// guard stopped the run, and whether browser_handoff was already called.
func (d *Deps) BrowserHandoffState(runID string) (browserUsed bool, captchaSeen string, retryStopped bool, handoffCalled bool) {
	if d == nil || runID == "" {
		return false, "", false, false
	}
	rs := d.runStateFor(runID)
	d.mu.Lock()
	defer d.mu.Unlock()
	return rs.browserUsed || rs.bURL != "", rs.captchaSeen, rs.stopReason == stopBrowserRetry, rs.browserHandoffCalled
}
