package tools

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Browser retry early-stop guardrail.
//
// Real runs stuck on a Geetest icon-click CAPTCHA burned all 40 iterations
// alternating browser_screenshot with browser_eval / browser_click on the
// same page. Those calls use different scripts/selectors each time and
// usually "succeed", so the exact-repeat / no_progress / cycle detectors
// never fired. This guardrail counts visual re-inspection cycles per page:
//
//   - a "page" lasts until a successful browser_navigate or an observed URL
//     change (browser_read output, or the live location probed after
//     click/eval/type/fill/screenshot);
//   - a screenshot round starts at a browser_screenshot and ends at the next
//     one; it counts as an attempt round when >= 2 browser_eval /
//     browser_click calls happened in between (look -> try -> look again);
//   - stop when attemptRounds >= 3, or screenshots on the page >= 4, or
//     screenshots >= 3 with >= 2 interactions on the page; plus
//     screenshots >= 2 && browserActs >= 12 as a backstop for eval-only
//     clicking (dispatchEvent inside browser_eval);
//   - stop after 3 consecutive failing calls of the same tool.
//
// When triggered, runState.stopReason is set so loopMiddleware strips tools
// on the next model call and asks for a final user-facing report.
const (
	browserAttemptRoundsStop = 3
	browserScreenshotsStop   = 4
	browserActsBackstop      = 12
	sameToolFailStop         = 3

	stopBrowserRetry  = "browser_retry_limit"
	stopSameToolFails = "same_tool_failures"
)

func isBrowserInteraction(name string) bool {
	switch name {
	case "browser_eval", "browser_click", "browser_type", "browser_fill_credential":
		return true
	}
	return false
}

func isBrowserTool(name string) bool {
	return strings.HasPrefix(name, "browser_")
}

// normalizeBrowserURL drops the fragment and a trailing slash so cosmetic
// differences do not look like a page change.
func normalizeBrowserURL(u string) string {
	u = strings.TrimSpace(u)
	if i := strings.IndexByte(u, '#'); i >= 0 {
		u = u[:i]
	}
	if len(u) > 1 {
		u = strings.TrimSuffix(u, "/")
	}
	return u
}

func (rs *runState) resetBrowserPage() {
	rs.bShots = 0
	rs.bActs = 0
	rs.bActsSinceShot = 0
	rs.bShotSeen = false
	rs.bRounds = 0
}

// noteBrowserURL records an observed page URL for runID; a change resets the
// per-page counters. Blank URLs are ignored.
func (d *Deps) noteBrowserURL(runID, raw string) {
	if d == nil || runID == "" {
		return
	}
	u := normalizeBrowserURL(raw)
	if u == "" {
		return
	}
	rs := d.runStateFor(runID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if rs.bURL != "" && rs.bURL != u {
		rs.resetBrowserPage()
	}
	rs.bURL = u
}

// probeBrowserURLAfter reads the live location after an interaction that may
// have navigated (link click, JS redirect, form submit). Skipped when no
// browser profile is configured (unit tests) — tests call noteBrowserURL.
func (d *Deps) probeBrowserURLAfter(runID, toolName string) {
	if d == nil || d.BrowserDir == "" || runID == "" {
		return
	}
	switch toolName {
	case "browser_click", "browser_eval", "browser_type", "browser_fill_credential", "browser_screenshot":
	default:
		return
	}
	if loc, err := browserOps.location(d); err == nil {
		d.noteBrowserURL(runID, loc)
	}
}

// recordBrowserRetryGuard updates per-page browser retry counters and the
// same-tool consecutive failure streak, returning a warning to append.
func (d *Deps) recordBrowserRetryGuard(rs *runState, toolName string, args json.RawMessage, out string, err error) string {
	if toolName == "call_tool" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	// Consecutive failures of the same tool.
	if err != nil {
		if rs.failTool == toolName {
			rs.failStreak++
		} else {
			rs.failTool = toolName
			rs.failStreak = 1
		}
		if rs.failStreak >= sameToolFailStop && rs.stopReason == "" {
			rs.stopReason = stopSameToolFails
			return fmt.Sprintf("\n⚠ 提早停止（same_tool_failures）：%s 已連續失敗 %d 次。請停止重試，直接回覆使用者：嘗試了什麼、卡在哪裡、接下來有哪些選項。", toolName, rs.failStreak)
		}
	} else {
		rs.failTool = ""
		rs.failStreak = 0
	}

	if !isBrowserTool(toolName) {
		return ""
	}
	switch toolName {
	case "browser_navigate":
		if err == nil {
			rs.resetBrowserPage()
			var a struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(args, &a)
			if u := normalizeBrowserURL(a.URL); u != "" {
				rs.bURL = u
			}
		}
		return ""
	case "browser_read":
		if err == nil {
			first := strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0])
			if strings.HasPrefix(first, "http://") || strings.HasPrefix(first, "https://") || first == "about:blank" {
				u := normalizeBrowserURL(first)
				if rs.bURL != "" && rs.bURL != u {
					rs.resetBrowserPage()
				}
				rs.bURL = u
			}
		}
	case "browser_screenshot":
		if rs.bShotSeen && rs.bActsSinceShot >= 2 {
			rs.bRounds++
		}
		rs.bShots++
		rs.bShotSeen = true
		rs.bActsSinceShot = 0
	default:
		if isBrowserInteraction(toolName) {
			rs.bActs++
			rs.bActsSinceShot++
		}
	}

	trigger := rs.bRounds >= browserAttemptRoundsStop ||
		rs.bShots >= browserScreenshotsStop ||
		(rs.bShots >= 3 && rs.bActs >= 2) ||
		(rs.bShots >= 3 && rs.bActs >= browserActsBackstop)
	if !trigger {
		return ""
	}
	if rs.stopReason == "" {
		rs.stopReason = stopBrowserRetry
	}
	return fmt.Sprintf("\n⚠ 提早停止（browser_retry_limit）：同一頁面已截圖 %d 次、操作/檢查 %d 次（看圖→嘗試→再看圖 %d 輪），頁面仍未前進，可能卡在驗證碼或無法自動完成的步驟。請停止再試；若 browser_handoff 可用，立刻呼叫 browser_handoff 在聊天室送出遠端瀏覽器按鈕交給對方接手，並用一句口語說明要請他做什麼，然後等對方完成再繼續，不要叫對方自己去開網站。只有 browser_handoff 無法使用時，才直接回覆使用者：嘗試了什麼、被什麼擋住。",
		rs.bShots, rs.bActs, rs.bRounds)
}
