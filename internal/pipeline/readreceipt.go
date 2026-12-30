package pipeline

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/vault"
)

// ReadReceiptConfig controls the prompt read receipt (✓✓) sent shortly
// after an accepted incoming message arrives, without waiting for the
// debounce window or the agent run.
type ReadReceiptConfig struct {
	Min, Max time.Duration // natural delay before marking read
	Timeout  time.Duration // per MarkRead call timeout
}

// DefaultReadReceipt is used by the real runtime.
var DefaultReadReceipt = ReadReceiptConfig{
	Min: 1000 * time.Millisecond, Max: 2000 * time.Millisecond, Timeout: 15 * time.Second,
}

func (s *Service) readReceipt() ReadReceiptConfig {
	if s.ReadReceipt != nil {
		return *s.ReadReceipt
	}
	if testing.Testing() {
		return ReadReceiptConfig{Timeout: 15 * time.Second}
	}
	return DefaultReadReceipt
}

// isSelfMessage reports whether msg was sent by this very account (e.g.
// operator self-chat commands). Such messages are never marked read.
func (s *Service) isSelfMessage(msg core.IncomingMessage) bool {
	if s.Store == nil || msg.SenderID == 0 {
		return false
	}
	var self int64
	if err := s.Store.DB().QueryRow(`SELECT tg_user_id FROM accounts WHERE id=?`, msg.AccountID).Scan(&self); err != nil {
		return false
	}
	return self != 0 && self == msg.SenderID
}

type readReceiptState struct {
	mu      sync.Mutex
	pending map[string]int // account:chat -> highest msg id awaiting receipt
	timers  map[string]*time.Timer
	wg      sync.WaitGroup
	closed  bool
}

// scheduleReadReceipt marks an accepted incoming message as read after a
// short natural delay. Bursts in the same chat are coalesced into one
// receipt up to the highest message id. Non-blocking.
func (s *Service) scheduleReadReceipt(msg core.IncomingMessage) {
	if msg.MsgID <= 0 || s.BridgeFor == nil || s.isSelfMessage(msg) {
		return
	}
	b, ok := s.BridgeFor(msg.AccountID)
	if !ok || b == nil {
		return
	}
	rm, ok := b.(readMarker)
	if !ok {
		return
	}
	cfg := s.readReceipt()
	key := fmt.Sprintf("%s:%d", msg.AccountID, msg.ChatID)

	rs := &s.readReceipts
	rs.mu.Lock()
	if rs.closed {
		rs.mu.Unlock()
		return
	}
	if rs.pending == nil {
		rs.pending = map[string]int{}
		rs.timers = map[string]*time.Timer{}
	}
	if msg.MsgID > rs.pending[key] {
		rs.pending[key] = msg.MsgID
	}
	if _, busy := rs.timers[key]; busy {
		rs.mu.Unlock()
		return
	}
	rs.wg.Add(1)
	rs.timers[key] = time.AfterFunc(jitter(cfg.Min, cfg.Max), func() {
		defer rs.wg.Done()
		rs.mu.Lock()
		maxID := rs.pending[key]
		delete(rs.pending, key)
		delete(rs.timers, key)
		closed := rs.closed
		rs.mu.Unlock()
		if closed || maxID <= 0 {
			return
		}
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := rm.MarkRead(ctx, msg.ChatID, maxID); err != nil {
			s.Store.LogChat("warn", msg.AccountID, msg.ChatID, "mark read on receipt: "+err.Error())
		}
	})
	rs.mu.Unlock()
}

// CloseReadReceipts cancels pending read-receipt timers and waits for
// in-flight receipts to finish.
func (s *Service) CloseReadReceipts() {
	rs := &s.readReceipts
	rs.mu.Lock()
	rs.closed = true
	for k, t := range rs.timers {
		if t.Stop() {
			rs.wg.Done()
		}
		delete(rs.timers, k)
	}
	rs.mu.Unlock()
	rs.wg.Wait()
}

// OnButtonClick handles a press of an inline button sent by the helper bot.
// It goes through the same accepted-chat gate, memory recording and
// operator-command handling as OnMessage, but skips the 10-20s debounce:
// a deliberate button press is acted on right away. If a turn is already
// running in that chat, the press is delivered as mid-turn steering.
func (s *Service) OnButtonClick(msg core.IncomingMessage) {
	acct, err := s.LoadAccount(msg.AccountID)
	if err != nil || !acct.Enabled {
		return
	}
	if msg.SenderID != 0 && acct.OperatorUserID != 0 && msg.SenderID == acct.OperatorUserID {
		msg.IsOperator = true
	}
	pol := s.policy(msg.AccountID, msg.ChatID)
	if !msg.IsOperator && (!pol.Found || !pol.Accepted) {
		return
	}
	if s.Memory != nil {
		_ = s.Memory.RecordWithMeta(msg.AccountID, msg.ChatID, msg.ChatType, msg.SenderID, msg.SenderName,
			"user", msg.Text, msg.MsgID, msg.ReplyToID, msg.ReplyQuote, msg.MediaPath, msg.MediaMIME)
		if msg.SenderID > 0 {
			_ = s.Memory.TouchPersonSeen(msg.AccountID, msg.SenderID, msg.SenderName, msg.SenderUsername)
		}
	}
	if msg.IsOperator {
		if consumed, rest := s.handleOperatorMemory(msg); consumed {
			s.markConsumed(msg)
			return
		} else if rest != "" {
			msg.Text = rest
		}
	}
	if msg.IsOperator && msg.ChatType == "private" {
		if handled := s.handleOperatorCommand(msg); handled {
			s.markConsumed(msg)
			return
		}
	}
	// Memory review buttons (記憶待審): run the tagged approve/deny as
	// the operator command; ignore presses by anyone else.
	if s.handleMemoryReviewButton(msg) {
		s.markConsumed(msg)
		return
	}
	if s.matchAskButton(msg) {
		s.markConsumed(msg)
		return
	}
	msg = stripAskButtonTag(msg)
	s.maybeEventRoutines(msg)

	key := fmt.Sprintf("%s:%d", msg.AccountID, msg.ChatID)
	s.mu.Lock()
	if s.queues == nil {
		s.queues = map[string]*chatQueue{}
	}
	q, ok := s.queues[key]
	if !ok {
		q = &chatQueue{}
		s.queues[key] = q
	}
	s.mu.Unlock()

	q.mu.Lock()
	if q.running && q.steerable {
		q.steering = append(q.steering, msg)
		q.mu.Unlock()
		return
	}
	q.pending = append(q.pending, msg)
	if q.timer != nil {
		q.timer.Stop()
	}
	q.timer = nil
	q.mu.Unlock()
	go s.flush(key, q, pol)
}

// OnSecretInputCompleted injects a non-secret completion event into the
// origin chat pipeline after the operator submits the Mini App secret form.
func (s *Service) OnSecretInputCompleted(req *vault.SecretInputRequest, cred *vault.Credential) {
	if req == nil || cred == nil || req.AccountID == "" || req.ChatID == 0 {
		return
	}
	chatType := req.ChatType
	if chatType == "" {
		chatType = "private"
	}
	text := fmt.Sprintf("[安全表單已完成] 憑證已存入密碼庫（id=%s, site=%s, label=%s），未包含明文密碼，請改用密碼庫工具繼續執行任務。",
		cred.ID, cred.Domain, cred.Label)
	s.OnButtonClick(core.IncomingMessage{
		AccountID:   req.AccountID,
		ChatID:      req.ChatID,
		ChatType:    chatType,
		SenderID:    req.OperatorUserID,
		SenderName:  "安全表單",
		Text:        text,
		IsOperator:       true,
		IsButtonCallback: true,
	})
}

// stripAskButtonTag removes the internal ask_person tag from a button
// press that was not consumed (approval already answered or expired).
func stripAskButtonTag(msg core.IncomingMessage) core.IncomingMessage {
	v := strings.TrimSpace(strings.TrimPrefix(msg.Text, "[按鈕選擇]"))
	if strings.HasPrefix(msg.Text, "[按鈕選擇]") && strings.HasPrefix(v, AskPersonButtonPrefix) {
		if _, option, ok := strings.Cut(strings.TrimPrefix(v, AskPersonButtonPrefix), ":"); ok {
			msg.Text = "[按鈕選擇] " + option
		}
	}
	return msg
}
