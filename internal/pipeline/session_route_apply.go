package pipeline

import (
	"context"
	"fmt"
	"sync"

	"tgagent/internal/core"
)

// Notices sent to the chat, written like a person would say it.
const (
	queuedBehindCapNotice = "我手上還有事在跑，這件排一下，跑完就接著弄"
	supplementWaitNotice  = "這段我先記著，等目前這步跑完就接上"
)

// routeBatchWhileRunning handles a debounced batch that closed while at
// least one session was running in the chat. The router model sees the
// whole batch (latest edited text) and decides inject / new_session /
// ignore / cancel_or_modify.
func (s *Service) routeBatchWhileRunning(key string, q *chatQueue, msgs []core.IncomingMessage, pol chatPolicy, snaps []sessionSnapshot) {
	last := msgs[len(msgs)-1]
	ids := msgIDsOf(msgs)
	acct, _ := s.LoadAccount(last.AccountID)
	for _, m := range msgs {
		if s.isOperatorTakeover(m) {
			// The operator says they took over: cancel now, no model call.
			s.handleOperatorTakeover(m)
			for _, other := range msgs {
				if other.MsgID != m.MsgID {
					s.markTurn(other.AccountID, other.ChatID, []int{other.MsgID}, "silent")
				}
			}
			s.releaseHandled(last.AccountID, last.ChatID, ids)
			return
		}
	}
	decision := s.routeActiveBatch(acct, pol, msgs, snaps)

	// Long-running tool: an injected message would not be read until the
	// tool returns. A message that stands on its own starts a new session
	// instead; a pure supplement stays queued and the sender is told.
	notifySupplement := false
	if decision.Action == RouteActionInject && !batchIsButton(msgs) {
		if tool := s.sessionLongTool(q, decision.TargetSessionID); tool != "" {
			if looksStandaloneRequest(batchPromptText(msgs)) {
				decision.Action = RouteActionNewSession
				decision.Reason += "+long_tool_" + tool + "_standalone"
			} else {
				notifySupplement = true
				decision.Reason += "+long_tool_" + tool + "_supplement_waits"
			}
		}
	}

	if s.Store != nil {
		s.Store.LogChat("info", last.AccountID, last.ChatID,
			fmt.Sprintf("session_route msgs=%v action=%s target=%s modify=%v reason=%s",
				ids, decision.Action, decision.TargetSessionID, decision.IsModify, decision.Reason))
		s.logSteeringAction(last, decision)
	}

	if decision.Failed || decision.Action == "" {
		// No model verdict: never consume the batch. Leave it for the next
		// interval sample (interval chats) or re-evaluate after the debounce
		// window once the running sessions have ended (other modes).
		s.holdUnhandled(last.AccountID, last.ChatID, ids)
		if pol.SamplingMode != SamplingModeInterval || s.anyAddressed(msgs) {
			q.mu.Lock()
			q.deferredRoute = append(msgs, q.deferredRoute...)
			q.mu.Unlock()
		}
		return
	}

	switch decision.Action {
	case RouteActionIgnore:
		s.markTurn(last.AccountID, last.ChatID, ids, "silent")
		s.releaseHandled(last.AccountID, last.ChatID, ids)
		s.advanceWatermark(last.AccountID, last.ChatID, maxMsgID(msgs))
		return
	case RouteActionInject:
		if acct != nil && selectiveGroupBatch(pol, msgs) {
			// Operator messages are injected into a running session only
			// when directed at the bot.
			var keep, drop []core.IncomingMessage
			for _, m := range msgs {
				if s.operatorContextOnly(acct, m) {
					drop = append(drop, m)
				} else {
					keep = append(keep, m)
				}
			}
			if len(drop) > 0 {
				s.markTurn(last.AccountID, last.ChatID, msgIDsOf(drop), "silent")
				if s.Store != nil {
					s.Store.LogChat("info", last.AccountID, last.ChatID,
						fmt.Sprintf("session_route msgs=%v action=ignore reason=operator_not_directed_at_bot", msgIDsOf(drop)))
				}
				if len(keep) == 0 {
					s.releaseHandled(last.AccountID, last.ChatID, ids)
					s.advanceWatermark(last.AccountID, last.ChatID, maxMsgID(msgs))
					return
				}
				msgs = keep
				last = msgs[len(msgs)-1]
				ids = msgIDsOf(msgs)
			}
		}
		q.mu.Lock()
		target := findSessionLocked(q, decision.TargetSessionID)
		if target != nil {
			for _, m := range msgs {
				target.appendSteering(m)
			}
			q.mu.Unlock()
			s.releaseHandled(last.AccountID, last.ChatID, ids)
			s.advanceWatermark(last.AccountID, last.ChatID, maxMsgID(msgs))
			if notifySupplement {
				s.sendChatNotice(last, supplementWaitNotice)
			}
			return
		}
		q.mu.Unlock()
		// Session ended while routing: handle as a normal batch.
		s.startOrQueueBatch(key, q, msgs, pol, false)
		return
	case RouteActionCancelOrModify:
		q.mu.Lock()
		target := findSessionLocked(q, decision.TargetSessionID)
		q.mu.Unlock()
		if target != nil {
			s.cancelSession(target)
		}
		s.releaseHandled(last.AccountID, last.ChatID, ids)
		s.advanceWatermark(last.AccountID, last.ChatID, maxMsgID(msgs))
		if !decision.IsModify {
			s.markTurn(last.AccountID, last.ChatID, ids, "silent")
			return
		}
		s.startOrQueueBatch(key, q, msgs, pol, false)
		return
	case RouteActionNewSession:
		// Selective groups: a new session for an unaddressed batch still
		// needs a message that qualifies under the addressee judgment.
		if acct != nil && selectiveGroupBatch(pol, msgs) && !s.isDirectlyAddressed(last.AccountID, last.ChatID, msgs) {
			aj := s.judgeAddressees(context.Background(), acct, pol, msgs)
			if !aj.Reply {
				s.markTurn(last.AccountID, last.ChatID, ids, "silent")
				s.releaseHandled(last.AccountID, last.ChatID, ids)
				s.advanceWatermark(last.AccountID, last.ChatID, maxMsgID(msgs))
				return
			}
		}
		s.releaseHandled(last.AccountID, last.ChatID, ids)
		s.startOrQueueBatch(key, q, msgs, pol, true)
		return
	}
}

func (s *Service) anyAddressed(msgs []core.IncomingMessage) bool {
	for _, m := range msgs {
		if s.addressesBot(m) {
			return true
		}
	}
	return false
}

func findSessionLocked(q *chatQueue, id string) *activeSession {
	for _, sess := range q.sessions {
		if sess.id == id {
			return sess
		}
	}
	if len(q.sessions) > 0 {
		return q.sessions[len(q.sessions)-1]
	}
	return nil
}

func (s *Service) sessionLongTool(q *chatQueue, id string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.sessions) == 0 {
		return ""
	}
	return findSessionLocked(q, id).longRunningTool()
}

// startOrQueueBatch starts a new session right away (the debounce already
// happened) or queues it when the chat is at its concurrency cap.
// independent marks a session opened for an unrelated request while
// another session was running.
func (s *Service) startOrQueueBatch(key string, q *chatQueue, msgs []core.IncomingMessage, pol chatPolicy, independent bool) {
	if len(msgs) == 0 {
		return
	}
	q.mu.Lock()
	if len(q.sessions) >= s.maxSessionsFor(pol) {
		q.queuedTurns = append(q.queuedTurns, msgs)
		if independent {
			q.queuedIndependent = append(q.queuedIndependent, true)
		} else {
			q.queuedIndependent = append(q.queuedIndependent, false)
		}
		q.mu.Unlock()
		s.noticeQueued(msgs)
		return
	}
	sess := s.registerSessionLocked(q, msgs)
	sess.independent = independent && len(q.sessions) > 1
	q.mu.Unlock()
	go s.runSession(key, q, sess, msgs, pol)
}

// noticeQueued tells the chat that a request was queued behind the
// concurrency cap.
func (s *Service) noticeQueued(msgs []core.IncomingMessage) {
	if len(msgs) == 0 {
		return
	}
	s.sendChatNotice(msgs[len(msgs)-1], queuedBehindCapNotice)
}

func (s *Service) sendChatNotice(msg core.IncomingMessage, text string) {
	if s.BridgeFor == nil {
		return
	}
	b, ok := s.BridgeFor(msg.AccountID)
	if !ok || b == nil {
		return
	}
	rt := 0
	if msg.ChatType != "private" {
		rt = msg.MsgID
	}
	_, _ = b.SendText(context.Background(), msg.ChatID, text, rt)
}

// ---- watermark hold for unhandled messages ----

type watermarkHold struct {
	mu       sync.Mutex
	held     map[string]map[int]bool
	maxSeen  map[string]int
	sessions map[string]*activeSession
}

func (s *Service) holdState() *watermarkHold {
	s.holdOnce.Do(func() {
		s.hold = &watermarkHold{held: map[string]map[int]bool{}, maxSeen: map[string]int{}, sessions: map[string]*activeSession{}}
	})
	return s.hold
}

// holdUnhandled remembers messages that were neither handled nor judged
// irrelevant, so the watermark cannot move past them.
func (s *Service) holdUnhandled(accountID string, chatID int64, ids []int) {
	h := s.holdState()
	key := chatKey(accountID, chatID)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[key] == nil {
		h.held[key] = map[int]bool{}
	}
	for _, id := range ids {
		if id > 0 {
			h.held[key][id] = true
		}
	}
}

func (s *Service) releaseHandled(accountID string, chatID int64, ids []int) {
	h := s.holdState()
	key := chatKey(accountID, chatID)
	h.mu.Lock()
	for _, id := range ids {
		delete(h.held[key], id)
	}
	maxSeen := h.maxSeen[key]
	h.mu.Unlock()
	if maxSeen > 0 {
		s.advanceWatermark(accountID, chatID, maxSeen)
	}
}

// capWatermarkLocked returns the highest watermark allowed: below the
// smallest held message. Caller holds h.mu.
func capWatermark(h *watermarkHold, key string, target int) int {
	for id := range h.held[key] {
		if id <= target && id-1 < target {
			target = id - 1
		}
	}
	return target
}

// ---- running tool tracking ----

func (s *Service) trackSession(sess *activeSession) {
	if sess == nil {
		return
	}
	h := s.holdState()
	h.mu.Lock()
	h.sessions[sess.id] = sess
	h.mu.Unlock()
}

func (s *Service) untrackSession(sess *activeSession) {
	if sess == nil {
		return
	}
	h := s.holdState()
	h.mu.Lock()
	delete(h.sessions, sess.id)
	h.mu.Unlock()
}

func (s *Service) sessionByID(id string) *activeSession {
	if id == "" {
		return nil
	}
	h := s.holdState()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (s *Service) noteToolStart(runID, tool string) {
	if sess := s.sessionByID(runID); sess != nil {
		sess.setCurrentTool(tool)
	}
}

func (s *Service) noteToolEnd(runID, tool string) {
	if sess := s.sessionByID(runID); sess != nil {
		sess.clearCurrentTool(tool)
	}
}

// bufferedMsgIDs returns message ids of a chat that are waiting in the
// debounce buffer, deferred for re-routing, queued behind the cap, or
// buffered for injection into a running session.
func (s *Service) bufferedMsgIDs(accountID string, chatID int64) map[int]bool {
	q := s.queueFor(accountID, chatID)
	out := map[int]bool{}
	q.mu.Lock()
	defer q.mu.Unlock()
	add := func(list []core.IncomingMessage) {
		for _, m := range list {
			out[m.MsgID] = true
		}
	}
	add(q.pending)
	add(q.deferredRoute)
	for _, t := range q.queuedTurns {
		add(t)
	}
	for _, sess := range q.sessions {
		sess.mu.Lock()
		add(sess.steering)
		sess.mu.Unlock()
	}
	return out
}
