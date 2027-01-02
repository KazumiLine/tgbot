package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/scheduler"
	"tgagent/internal/store"
)

// Authorization wiring (docs/design/002-authorization.md,
// 003-execution.md §4–6): pipeline supplies the verified facts
// (operator identity, accepted-chat policy, addressing, bot
// username) and internal/dispatch/authz.go owns the table. Every
// classification here only narrows what the pre-authz gates allowed:
// inferred strength never inherits full_access, cursor stays
// explicit-only, and a task whose mandate cannot be recorded is
// cancelled instead of running unmandated.

// admissionForDispatch classifies one dispatch/resume caller into an
// AdmissionInput from existing facts only:
//
//   - subagent/handoff runs (or any run owning a task): SourceSubagent,
//     allowlisted iff the parent task exists (legacy in-memory
//     subagents carry no task id; their parent run authorized them).
//   - operator private message: SourceOperatorDM (explicit).
//   - operator in a group / member / person: SourceAcceptedChat when
//     the chat policy is accepted (the accepted list is chat-level in
//     tgbot; there is no per-sender allowlist to consult), else
//     SourceGroupOther (ignore) — except the operator, whose identity
//     is verified even in a non-accepted group (OnMessage already
//     lets operator messages through there), classified
//     accepted-chat-shaped with allowlist=true so ambient operator
//     chatter caps at inferred instead of explicit.
//   - another bot (people-table username ends in "bot", Telegram's
//     reserved bot suffix; detection only ever narrows):
//     SourceBot, allowlisted iff the chat is accepted.
//   - routine/proactive/heartbeat/goal (operator-created schedule
//     firing): SourceSchedule, allowlisted (it exists and fired).
//   - anything else: SourceGroupOther (ignore, fail closed).
//
// Addressing: private chat, @mention/button (ToolContext.Mentioned),
// or a reply to one of the assistant's own messages. FullAccess is
// the chat policy fact (or operator-private, matching the existing
// tc.FullAccess derivation); it gates scope, never strength.
func (s *Service) admissionForDispatch(tc core.ToolContext) dispatch.AdmissionInput {
	pol := s.policy(tc.AccountID, tc.ChatID)
	operator := tc.Initiator == "operator"
	if !operator && tc.SenderID != 0 {
		if acct, err := s.LoadAccount(tc.AccountID); err == nil &&
			acct.OperatorUserID != 0 && tc.SenderID == acct.OperatorUserID &&
			(tc.Initiator == "member" || tc.Initiator == "person" || tc.Initiator == "") {
			operator = true
		}
	}
	adm := dispatch.AdmissionInput{
		Addressing: tc.ChatType == "private" || tc.Mentioned || s.repliesToAssistant(tc) ||
			// Group relaxation: the addressee judgment selected this
			// triggering message, or the configured operator sent it.
			(isGroupChat(tc.ChatType) && (tc.JudgmentSelected || operator)),
		FullAccess: pol.FullAccess || (operator && tc.ChatType == "private"),
	}
	switch {
	case tc.TaskID != "" || tc.Initiator == "subagent" || tc.Initiator == "handoff":
		adm.Source = dispatch.SourceSubagent
		adm.InAllowlist = true
		if tc.TaskID != "" {
			if reg := s.dispatchRegistry(); reg != nil {
				if _, err := reg.GetTask(tc.TaskID); err != nil {
					adm.InAllowlist = false // claimed parent does not exist
				}
			}
		}
	case operator && tc.ChatType == "private":
		adm.Source = dispatch.SourceOperatorDM
		adm.InAllowlist = true
	case tc.Initiator == "routine" || tc.Initiator == "proactive" ||
		tc.Initiator == "heartbeat" || tc.Initiator == "goal":
		adm.Source = dispatch.SourceSchedule
		adm.InAllowlist = true
	case s.senderIsBot(tc):
		adm.Source = dispatch.SourceBot
		adm.InAllowlist = pol.Found && pol.Accepted
	case operator:
		// Operator in a group: identity verified, but ambient
		// group talk is not a direct ask (002 §2 note 1).
		adm.Source = dispatch.SourceAcceptedChat
		adm.InAllowlist = true
	case tc.Initiator == "member" || tc.Initiator == "person" || tc.Initiator == "":
		if pol.Found && pol.Accepted {
			adm.Source = dispatch.SourceAcceptedChat
			adm.InAllowlist = true
		} else {
			adm.Source = dispatch.SourceGroupOther
		}
	default:
		adm.Source = dispatch.SourceGroupOther
	}
	return adm
}

// repliesToAssistant reports whether the trigger message replies to
// one of the assistant's own recorded messages (addressing fact).
func (s *Service) repliesToAssistant(tc core.ToolContext) bool {
	if tc.ReplyToID <= 0 || s.Memory == nil {
		return false
	}
	ref, err := s.Memory.FindByTGMsgID(tc.AccountID, tc.ChatID, tc.ReplyToID)
	return err == nil && ref != nil && ref.Role == "assistant"
}

// senderIsBot detects another bot account from the people table:
// Telegram bot usernames must end in "bot" (reserved suffix). A
// sender with no people row is not classified bot — detection only
// narrows (bot caps at inferred), never widens.
func (s *Service) senderIsBot(tc core.ToolContext) bool {
	if s.Memory == nil || tc.SenderID == 0 {
		return false
	}
	p, err := s.Memory.GetPerson(tc.AccountID, tc.SenderID)
	if err != nil || p == nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(p.Username)), "bot")
}

// mandateScope maps a guarded brief to its mandate scope. Payment
// is never a dispatch scope (existing operator-private gate).
func mandateScope(kind string, brief dispatch.Brief) dispatch.Scope {
	switch {
	case kind == "cursor":
		return dispatch.ScopeCursor
	case brief.ReadOnly:
		return dispatch.ScopeReadOnly
	case brief.FullAccess:
		return dispatch.ScopeFullAccess
	default:
		return dispatch.ScopeStandard
	}
}

// attachMandateAndSubscription records the immutable mandate and the
// follow-up subscription for a freshly created task. On any failure
// the task is cancelled (rollback) and the error returned: a task
// that could not record its authorization must not run unmandated.
// Callers invoke this only for created=true tasks; idempotent
// retries and legacy tasks keep whatever mandate state they have.
func (s *Service) attachMandateAndSubscription(reg *dispatch.Registry, mgr *dispatch.Manager,
	task *dispatch.Task, adm dispatch.AdmissionInput, strength dispatch.Strength, scope dispatch.Scope) error {
	if _, err := reg.CreateMandate(dispatch.Mandate{
		TaskID: task.ID, Strength: strength, Source: adm.Source, Scope: scope,
	}); err != nil {
		s.rollbackDispatchTask(reg, mgr, task.ID, "mandate creation failed")
		return fmt.Errorf("dispatch refused: mandate creation failed, task %s cancelled: %w", task.ID, err)
	}
	if task.ChatID != 0 {
		// Owner is the dispatching sender; sender 0 (routine/patrol)
		// gets a context-only subscription — follow-ups attach as
		// context and grant nobody steer authority.
		if _, err := reg.AddSubscription(dispatch.Subscription{
			ChatID: task.ChatID, TaskID: task.ID,
			Owner: task.SenderID, ContextOnly: task.SenderID == 0,
		}); err != nil {
			s.rollbackDispatchTask(reg, mgr, task.ID, "subscription creation failed")
			return fmt.Errorf("dispatch refused: subscription creation failed, task %s cancelled: %w", task.ID, err)
		}
	}
	return nil
}

// gateRoutineRun is the acceptance gate for a routine body firing
// (routine/proactive/heartbeat/goal), the counterpart of the
// inferred-dispatch gate in dispatchTaskTool: a routine is standing
// operator configuration, not a direct human ask, so it runs at
// inferred strength and observe/off must be able to hold it without
// disabling it. Every firing path funnels through RunRoutine —
// timer tick, event-condition match, webhook POST, manual trigger —
// so gating here covers all of them:
//
//   - schedule/event/manual: SourceSchedule, allowlisted (the
//     routine exists, is enabled, and fired).
//   - webhook: SourceWebhook, verified+allowlisted (the handler
//     verified the shared secret before Trigger; an unverified
//     webhook never reaches RunRoutine).
//
// The dedupe key carries the routine id and the trigger slot (the
// scheduled NextRunAt for timer firings; the firing minute for
// event/webhook/manual, which have no slot), so repeated ticks of
// the same slot record one decision. GateAcceptance appends the
// accept_mode, so observe→auto within a slot still records fresh.
//
// Returns proceed=false (with a recorded decision + audit/log) when
// policy observe/off holds the firing: the caller returns nil, no
// model runs, the routine stays enabled and its next slot fires as
// scheduled, and a goal routine is not judged achieved. A gate
// error fails closed. Dispatcher disabled: always proceed, no
// decision recorded (pre-gate behavior unchanged).
func (s *Service) gateRoutineRun(r scheduler.Routine) (bool, error) {
	if !s.dispatcherEnabled() {
		return true, nil
	}
	reg := s.dispatchRegistry()
	if reg == nil {
		return false, fmt.Errorf("routine %s gate: dispatch registry unavailable (fail closed)", r.ID)
	}
	trigger := r.TriggerType
	if trigger == "" {
		trigger = "schedule"
	}
	adm := dispatch.AdmissionInput{Source: dispatch.SourceSchedule, InAllowlist: true}
	if r.TriggerType == "webhook" {
		adm.Source = dispatch.SourceWebhook
		adm.Verified = true
	}
	slot := time.Now().UTC().Truncate(time.Minute).Format(time.RFC3339)
	if trigger == "schedule" && r.NextRunAt != "" {
		slot = r.NextRunAt
	}
	detail := fmt.Sprintf("routine %q kind=%s trigger=%s id=%s slot=%s",
		r.Name, r.Kind, trigger, r.ID, slot)
	gate, err := reg.GateAcceptance(adm, r.AccountID, r.ChatID,
		"routine:"+r.AccountID+":"+r.ID+":"+slot, detail)
	if err != nil {
		return false, fmt.Errorf("routine %s acceptance gate failed (fail closed): %w", r.ID, err)
	}
	if gate.Proceed {
		return true, nil
	}
	if s.Store != nil {
		s.Store.Audit(r.AccountID, "routine", "routine_gate_blocked", r.ID,
			gate.Decision.Reason+" | "+detail, "")
		s.Store.LogChat("info", r.AccountID, r.ChatID,
			fmt.Sprintf("routine %q (%s) held by acceptance gate: %s; not executed, routine stays enabled",
				r.Name, r.Kind, gate.Decision.Reason))
	}
	return false, nil
}

func (s *Service) rollbackDispatchTask(reg *dispatch.Registry, mgr *dispatch.Manager, taskID, reason string) {
	if mgr != nil {
		_, _ = mgr.CancelTask(taskID, reason)
		return
	}
	_, _ = reg.RequestCancel(taskID, reason)
}

// steerIntent reports whether a follow-up message explicitly
// declares itself a steer/correction for the subscribed task, by a
// leading marker after an optional @mention:
//
//   - 「補充：」「修正：」「更正：」「追加：」「steer:」「/steer 」
//     (marker + separator + non-empty content; the separator is
//     required so 「補充說明一下」 stays ordinary chat)
//   - 「改成…」「改為…」 (verb prefix + non-empty content)
//
// Anything else is ordinary chat and must not be consumed, however
// relevant it looks: relevance judgment belongs to the foreground.
func steerIntent(text string) bool {
	t := strings.TrimSpace(text)
	for strings.HasPrefix(t, "@") {
		i := strings.IndexAny(t, " \t")
		if i < 0 {
			return false
		}
		t = strings.TrimSpace(t[i+1:])
	}
	if t == "" {
		return false
	}
	for _, p := range []string{"改成", "改為"} {
		if strings.HasPrefix(t, p) && strings.TrimSpace(t[len(p):]) != "" {
			return true
		}
	}
	low := strings.ToLower(t)
	for _, p := range []string{"補充", "修正", "更正", "追加", "steer", "/steer"} {
		if !strings.HasPrefix(low, p) {
			continue
		}
		rest := t[len(p):]
		if rest == "" {
			continue
		}
		// Separator required: colon/comma (full or half width) or
		// whitespace. 「steering…」/「補充說明」 have none.
		switch r := []rune(rest)[0]; r {
		case '：', ':', '，', ',', ' ', '\t':
			if strings.TrimSpace(strings.TrimLeft(rest, "：:，, \t")) != "" {
				return true
			}
		}
	}
	return false
}

// replyToTaskMessage reports whether msg replies to an assistant
// message that names this task (stale/progress notices carry the
// task id). A generic reply to the assistant is addressing, not
// task intent; only a reply to a message about this task counts as
// explicit steer intent for a running/queued task.
func (s *Service) replyToTaskMessage(msg core.IncomingMessage, task *dispatch.Task) bool {
	if msg.ReplyToID <= 0 || s.Memory == nil {
		return false
	}
	ref, err := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.ReplyToID)
	return err == nil && ref != nil && ref.Role == "assistant" &&
		strings.Contains(ref.Content, task.ID)
}

// routeFollowUpMessage is the follow-up routing hook at the message
// 入口 (003 §4–6), deliberately narrow so normal chat is never
// hijacked by a subscription. Consumption requires ALL of: the
// sender owns the subscription (RouteFollowUp; non-owner and
// context-only never gain steer authority), the task belongs to
// this account (subscriptions are chat-keyed, so a same-chat-id
// message under another account must not steer it), and the
// message is addressed (private chat or @/reply-to-assistant —
// ambient group talk never steers). On top of that:
//
//   - waiting_input/waiting_approval task: any addressed owner
//     follow-up is the answer — delivered as steer and consumed,
//     the 「直接回覆這則訊息即可」 path.
//   - running/queued task: consumed only with explicit steer
//     intent (steerIntent marker, or a reply to an assistant
//     message naming this task). Delivered as a steer event: a
//     running executor drains it mid-run, a queued task's next
//     attempt reads it from the inbox/brief. Ordinary owner chat
//     while a task runs is NOT consumed.
//   - context-only subscription: attaches as context_history (no
//     authority, does not wake the task), never consumed — even
//     with a steer marker.
//   - handback (out-of-scope phrase — checked before owner routing,
//     so 「補充：這是新任務」 still hands back), non-owner, paused or
//     terminal task: not consumed; the foreground re-routes as a
//     fresh request under normal admission.
//
// The steer event carries a dedupe key from the Telegram message
// identity, so a redelivered/edited message cannot steer twice.
func (s *Service) routeFollowUpMessage(msg core.IncomingMessage) bool {
	if !s.dispatcherEnabled() || strings.TrimSpace(msg.Text) == "" || msg.IsButtonCallback {
		return false
	}
	reg := s.dispatchRegistry()
	if reg == nil {
		return false
	}
	route, err := reg.RouteFollowUp(msg.ChatID, msg.SenderID, msg.Text)
	if err != nil {
		return false
	}
	switch route.Action {
	case dispatch.FollowUpActionRoute:
		task, gerr := reg.GetTask(route.TaskID)
		if gerr != nil {
			return false
		}
		if task.AccountID != msg.AccountID {
			return false // cross-account: chat-keyed subscription must not steer
		}
		if msg.ChatType != "private" && !s.addressesBot(msg) {
			return false // ambient group talk is not an answer/steer
		}
		kind := ""
		switch {
		case task.Status.Waiting():
			kind = "answer to waiting task"
		case task.Status == dispatch.StatusRunning || task.Status == dispatch.StatusQueued:
			if !steerIntent(msg.Text) && !s.replyToTaskMessage(msg, task) {
				return false // ordinary chat while a task runs: no hijack
			}
			kind = "steer to " + string(task.Status) + " task"
		default:
			return false // paused/terminal: foreground decides
		}
		mgr := s.dispatchManager()
		if mgr == nil {
			return false
		}
		dedupe := ""
		if msg.MsgID > 0 {
			dedupe = fmt.Sprintf("followup-steer:%s:%d:%d", msg.AccountID, msg.ChatID, msg.MsgID)
		}
		if _, serr := mgr.SignalTask(task.ID, dispatch.EventSteer, dedupe,
			map[string]any{"text": msg.Text, "via": "followup", "sender_id": msg.SenderID}); serr != nil {
			return false
		}
		s.appendBriefSteer(task, msg.Text)
		if s.Store != nil {
			s.Store.LogChat("info", msg.AccountID, msg.ChatID,
				fmt.Sprintf("follow-up routed as %s %s (%s)", kind, task.ID, route.Reason))
		}
		return true
	case dispatch.FollowUpActionContextOnly:
		if msg.ChatType != "private" && !s.addressesBot(msg) {
			return false
		}
		if task, gerr := reg.GetTask(route.TaskID); gerr == nil && task.AccountID == msg.AccountID {
			s.appendBriefContext(task, msg.SenderName, msg.Text)
		}
		return false
	default: // handback / ignore: foreground re-routes
		return false
	}
}

// appendBriefContext attaches a context-only follow-up to the task
// brief (Extra.context_history, capped). It grants no authority and
// does not wake the task; the executor surfaces it as context on
// the next attempt.
func (s *Service) appendBriefContext(t *dispatch.Task, sender, text string) {
	s.appendBriefExtraList(t, "context_history",
		dispatch.TruncateRunes(strings.TrimSpace(sender+": "+text), 500), 20)
}

// appendBriefExtraList appends one entry to a brief Extra list with
// an optimistic version check, keeping at most cap entries.
func (s *Service) appendBriefExtraList(t *dispatch.Task, key, entry string, capN int) {
	reg := s.dispatchRegistry()
	if reg == nil || s.Store == nil {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		cur, err := reg.GetTask(t.ID)
		if err != nil {
			return
		}
		brief := cur.Brief
		if brief.Extra == nil {
			brief.Extra = map[string]any{}
		}
		hist, _ := brief.Extra[key].([]any)
		hist = append(hist, entry)
		if len(hist) > capN {
			hist = hist[len(hist)-capN:]
		}
		brief.Extra[key] = hist
		raw, merr := json.Marshal(brief)
		if merr != nil {
			return
		}
		res, uerr := s.Store.DB().Exec(
			`UPDATE agent_tasks SET brief_json=?, version=version+1, updated_at=? WHERE id=? AND version=?`,
			string(raw), store.Now(), t.ID, cur.Version)
		if uerr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				return
			}
		}
	}
}
