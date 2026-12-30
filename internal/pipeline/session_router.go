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
	// Failed is set when no model produced a routing verdict. The message
	// is then left unhandled for the next sample instead of being consumed.
	Failed bool `json:"-"`
	// Judged is set when a model (decision or utility) chose the action.
	Judged bool `json:"-"`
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

	// independent marks a session opened as a new, unrelated request
	// while another session was running in the same chat; it must not
	// inherit that concurrent job's findings.
	independent bool
	// currentTool is the tool this session is executing right now ("" when
	// the model is thinking); currentToolAt is when it started.
	currentTool   string
	currentToolAt time.Time

	mu      sync.Mutex
	replied bool
	stale   bool
	// staleEditUnchanged is set when the edit that marked this session
	// stale did not effectively change the text (attachment marker only).
	staleEditUnchanged bool
	cancel             context.CancelFunc
	steering           []core.IncomingMessage
	// takenOver is set when the operator said they took over this job.
	takenOver bool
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

func (as *activeSession) setCurrentTool(name string) {
	as.mu.Lock()
	as.currentTool = name
	as.currentToolAt = time.Now()
	as.mu.Unlock()
}

func (as *activeSession) clearCurrentTool(name string) {
	as.mu.Lock()
	if as.currentTool == name || name == "" {
		as.currentTool = ""
	}
	as.mu.Unlock()
}

// longRunningTool returns the long-running tool this session is blocked in,
// or "" when injected messages can be picked up at the next step boundary.
func (as *activeSession) longRunningTool() string {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.currentTool != "" && isLongRunningTool(as.currentTool) {
		return as.currentTool
	}
	return ""
}

// isLongRunningTool reports tools that can block a session for minutes, so
// injected messages would not be read until they finish.
func isLongRunningTool(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "cursor_task", "handoff", "spawn_subagent", "shell", "exec", "run_command", "bash", "ssh_exec":
		return true
	}
	return strings.HasPrefix(n, "cursor_") || strings.Contains(n, "browser") || strings.Contains(n, "handoff")
}

type sessionSnapshot struct {
	ID           string
	SenderID     int64
	Mode         string
	TaskSummary  string
	ActivePrompt string
	StartedAt    time.Time
	LongTool     string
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
			LongTool:     as.longRunningTool(),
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
		busy := ""
		if sn.LongTool != "" {
			busy = " 目前卡在長時間工具 " + sn.LongTool + "，要等它結束才會讀到插入的訊息"
		}
		fmt.Fprintf(&sb, "- session[%d] id=%s mode=%s elapsed=%ds: %s%s\n",
			i+1, sn.ID, mode, elapsed, summary, busy)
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
		// Operator takeover (「我看看」 is intentionally not here: ambiguous).
		"我正在改", "我接手", "我來處理", "我處理了", "不用處理了", "交給我",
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
// cancel a running session in selective groups. It only limits steering
// (inject / cancel / modify); it never decides whether a message is
// handled at all. That is the router model's job.
func (s *Service) sessionSteeringAllowed(sn sessionSnapshot, pol chatPolicy, msg core.IncomingMessage) bool {
	if !pol.Selective || !isGroupChat(msg.ChatType) {
		return true
	}
	if msg.IsOperator {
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

// routeStateText renders the router input for a debounced batch: running
// sessions with their task summaries, and each new message with sender
// identity/role and the message it replies to.
func (s *Service) routeStateText(acct *Account, pol chatPolicy, msgs []core.IncomingMessage, snaps []sessionSnapshot) string {
	var sb strings.Builder
	sb.WriteString("目前此聊天室正在運作中的 Session：\n")
	sb.WriteString(formatActiveSessionsSummary(snaps))
	nonOperator := false
	sb.WriteString("\n處理期間新收到的訊息（同一段緩衝時間內收到的，已合併，編輯過的以最新內容為準）：\n")
	for _, m := range msgs {
		who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
		role := "群組成員"
		if m.IsOperator || (acct != nil && acct.OperatorUserID != 0 && m.SenderID == acct.OperatorUserID) {
			role = "操作者（擁有者）"
		} else {
			nonOperator = true
		}
		if s.Memory != nil && m.SenderID > 0 {
			if p, err := s.Memory.GetPerson(m.AccountID, m.SenderID); err == nil && p != nil && strings.TrimSpace(p.Role) != "" {
				role += "，身分：" + strings.TrimSpace(p.Role)
			}
		}
		fmt.Fprintf(&sb, "- [msg %d] %s（%s）", m.MsgID, who, role)
		if m.Mentioned {
			sb.WriteString(" [@了助理]")
		}
		if rc := s.judgeReplyContext(m); rc != "" {
			sb.WriteString(" " + rc)
		}
		sb.WriteString("：" + strings.TrimSpace(m.Text))
		if m.MediaPath != "" {
			sb.WriteString(" [附件]")
		}
		sb.WriteString("\n")
	}
	if nonOperator && isGroupChat(msgs[len(msgs)-1].ChatType) && pol.Selective {
		conds := strings.TrimSpace(pol.SelectiveConditions)
		if conds == "" {
			conds = strings.TrimSpace(pol.Rules)
		}
		if conds != "" {
			sb.WriteString("\n這個群組對非操作者成員的選擇性回覆條件（不符合且與進行中任務無關的成員訊息才忽略）：\n" + conds + "\n")
		} else {
			sb.WriteString("\n這個群組沒有設定非操作者成員的選擇性回覆條件：非操作者成員沒有叫助理的訊息，除非是進行中任務的補充，否則忽略。\n")
		}
	}
	return sb.String()
}

// batchIsButton reports whether every message in the batch is a button press.
func batchIsButton(msgs []core.IncomingMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	for _, m := range msgs {
		if !(m.IsButtonCallback || strings.HasPrefix(strings.TrimSpace(m.Text), "[按鈕選擇]")) {
			return false
		}
	}
	return true
}

func batchHasButton(msgs []core.IncomingMessage) bool {
	for _, m := range msgs {
		if m.IsButtonCallback || strings.HasPrefix(strings.TrimSpace(m.Text), "[按鈕選擇]") {
			return true
		}
	}
	return false
}

func batchAll(msgs []core.IncomingMessage, f func(string) bool) bool {
	any := false
	for _, m := range msgs {
		t := strings.TrimSpace(m.Text)
		if t == "" {
			continue
		}
		any = true
		if !f(t) {
			return false
		}
	}
	return any
}

// routeActiveSession decides how to handle one new message arriving while
// sessions are running. See routeActiveBatch.
func (s *Service) routeActiveSession(acct *Account, pol chatPolicy, msg core.IncomingMessage, snaps []sessionSnapshot) SessionRouteDecision {
	return s.routeActiveBatch(acct, pol, []core.IncomingMessage{msg}, snaps)
}

// routeActiveBatch decides how to handle a debounced batch of messages
// that arrived while one or more sessions were running in the same chat:
// inject, new_session, ignore, or cancel_or_modify. Every batch reaches
// the router model unless it is a button press or a clear cancel/modify
// from someone allowed to steer. When no model returns a verdict, Failed
// is set and the caller leaves the batch unhandled. Never holds q.mu.
func (s *Service) routeActiveBatch(acct *Account, pol chatPolicy, msgs []core.IncomingMessage, snaps []sessionSnapshot) SessionRouteDecision {
	last := msgs[len(msgs)-1]
	targetID := pickDefaultSession(snaps, last.SenderID)
	t := batchPromptText(msgs)

	if batchIsButton(msgs) {
		return SessionRouteDecision{Action: RouteActionInject, TargetSessionID: targetID, Reason: "button_callback"}
	}

	var targetSnap sessionSnapshot
	for _, sn := range snaps {
		if sn.ID == targetID {
			targetSnap = sn
			break
		}
	}
	allowed := true
	for _, m := range msgs {
		if !s.sessionSteeringAllowed(targetSnap, pol, m) {
			allowed = false
		}
	}

	if allowed && batchAll(msgs, isPureCancelText) {
		return SessionRouteDecision{Action: RouteActionCancelOrModify, TargetSessionID: targetID, Reason: "keyword_cancel"}
	}
	if allowed && len(msgs) == 1 && isModifyText(t) {
		return SessionRouteDecision{Action: RouteActionCancelOrModify, TargetSessionID: targetID, IsModify: true, Reason: "keyword_modify"}
	}

	stateText := s.routeStateText(acct, pol, msgs, snaps)

	decided := SessionRouteDecision{}
	haveDecision := false
	var decErr error
	if dec := s.decisionService(); dec != nil && (dec.Override != nil || dec.Config().Provider != decision.ProviderOff) {
		ctx, cancel := context.WithTimeout(context.Background(), steeringDecisionTimeout)
		defer cancel()
		resp, err := dec.Decide(ctx, decision.Request{
			State: stateText,
			Questions: map[string]decision.Question{
				"route": {
					Type:         "choice",
					Instructions: "判斷這批新訊息應該怎麼處理？操作者的新請求即使是回覆其他成員、沒有 @ 助理，也要處理。",
					ChoiceCriteria: map[string]string{
						RouteActionInject:         "是針對目前正在執行中任務的補充、澄清、線索或進度詢問，應在步驟間插入現有 session",
						RouteActionNewSession:     "是另一個獨立的新問題、新請求或新任務，需要另開一個新的 session 處理",
						RouteActionIgnore:         "是與助理和目前任務都無關的閒聊、短回應或別人之間的對話，忽略即可",
						RouteActionCancelOrModify: "使用者要求取消目前任務（例如不用了、算了）、操作者表示自己已經接手或正在處理（例如我正在改、我接手、我來處理、交給我、不用處理了），或大幅修改目標（例如改成查另一個）",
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
					decided = SessionRouteDecision{Action: act, TargetSessionID: targetID,
						IsModify: act == RouteActionCancelOrModify && isModifyText(t), Reason: "decision_choice", Judged: true}
					haveDecision = true
				}
			}
			if !haveDecision {
				if sa, okS := resp.Answers["same_task"]; okS {
					if na, okN := resp.Answers["new_topic"]; okN {
						same, nt := sa.Noul, na.Noul
						act := RouteActionNewSession
						if same >= 0.50 || (same >= nt && nt < 0.65) {
							act = RouteActionInject
						}
						decided = SessionRouteDecision{Action: act, TargetSessionID: targetID, Reason: "decision_legacy_noul", Judged: true}
						haveDecision = true
					}
				}
			}
		}
	}

	if !haveDecision && acct != nil && s.Runner != nil {
		ctx, cancel := context.WithTimeout(context.Background(), steeringDecisionTimeout)
		defer cancel()
		raw, err := s.generateUtility(ctx, acct,
			"You route new Telegram messages arriving while a session is running in the same chat. "+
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
						out.Judged = true
						decided = out
						haveDecision = true
					}
				}
			}
		}
	}

	if !haveDecision {
		reason := "routing_failed_no_model"
		if decErr != nil {
			reason = fmt.Sprintf("routing_failed:%v", decErr)
		}
		return SessionRouteDecision{TargetSessionID: targetID, Reason: reason, Failed: true}
	}

	// Steering permission limits inject / cancel / modify only. It never
	// turns a handle-worthy request into a silent drop.
	if !allowed {
		switch decided.Action {
		case RouteActionCancelOrModify:
			if decided.IsModify {
				decided.Action = RouteActionNewSession
				decided.IsModify = false
			} else {
				decided.Action = RouteActionIgnore
			}
			decided.Reason += "+steering_not_allowed"
		case RouteActionInject:
			if looksStandaloneRequest(t) {
				decided.Action = RouteActionNewSession
				decided.Reason += "+steering_not_allowed_standalone"
			}
		}
	}
	return decided
}

// looksStandaloneRequest reports whether a message reads as a request that
// can be handled on its own (as opposed to a pure supplement such as
// 「補充一下」「還有」).
func looksStandaloneRequest(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	for _, p := range []string{"補充", "另外", "還有", "對了", "而且", "更正", "補一下", "順便說"} {
		if strings.HasPrefix(t, p) {
			return false
		}
	}
	for _, kw := range []string{"幫我", "幫幫", "請", "查", "看一下", "調閱", "為什麼", "怎麼", "如何", "修", "部署", "處理", "?", "？", "嗎"} {
		if strings.Contains(t, kw) {
			return true
		}
	}
	return len([]rune(t)) >= 16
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
