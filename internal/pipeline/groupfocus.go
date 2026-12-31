package pipeline

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"tgagent/internal/core"
)

// Debounce tuning for addressed messages and busy groups.
const (
	defaultFastTrack = 2 * time.Second
	defaultMaxWait   = 30 * time.Second
)

// fastTrackDelay is the short quiet window used once a pending batch
// contains a message that directly addresses the bot.
func (s *Service) fastTrackDelay() time.Duration {
	if s.Debounce != nil && s.Debounce.FastTrack > 0 {
		return s.Debounce.FastTrack
	}
	if testing.Testing() && s.Debounce == nil {
		return 0
	}
	if testing.Testing() && s.Debounce != nil && s.Debounce.Min == 0 && s.Debounce.Max == 0 {
		return 0
	}
	return defaultFastTrack
}

// maxBatchWait caps how long the first buffered message of a batch may
// wait, so a busy group cannot keep resetting the quiet window forever.
// Negative disables the cap.
func (s *Service) maxBatchWait() time.Duration {
	if s.Debounce != nil && s.Debounce.MaxWait != 0 {
		if s.Debounce.MaxWait < 0 {
			return 0
		}
		return s.Debounce.MaxWait
	}
	if testing.Testing() {
		return 0
	}
	return defaultMaxWait
}

// addressesBot reports whether m directly addresses this account: an
// @mention, a direct reply to one of our own messages, or an inline
// button press.
func (s *Service) addressesBot(m core.IncomingMessage) bool {
	if strings.HasPrefix(m.Text, "[按鈕選擇]") {
		return true
	}
	return s.isDirectlyAddressed(m.AccountID, m.ChatID, []core.IncomingMessage{m})
}

func isGroupChat(chatType string) bool {
	return chatType == "group" || chatType == "supergroup"
}

// speakerName returns a stable display name for a sender, falling back to
// the people table and then "user#<id>" when Telegram gave no name.
func (s *Service) speakerName(accountID string, senderID int64, name string) string {
	if n := strings.TrimSpace(name); n != "" {
		return n
	}
	if s.Memory != nil && senderID > 0 {
		if p, err := s.Memory.GetPerson(accountID, senderID); err == nil && p != nil {
			if n := strings.TrimSpace(p.DisplayName); n != "" {
				return n
			}
			if u := strings.TrimSpace(p.Username); u != "" {
				return "@" + strings.TrimPrefix(u, "@")
			}
		}
	}
	if senderID > 0 {
		return fmt.Sprintf("user#%d", senderID)
	}
	return "user"
}

// schedulePendingLocked (re)arms q.timer for the pending batch according
// to fast-track and max-wait rules. Caller holds q.mu.
func (s *Service) schedulePendingLocked(key string, q *chatQueue, pol chatPolicy, delay time.Duration) {
	if max := s.maxBatchWait(); max > 0 && !q.firstAt.IsZero() {
		if remain := time.Until(q.firstAt.Add(max)); remain < delay {
			delay = remain
		}
	}
	if delay < 0 {
		delay = 0
	}
	if q.timer != nil {
		q.timer.Stop()
	}
	q.timer = time.AfterFunc(delay, func() { s.flush(key, q, pol) })
}

// enqueuePendingLocked appends msg to the pending batch and decides the
// debounce timer. Caller holds q.mu.
//
//   - A message that directly addresses the bot switches the batch to the
//     short fast-track window.
//   - While a batch is fast-tracked, later messages that do NOT address
//     the bot are buffered without resetting the fast-track timer.
//   - Otherwise the normal quiet window applies, capped by maxBatchWait
//     measured from the first buffered message.
func (s *Service) enqueuePendingLocked(key string, q *chatQueue, pol chatPolicy, msg core.IncomingMessage) {
	if len(q.pending) == 0 || q.firstAt.IsZero() {
		q.firstAt = time.Now()
	}
	q.pending = append(q.pending, msg)
	addressed := s.addressesBot(msg)
	if addressed {
		q.fast = true
	} else if q.fast && q.timer != nil && !q.running {
		return // keep the fast-track timer
	}
	delay := s.policyDebounceDelay(pol)
	if q.fast {
		delay = s.fastTrackDelay()
	}
	s.schedulePendingLocked(key, q, pol, delay)
}

// steeringAllowed decides whether a message arriving mid-turn may steer
// the running turn. In selective groups only messages that directly
// address the bot, or follow-ups from the active requester that are not
// replies to another member, may steer; other members' chatter is left
// for the next batch.
func (s *Service) steeringAllowed(q *chatQueue, pol chatPolicy, msg core.IncomingMessage) bool {
	if !pol.Selective || !isGroupChat(msg.ChatType) {
		return true
	}
	if s.addressesBot(msg) {
		return true
	}
	if msg.SenderID == 0 || msg.SenderID != q.activeSender {
		return false
	}
	if msg.ReplyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.ReplyToID); err == nil && ref != nil {
			if ref.Role != "assistant" && ref.SenderID != 0 && ref.SenderID != msg.SenderID {
				return false // replying to another member
			}
		}
	}
	return true
}

// pickTurnTarget chooses the message a group turn should answer (and
// reply to): the last message in the batch that directly addressed the
// bot, otherwise the last message of the batch.
func (s *Service) pickTurnTarget(msgs []core.IncomingMessage) core.IncomingMessage {
	last := msgs[len(msgs)-1]
	if !isGroupChat(last.ChatType) {
		return last
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if s.addressesBot(msgs[i]) {
			return msgs[i]
		}
	}
	// Otherwise prefer the last member message over a trailing operator
	// message that does not address the bot (that one is context only).
	if acct, err := s.LoadAccount(last.AccountID); err == nil {
		for i := len(msgs) - 1; i >= 0; i-- {
			if !s.operatorContextOnly(acct, msgs[i]) {
				return msgs[i]
			}
		}
	}
	return last
}

// groupTurnFocus renders which batch messages are the current target in
// a group, so the model does not answer unrelated chatter.
func (s *Service) groupTurnFocus(target core.IncomingMessage, batch []core.IncomingMessage) string {
	if len(batch) == 0 || !isGroupChat(target.ChatType) {
		return ""
	}
	var addressed []core.IncomingMessage
	for _, m := range batch {
		if s.addressesBot(m) {
			addressed = append(addressed, m)
		}
	}
	line := func(m core.IncomingMessage) string {
		who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
		txt := strings.TrimSpace(m.Text)
		if rc := s.judgeReplyContext(m); rc != "" {
			txt += " " + rc
		}
		return fmt.Sprintf("- %s：%s", who, truncateRunes(txt, 200))
	}
	var sb strings.Builder
	sb.WriteString("[本輪回覆目標]\n")
	if len(addressed) > 0 {
		sb.WriteString("這一輪請回答以下直接叫你（@你、回覆你或按你的按鈕）的訊息：\n")
		for _, m := range addressed {
			sb.WriteString(line(m) + "\n")
		}
		var others []string
		for _, m := range batch {
			if !s.addressesBot(m) {
				others = append(others, line(m))
			}
		}
		if len(others) > 0 {
			sb.WriteString("同一批裡其他人的訊息只是群組背景對話，不要改去回答它們：\n")
			sb.WriteString(strings.Join(others, "\n") + "\n")
		}
	} else {
		sb.WriteString("這一輪要回應的是這批訊息（依序）：\n")
		for _, m := range batch {
			sb.WriteString(line(m) + "\n")
		}
	}
	sb.WriteString("回覆時注意每則訊息前面的 [發話者] 與 [Replying to ...]，不要把不同人的話混在一起。")
	return sb.String()
}
