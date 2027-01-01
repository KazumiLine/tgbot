package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

// Taint-lite (design §9/§10 Phase 3, nanoMuse Sentinel concept
// reimplemented, no GPL code): once a run has read private data
// (people private_notes, the credential vault, wallet state), an
// external-send tool (message/photo/document/poll to ANOTHER chat,
// message_bot to another account, cursor_task to the external
// Cursor service) requires operator approval unless a scoped grant
// covers that exact recipient/target. Grants live in the existing
// approval_grants table (kind='taint', pattern carries the
// recipient), so the admin backend can inspect/revoke them and the
// Telegram tiered-approval flow (approve <id> [chat|always])
// creates them. A one-time approval mints a short-lived once-token
// the retry consumes.
//
// Taint is tracked per run AND persisted per (account, chat) for a
// sliding window: private data read in one turn sits in that chat's
// history, so a later turn of the same chat sending outward is
// gated too. A different chat never saw the private data (people
// notes are redacted outside the operator private chat), so it is
// not tainted. This is deliberately not a full taint engine:
// browser form submits and bash network calls are out of scope
// (bash stays under its own destructive/sudo gates).

// taintWindow is how long a chat stays tainted after a private
// read (refreshed on each source read).
const taintWindow = 2 * time.Hour

// taintSourceLabel classifies private-data source tools. Returns
// "" for non-sources. people tools only expose private_notes in
// the operator private chat, so they taint only there.
func taintSourceLabel(spec Spec, tc core.ToolContext) string {
	switch spec.Name {
	case "person_get", "person_list", "person_upsert":
		if personPrivateVisible(tc) {
			return "people_private"
		}
	case "vault_list", "browser_fill_credential":
		return "vault"
	case "wallet_list", "wallet_balances", "payment_propose",
		"wallet_connect_request_payment", "wallet_connect_status",
		"wallet_connect_list":
		return "wallet"
	}
	return ""
}

// taintSinkPattern classifies external-send tools and returns the
// scoped-grant pattern for this call (recipient-scoped), or ""
// when the call is not an external send. Sending to the run's own
// chat is not external.
func taintSinkPattern(spec Spec, tc core.ToolContext, args json.RawMessage) string {
	switch spec.Name {
	case "tg_send_message", "tg_send_photo", "tg_send_document", "tg_send_poll", "send_buttons":
		chatID := argInt(args, "chat_id")
		if chatID == 0 || chatID == tc.ChatID {
			return ""
		}
		return fmt.Sprintf("taint:%s:chat=%d", spec.Name, chatID)
	case "message_bot":
		to := strings.TrimSpace(argStr(args, "to_account_id"))
		if to == "" || to == tc.AccountID {
			return ""
		}
		return "taint:message_bot:account=" + to
	case "cursor_task", "cursor_followup":
		ws := strings.TrimSpace(argStr(args, "workspace"))
		if ws == "" {
			ws = "default"
		}
		return "taint:" + spec.Name + ":workspace=" + ws
	case "dispatch_task":
		// A cursor brief leaves the machine (external Cursor
		// service), so dispatching one from a tainted chat is an
		// external send of whatever the brief contains. A subagent
		// brief stays inside this process/model path; if that
		// subagent later sends outward, the per-chat taint window
		// gates it at that sink.
		if !strings.EqualFold(strings.TrimSpace(argStr(args, "kind")), "cursor") {
			return ""
		}
		ws := strings.TrimSpace(argStr(args, "workspace"))
		if ws == "" {
			ws = "default"
		}
		return "taint:dispatch_task:cursor:workspace=" + ws
	}
	return ""
}

func taintSettingKey(accountID string, chatID int64) string {
	return fmt.Sprintf("taint:%s:%d", accountID, chatID)
}

// chatTaintSources returns the persisted taint sources for the
// chat when still inside the window.
func (d *Deps) chatTaintSources(tc core.ToolContext) []string {
	if d.Store == nil {
		return nil
	}
	raw := d.Store.GetSetting(taintSettingKey(tc.AccountID, tc.ChatID))
	if raw == "" {
		return nil
	}
	// Format: unix_expiry|source1,source2
	expStr, sources, ok := strings.Cut(raw, "|")
	if !ok {
		return nil
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return nil
	}
	if sources == "" {
		return nil
	}
	return strings.Split(sources, ",")
}

// markTaint records a private-data read: per-run state plus the
// persisted per-chat window (merged sources, refreshed expiry).
func (d *Deps) markTaint(tc core.ToolContext, label string) {
	rs := d.runStateFor(tc.RunID)
	d.mu.Lock()
	if rs.taint == nil {
		rs.taint = map[string]bool{}
	}
	rs.taint[label] = true
	d.mu.Unlock()
	if d.Store == nil {
		return
	}
	merged := map[string]bool{label: true}
	for _, s := range d.chatTaintSources(tc) {
		merged[s] = true
	}
	var list []string
	for s := range merged {
		list = append(list, s)
	}
	expiry := time.Now().Add(taintWindow).Unix()
	_ = d.Store.SetSetting(taintSettingKey(tc.AccountID, tc.ChatID),
		fmt.Sprintf("%d|%s", expiry, strings.Join(list, ",")))
	d.Store.AuditTask(tc.AccountID, normalizeInitiator(tc.Initiator), "taint_source",
		label, "chat tainted for external sends", "", tc.TaskID)
}

// runTaintSources merges per-run and persisted chat taint.
func (d *Deps) runTaintSources(tc core.ToolContext) []string {
	seen := map[string]bool{}
	var out []string
	rs := d.runStateFor(tc.RunID)
	d.mu.Lock()
	for s := range rs.taint {
		seen[s] = true
		out = append(out, s)
	}
	d.mu.Unlock()
	for _, s := range d.chatTaintSources(tc) {
		if !seen[s] {
			out = append(out, s)
		}
	}
	return out
}

func (d *Deps) taintEnabled() bool {
	if d.Store == nil {
		return true // fail closed when a gate decision is needed
	}
	return dispatch.ParseBoolSetting(d.Store.GetSetting("taint_lite_enabled"), true)
}

// taintGate runs before a sink tool executes. Nil = proceed.
// A blocked call returns a descriptive error the model can relay;
// the approval (when wired) is already recorded and the operator
// notified, and a background task is parked waiting_approval so
// the operator's approve/deny signals it awakeable-style.
func (d *Deps) taintGate(ctx context.Context, tc core.ToolContext, spec Spec, args json.RawMessage) error {
	if !d.taintEnabled() {
		return nil
	}
	pattern := taintSinkPattern(spec, tc, args)
	if pattern == "" {
		return nil
	}
	sources := d.runTaintSources(tc)
	if len(sources) == 0 {
		return nil
	}
	initiator := auditInitiator(tc, spec.Name)
	// Scoped grant covering this exact recipient/target.
	if d.TaintGrant != nil && d.TaintGrant(tc.AccountID, tc.ChatID, pattern) {
		if d.Store != nil {
			d.Store.AuditTask(tc.AccountID, initiator, "taint_gate", pattern,
				"allowed by scoped grant; sources="+strings.Join(sources, ","), "", tc.TaskID)
		}
		return nil
	}
	// One-time approval token from a recent approve <id>.
	if d.TaintOnceConsume != nil && d.TaintOnceConsume(tc.AccountID, tc.ChatID, tc.TaskID, pattern) {
		if d.Store != nil {
			d.Store.AuditTask(tc.AccountID, initiator, "taint_gate", pattern,
				"allowed by one-time approval; sources="+strings.Join(sources, ","), "", tc.TaskID)
		}
		return nil
	}
	summary := fmt.Sprintf("本對話讀過私人資料（%s），%s 要對外傳送（%s），需操作者核准。",
		strings.Join(sources, ","), spec.Name, pattern)
	if d.Store != nil {
		d.Store.AuditTask(tc.AccountID, initiator, "taint_gate", pattern,
			"blocked pending approval; sources="+strings.Join(sources, ","), "", tc.TaskID)
	}
	if d.RequestApproval == nil {
		return fmt.Errorf("taint-lite 攔截：%s 目前無法送審（approval 通道未接），已拒絕執行。", summary)
	}
	// Payload is "pattern :: summary"; PatternFor(kind=taint)
	// extracts the pattern for grant matching.
	id, err := d.RequestApproval(ctx, tc, "taint", pattern+" :: "+summary)
	if err != nil {
		return fmt.Errorf("taint-lite 攔截：%s 送審失敗（%v），已拒絕執行。", summary, err)
	}
	// Grant race: RequestApproval auto-approved via a grant that
	// landed between our check and now — the approval row is
	// already approved, so proceed.
	if d.Store != nil {
		var status string
		_ = d.Store.DB().QueryRow(`SELECT status FROM approvals WHERE id=?`, id).Scan(&status)
		if status == "approved" {
			return nil
		}
	}
	// Background task: park waiting_approval; approve/deny signals
	// it (task_wait link), no goroutine polls.
	if tc.TaskID != "" && d.ParkTaskForApproval != nil {
		_ = d.ParkTaskForApproval(tc, id, summary)
		return fmt.Errorf("taint-lite 攔截：%s 已送審 id=%s，任務已停等核准；核准後會自動喚醒，請結束本回合、不要重試此工具。", summary, id)
	}
	return fmt.Errorf("taint-lite 攔截：%s 已送審 id=%s，請告知使用者在私訊核准（approve %s / approve %s chat / approve %s always）後再重試。", summary, id, id, id, id)
}

// afterToolSuccess marks taint sources after a successful call.
func (d *Deps) afterToolSuccess(tc core.ToolContext, spec Spec) {
	if !d.taintEnabled() {
		return
	}
	if label := taintSourceLabel(spec, tc); label != "" {
		d.markTaint(tc, label)
	}
}
