package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/decision"
)

// steeringDecisionTimeout bounds the semantic steering decision call so a
// slow decision provider cannot delay message intake noticeably.
var steeringDecisionTimeout = 2500 * time.Millisecond

// batchPromptText joins the texts of a batch in arrival order.
func batchPromptText(msgs []core.IncomingMessage) string {
	var parts []string
	for _, m := range msgs {
		if t := strings.TrimSpace(m.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// clearStopOrButton reports whether a mid-turn message is a button press
// or a clear stop/cancel instruction, which keeps the legacy behavior
// (steer into the running turn) without a semantic decision.
func clearStopOrButton(msg core.IncomingMessage) bool {
	t := strings.TrimSpace(msg.Text)
	if msg.IsButtonCallback || strings.HasPrefix(t, "[按鈕選擇]") {
		return true
	}
	lower := strings.ToLower(t)
	for _, kw := range []string{"不用查", "不用了", "先不用", "不用管", "停止", "取消", "算了", "停下來", "別查", "不要查", "cancel", "stop"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// semanticSteering decides whether a message that passed the identity
// check (steeringAllowed) is about the running turn. It returns whether
// to steer and a short reason for logging. It never takes q.mu.
//
// Fallback (steer, legacy behavior): decision service off/nil, empty
// active prompt, button press / clear stop, or decision error/timeout.
func (s *Service) semanticSteering(msg core.IncomingMessage, activePrompt string) (bool, string, float64, float64) {
	const none = -1.0
	if clearStopOrButton(msg) {
		return true, "fallback_stop_or_button", none, none
	}
	if strings.TrimSpace(activePrompt) == "" {
		return true, "fallback_no_active_prompt", none, none
	}
	dec := s.decisionService()
	if dec == nil {
		return true, "fallback_decision_nil", none, none
	}
	if dec.Override == nil && dec.Config().Provider == decision.ProviderOff {
		return true, "fallback_decision_off", none, none
	}
	ctx, cancel := context.WithTimeout(context.Background(), steeringDecisionTimeout)
	defer cancel()
	resp, err := dec.Decide(ctx, decision.Request{
		State: "目前正在處理中的任務（使用者先前的訊息）：\n" + activePrompt +
			"\n\n處理期間新收到的訊息：\n" + strings.TrimSpace(msg.Text),
		Questions: map[string]decision.Question{
			"same_task": {
				Type:         "noul",
				Instructions: "新收到的訊息是否是針對目前正在處理中的任務的後續補充、澄清、額外線索、修正、催促／進度詢問，或叫停／取消指示？",
				NoulCriteria: &decision.NoulCriteria{
					True:  "新訊息是在延續、補充或叫停目前正在處理的同一個任務",
					False: "新訊息不是目前任務的後續",
				},
			},
			"new_topic": {
				Type:         "noul",
				Instructions: "新收到的訊息是否開啟了另一個獨立、不相關的任務、話題或問題，應該等目前任務完成後另開一輪處理？",
				NoulCriteria: &decision.NoulCriteria{
					True:  "新訊息是另一件獨立的事情，應另外處理",
					False: "新訊息與目前任務相關，不是另一件事情",
				},
			},
		},
	})
	if err != nil || resp == nil {
		return true, fmt.Sprintf("fallback_decision_error:%v", err), none, none
	}
	sa, okS := resp.Answers["same_task"]
	na, okN := resp.Answers["new_topic"]
	if !okS || !okN {
		return true, "fallback_missing_answer", none, none
	}
	same, nt := sa.Noul, na.Noul
	steer := same >= 0.50 || (same >= nt && nt < 0.65)
	return steer, "semantic", same, nt
}

func (s *Service) logSteeringDecision(msg core.IncomingMessage, steer bool, reason string, same, nt float64) {
	if s.Store == nil {
		return
	}
	d := "queue"
	if steer {
		d = "steer"
	}
	s.Store.LogChat("info", msg.AccountID, msg.ChatID, fmt.Sprintf(
		"steering_decision chat=%d msg=%d decision=%s same_task=%.3f new_topic=%.3f reason=%s",
		msg.ChatID, msg.MsgID, d, same, nt, reason))
}

// logSteeringAction records the router's real action for a batch that
// arrived while sessions were running (steer for inject, otherwise the
// action itself: new_session, ignore, cancel_or_modify, or failed).
func (s *Service) logSteeringAction(msg core.IncomingMessage, d SessionRouteDecision) {
	if s.Store == nil {
		return
	}
	action := d.Action
	switch {
	case d.Failed || action == "":
		action = "failed"
	case action == RouteActionInject:
		action = "steer"
	}
	s.Store.LogChat("info", msg.AccountID, msg.ChatID, fmt.Sprintf(
		"steering_decision chat=%d msg=%d decision=%s same_task=%.3f new_topic=%.3f reason=%s",
		msg.ChatID, msg.MsgID, action, -1.0, -1.0, d.Reason))
}
