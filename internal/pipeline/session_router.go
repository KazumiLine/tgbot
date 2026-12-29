package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
)

// Mid-session router outcomes when a new message arrives while one or more
// sessions are already running in the same chat.
const (
	RouteActionInject         = "inject"
	RouteActionNewSession     = "new_session"
	RouteActionIgnore         = "ignore"
	RouteActionCancelOrModify = "cancel_or_modify"
)

// SessionRouteDecision is the router's verdict for a message arriving during
// an active session in the same chat.
type SessionRouteDecision struct {
	Action          string `json:"action"`
	TargetSessionID string `json:"session_id,omitempty"`
	IsModify        bool   `json:"is_modify,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// activeSession tracks one running agent session inside a chat.
type activeSession struct {
	id           string
	accountID    string
	chatID       int64
	senderID     int64
	targetMsgID  int
	mode         string
	taskSummary  string
	activePrompt string
	batch        []core.IncomingMessage
	startedAt    time.Time

	mu       sync.Mutex
	replied  bool
	stale    bool
	cancel   context.CancelFunc
	steering []core.IncomingMessage
}

func (as *activeSession) appendSteering(msg core.IncomingMessage) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.steering = append(as.steering, msg)
}

func (as *activeSession) drainSteering() []agent.SteeringMessage {
	as.mu.Lock()
	defer as.mu.Unlock()
	if len(as.steering) == 0 {
		return nil
	}
	out := make([]agent.SteeringMessage, 0, len(as.steering))
	for _, m := range as.steering {
		out = append(out, agent.SteeringMessage{Sender: m.SenderName, Text: m.Text})
	}
	as.steering = nil
	return out
}

func (as *activeSession) takeRemainingSteering() []core.IncomingMessage {
	as.mu.Lock()
	defer as.mu.Unlock()
	rem := as.steering
	as.steering = nil
	return rem
}

func (as *activeSession) setCancel(fn context.CancelFunc) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.cancel = fn
}

func (as *activeSession) abort() {
	as.mu.Lock()
	fn := as.cancel
	as.mu.Unlock()
	if fn != nil {
		fn()
	}
}

type sessionSnapshot struct {
	ID           string
	SenderID     int64
	Mode         string
	TaskSummary  string
	ActivePrompt string
	StartedAt    time.Time
}

func snapshotSessions(sessions []*activeSession) []sessionSnapshot {
	out := make([]sessionSnapshot, 0, len(sessions))
	for _, as := range sessions {
		out = append(out, sessionSnapshot{
			ID:           as.id,
			SenderID:     as.senderID,
			Mode:         as.mode,
			TaskSummary:  as.taskSummary,
			ActivePrompt: as.activePrompt,
			StartedAt:    as.startedAt,
		})
	}
	return out
}

func formatActiveSessionsSummary(snaps []sessionSnapshot) string {
	var sb strings.Builder
	for i, sn := range snaps {
		summary := strings.TrimSpace(sn.TaskSummary)
		if summary == "" {
			summary = truncateRunes(strings.TrimSpace(sn.ActivePrompt), 180)
		}
		mode := sn.Mode
		if mode == "" {
			mode = SessionModeReact
		}
		elapsed := int(time.Since(sn.StartedAt).Seconds())
		if elapsed < 0 {
			elapsed = 0
		}
		fmt.Fprintf(&sb, "- session[%d] id=%s mode=%s elapsed=%ds: %s\n",
			i+1, sn.ID, mode, elapsed, summary)
	}
	return sb.String()
}

func isPureCancelText(text string) bool {
	t := strings.TrimSpace(strings.ToLower(text))
	if t == "" {
		return false
	}
	if isModifyText(t) {
		return false
	}
	for _, kw := range []string{
		"不用了", "不用查", "先不用", "不用管", "不用做", "不用幫我",
		"停止", "取消", "算了", "停下來", "別查", "不要查", "不要做了",
		"cancel", "stop", "nevermind", "never mind",
	} {
		if strings.Contains(t, kw) {
			return true
		}
	}
	return false
}

func isModifyText(text string) bool {
	t := strings.TrimSpace(strings.ToLower(text))
	if t == "" {
		return false
	}
	for _, kw := range []string{"改成", "換成", "改查", "改幫我", "改做", "改看", "instead"} {
		if strings.Contains(t, kw) {
			return true
		}
	}
	return false
}

func pickDefaultSession(snaps []sessionSnapshot, senderID int64) string {
	if len(snaps) == 0 {
		return ""
	}
	for i := len(snaps) - 1; i >= 0; i-- {
		if senderID != 0 && snaps[i].SenderID == senderID {
			return snaps[i].ID
		}
	}
	return snaps[len(snaps)-1].ID
}

// sessionSteeringAllowed checks whether msg is allowed to inject into or
// cancel a running session in selective groups.
func (s *Service) sessionSteeringAllowed(sn sessionSnapshot, pol chatPolicy, msg core.IncomingMessage) bool {
	if !pol.Selective || !isGroupChat(msg.ChatType) {
		return true
	}
	if s.addressesBot(msg) {
		return true
	}
	if msg.SenderID == 0 || msg.SenderID != sn.SenderID {
		return false
	}
	if msg.ReplyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.ReplyToID); err == nil && ref != nil {
			if ref.Role != "assistant" && ref.SenderID != 0 && ref.SenderID != msg.SenderID {
				return false
			}
		}
	}
	return true
}

func normalizeRouteAction(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case RouteActionInject, "steer", "append":
		return RouteActionInject
	case RouteActionNewSession, "new", "queue":
		return RouteActionNewSession
	case RouteActionIgnore, "skip":
		return RouteActionIgnore
	case RouteActionCancelOrModify, "cancel", "modify", "abort":
		return RouteActionCancelOrModify
	default:
		return ""
	}
}

// routeActiveSession decides how to handle a new message arriving while one or
// more sessions are running in the same chat: inject, new_session, ignore, or
// cancel_or_modify. Never holds q.mu.
func (s *Service) routeActiveSession(acct *Account, pol chatPolicy, msg core.IncomingMessage, snaps []sessionSnapshot) SessionRouteDecision {
	targetID := pickDefaultSession(snaps, msg.SenderID)
	t := strings.TrimSpace(msg.Text)

	if msg.IsButtonCallback || strings.HasPrefix(t, "[按鈕選擇]") {
		return SessionRouteDecision{Action: RouteActionInject, TargetSessionID: targetID, Reason: "button_callback"}
	}

	var targetSnap sessionSnapshot
	for _, sn := range snaps {
		if sn.ID == targetID {
			targetSnap = sn
			break
		}
	}
	allowed := s.sessionSteeringAllowed(targetSnap, pol, msg)

	if allowed && isPureCancelText(t) {
		return SessionRouteDecision{
			Action:          RouteActionCancelOrModify,
			TargetSessionID: targetID,
			IsModify:        false,
			Reason:          "keyword_cancel",
		}
	}
	if allowed && isModifyText(t) {
		return SessionRouteDecision{
			Action:          RouteActionCancelOrModify,
			TargetSessionID: targetID,
			IsModify:        true,
			Reason:          "keyword_modify",
		}
	}

	if pol.SamplingMode == SamplingModeMentionOnly && !s.addressesBot(msg) {
		return SessionRouteDecision{Action: RouteActionIgnore, Reason: "mention_only_not_addressed"}
	}
	if !allowed && isGroupChat(msg.ChatType) && pol.Selective && !s.addressesBot(msg) {
		return SessionRouteDecision{Action: RouteActionIgnore, Reason: "selective_group_other_member"}
	}

	stateText := "目前此聊天室正在運作中的 Session：\n" + formatActiveSessionsSummary(snaps) +
		"\n處理期間新收到的訊息：\n" + t

	var decErr error
	if dec := s.decisionService(); dec != nil && (dec.Override != nil || dec.Config().Provider != decision.ProviderOff) {
		ctx, cancel := context.WithTimeout(context.Background(), steeringDecisionTimeout)
		defer cancel()
		resp, err := dec.Decide(ctx, decision.Request{
			State: stateText,
			Questions: map[string]decision.Question{
				"route": {
					Type:         "choice",
					Instructions: "判斷這則新訊息應該怎麼處理？",
					ChoiceCriteria: map[string]string{
						RouteActionInject:         "是針對目前正在執行中任務的補充、澄清、線索或進度詢問，應在步驟間插入現有 session",
						RouteActionNewSession:     "是另一個獨立的新問題或新任務，需要另開一個新的 session 處理",
						RouteActionIgnore:         "是與助理和目前任務都無關的閒聊、短回應或別人之間的對話，忽略即可",
						RouteActionCancelOrModify: "使用者要求取消目前任務（例如不用了、算了）或大幅修改目標（例如改成查另一個）",
					},
				},
			},
		})
		if err != nil {
			decErr = err
		}
		if err == nil && resp != nil {
			if ans, ok := resp.Answers["route"]; ok {
				if act := normalizeRouteAction(ans.Choice); act != "" {
					return SessionRouteDecision{
						Action:          act,
						TargetSessionID: targetID,
						IsModify:        act == RouteActionCancelOrModify && isModifyText(t),
						Reason:          "decision_choice",
					}
				}
			}
			if sa, okS := resp.Answers["same_task"]; okS {
				if na, okN := resp.Answers["new_topic"]; okN {
					same, nt := sa.Noul, na.Noul
					if same >= 0.50 || (same >= nt && nt < 0.65) {
						return SessionRouteDecision{Action: RouteActionInject, TargetSessionID: targetID, Reason: "decision_legacy_noul"}
					}
					return SessionRouteDecision{Action: RouteActionNewSession, TargetSessionID: targetID, Reason: "decision_legacy_noul"}
				}
			}
		}
	}

	if acct != nil && s.Runner != nil {
		ctx, cancel := context.WithTimeout(context.Background(), steeringDecisionTimeout)
		defer cancel()
		raw, err := s.generateUtility(ctx, acct,
			"You route a new Telegram message arriving while a session is running in the same chat. "+
				"Return strict JSON only: {\"action\":\"inject|new_session|ignore|cancel_or_modify\",\"session_id\":\"...\",\"is_modify\":false,\"reason\":\"...\"}.",
			stateText)
		if err == nil {
			if obj := extractFirstJSONObject(raw); obj != "" {
				var out SessionRouteDecision
				if json.Unmarshal([]byte(obj), &out) == nil {
					if act := normalizeRouteAction(out.Action); act != "" {
						out.Action = act
						if out.TargetSessionID == "" {
							out.TargetSessionID = targetID
						}
						if out.Reason == "" {
							out.Reason = "utility_json"
						}
						return out
					}
				}
			}
		}
	}

	if allowed {
		reason := "fallback_inject"
		if decErr != nil {
			reason = fmt.Sprintf("fallback_decision_error:%v", decErr)
		}
		return SessionRouteDecision{Action: RouteActionInject, TargetSessionID: targetID, Reason: reason}
	}
	if isGroupChat(msg.ChatType) && pol.Selective && !s.addressesBot(msg) {
		return SessionRouteDecision{Action: RouteActionIgnore, Reason: "fallback_ignore"}
	}
	return SessionRouteDecision{Action: RouteActionNewSession, TargetSessionID: targetID, Reason: "fallback_new_session"}
}

// cancelSession cancels a running session immediately using the existing
// instant job cancellation hub and the session's context cancel func.
func (s *Service) cancelSession(sess *activeSession) {
	if sess == nil {
		return
	}
	if s.Jobs != nil && sess.id != "" {
		s.Jobs.CancelJob(sess.id)
	}
	sess.abort()
}
