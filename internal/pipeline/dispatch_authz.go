package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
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
		Addressing: tc.ChatType == "private" || tc.Mentioned || s.repliesToAssistant(tc),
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

func (s *Service) rollbackDispatchTask(reg *dispatch.Registry, mgr *dispatch.Manager, taskID, reason string) {
	if mgr != nil {
		_, _ = mgr.CancelTask(taskID, reason)
		return
	}
	_, _ = reg.RequestCancel(taskID, reason)
}

// routeFollowUpMessage is the follow-up routing hook at the message
// 入口 (003 §4–6), deliberately narrow so normal chat is never
// hijacked by a subscription:
//
//   - owner follow-up to a waiting_input/waiting_approval task,
//     addressed (private chat or @/reply-to-assistant): delivered as
//     the task's steer/answer and consumed — this is the
//     「直接回覆這則訊息即可」 path, deterministically, instead of
//     relying on the foreground model to call task_steer.
//   - context-only subscription: the text attaches to the task brief
//     as context_history (no authority, does not wake the task) and
//     the message continues to the foreground untouched.
//   - handback (out-of-scope phrase, non-owner, terminal task) and
//     owner follow-ups to running/queued tasks: not consumed; the
//     foreground re-routes as a fresh request under normal admission
//     (running-task steer still goes through task_steer/PreRoute).
//
// Returns consumed=true only for the waiting-task answer path.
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
		if gerr != nil || !task.Status.Waiting() {
			return false // running/queued: foreground decides (no hijack)
		}
		if task.AccountID != msg.AccountID {
			return false
		}
		if msg.ChatType != "private" && !s.addressesBot(msg) {
			return false // ambient group talk is not an answer
		}
		s.appendBriefSteer(task, msg.Text)
		mgr := s.dispatchManager()
		if mgr == nil {
			return false
		}
		if _, serr := mgr.SignalTask(task.ID, dispatch.EventSteer, "",
			map[string]any{"text": msg.Text}); serr != nil {
			return false
		}
		if s.Store != nil {
			s.Store.LogChat("info", msg.AccountID, msg.ChatID,
				fmt.Sprintf("follow-up routed as answer to waiting task %s (%s)", task.ID, route.Reason))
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
