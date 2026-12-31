package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
)

// Operator takeover: when the operator says they have taken over a topic
// (「我正在改」「我接手」「不用處理了」「交給我」...), the assistant stops the
// running job on that topic right away, says so briefly, and remembers the
// takeover so later samples or follow-up jobs do not resume it.

const takeoverAckText = "好，這件交給你，我先停了"

// takeoverTTL bounds how long a recorded takeover keeps suppressing
// follow-ups on the same topic.
const takeoverTTL = 6 * time.Hour

// takeoverPhrases are clear statements that the operator is handling it.
// 「我看看」 is deliberately absent: it is ambiguous and left to the model.
var takeoverPhrases = []string{
	"我正在改", "我在改", "我來改", "我自己改", "我這邊改", "我已經在改", "正在修改", "我正在修改", "我在修改",
	"我接手", "我來接手", "我已經接手", "我已接手", "我這邊接手",
	"我來處理", "我處理了", "我來處理了", "我已經處理", "我已處理", "我這邊處理", "我自己處理", "我正在處理", "我在處理",
	"不用處理了", "不用處理", "不需要處理了", "不用你處理", "不用你弄", "不用弄了", "你不用處理", "你不用管",
	"交給我", "交給我就好", "我來弄", "我來搞定", "我搞定",
	"我改了", "我已經改了", "我已改了", "這個我改了", "我改好了", "我已經改好",
}

// isTakeoverText reports whether text clearly says the sender took over.
func isTakeoverText(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" {
		return false
	}
	for _, neg := range []string{"還沒", "沒有接手", "不是我", "不要交給我", "別交給我"} {
		if strings.Contains(t, neg) {
			return false
		}
	}
	for _, p := range takeoverPhrases {
		if strings.Contains(t, p) {
			return true
		}
	}
	return false
}

// isOperatorTakeover reports whether msg is an operator message that says
// the operator has taken over. A reply to the assistant's own job message
// counts the same way when its text says so.
func (s *Service) isOperatorTakeover(msg core.IncomingMessage) bool {
	if !msg.IsOperator || msg.IsButtonCallback {
		return false
	}
	return isTakeoverText(msg.Text)
}

// takeoverRecord is persisted per chat in settings.
type takeoverRecord struct {
	AccountID string    `json:"account_id"`
	ChatID    int64     `json:"chat_id"`
	By        string    `json:"by"`
	ByID      int64     `json:"by_id"`
	At        time.Time `json:"at"`
	MsgID     int       `json:"msg_id"`
	Text      string    `json:"text"`
	Topic     string    `json:"topic"`
	JobIDs    []string  `json:"job_ids,omitempty"`
}

func takeoverKey(accountID string, chatID int64) string {
	return fmt.Sprintf("chat_takeover:%s:%d", accountID, chatID)
}

func (s *Service) loadTakeover(accountID string, chatID int64) (takeoverRecord, bool) {
	if s.Store == nil {
		return takeoverRecord{}, false
	}
	raw := strings.TrimSpace(s.Store.GetSetting(takeoverKey(accountID, chatID)))
	if raw == "" {
		return takeoverRecord{}, false
	}
	var rec takeoverRecord
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return takeoverRecord{}, false
	}
	if time.Since(rec.At) > takeoverTTL {
		return takeoverRecord{}, false
	}
	return rec, true
}

func (s *Service) saveTakeover(rec takeoverRecord) {
	if s.Store == nil {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = s.Store.SetSetting(takeoverKey(rec.AccountID, rec.ChatID), string(b))
}

// topicStopwords are ignored when comparing topics.
var topicStopwords = []string{"這個", "那個", "問題", "一樣", "確認", "一下", "幫我", "我們", "你們", "可以", "應該", "就是", "現在", "已經", "什麼", "怎麼"}

func topicBigrams(text string) map[string]bool {
	out := map[string]bool{}
	r := []rune(strings.ToLower(text))
	var word []rune
	flush := func() {
		if len(word) >= 2 {
			out[string(word)] = true
		}
		word = nil
	}
	var han []rune
	flushHan := func() {
		for i := 0; i+1 < len(han); i++ {
			bg := string(han[i : i+2])
			skip := false
			for _, sw := range topicStopwords {
				if bg == sw {
					skip = true
				}
			}
			if !skip {
				out[bg] = true
			}
		}
		han = nil
	}
	for _, c := range r {
		switch {
		case c >= 0x4e00 && c <= 0x9fff:
			flush()
			han = append(han, c)
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			flushHan()
			word = append(word, c)
		default:
			flush()
			flushHan()
		}
	}
	flush()
	flushHan()
	return out
}

// sameTopic reports whether two texts plausibly talk about the same thing.
func sameTopic(a, b string) bool {
	ba, bb := topicBigrams(a), topicBigrams(b)
	if len(ba) == 0 || len(bb) == 0 {
		return false
	}
	shared := 0
	for k := range ba {
		if bb[k] {
			shared++
		}
	}
	return shared >= 2
}

// recentChatText returns recent chat text before msgID, used as topic context
// for a short takeover message such as 「我正在改」.
func (s *Service) recentChatText(accountID string, chatID int64, beforeMsgID int, limit int) string {
	if s.Store == nil {
		return ""
	}
	rows, err := s.Store.DB().Query(`SELECT content FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id<? AND tg_msg_id>0 ORDER BY tg_msg_id DESC LIMIT ?`,
		accountID, chatID, beforeMsgID, limit)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			parts = append(parts, c)
		}
	}
	return strings.Join(parts, "\n")
}

// handleOperatorTakeover processes an operator takeover message immediately
// (no debounce). It cancels running sessions on the same topic, records the
// takeover and acknowledges briefly when something was stopped.
// Returns true when the message was consumed.
func (s *Service) handleOperatorTakeover(msg core.IncomingMessage) bool {
	if !s.isOperatorTakeover(msg) {
		return false
	}
	q := s.queueFor(msg.AccountID, msg.ChatID)

	topic := strings.TrimSpace(msg.Text)
	if msg.ReplyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.ReplyToID); err == nil && ref != nil {
			topic += "\n" + ref.Content
		}
	}
	context := topic + "\n" + s.recentChatText(msg.AccountID, msg.ChatID, msg.MsgID, 12)

	q.mu.Lock()
	sessions := append([]*activeSession(nil), q.sessions...)
	q.mu.Unlock()

	var cancelled []*activeSession
	var topics []string
	for _, sess := range sessions {
		st := sess.activePrompt + "\n" + sess.taskSummary
		for _, m := range sess.batch {
			st += "\n" + m.Text
		}
		// One running job in the chat: the takeover refers to it unless it
		// is clearly about something else. With several, require overlap.
		if sameTopic(context, st) || (len(sessions) == 1 && !sess.independent) {
			cancelled = append(cancelled, sess)
			topics = append(topics, sess.activePrompt)
		}
	}
	for _, sess := range cancelled {
		sess.markTakenOver()
		s.cancelSession(sess)
	}

	rec := takeoverRecord{
		AccountID: msg.AccountID, ChatID: msg.ChatID,
		By: s.speakerName(msg.AccountID, msg.SenderID, msg.SenderName), ByID: msg.SenderID,
		At: time.Now(), MsgID: msg.MsgID, Text: strings.TrimSpace(msg.Text),
		Topic: strings.TrimSpace(context + "\n" + strings.Join(topics, "\n")),
	}
	for _, sess := range cancelled {
		rec.JobIDs = append(rec.JobIDs, sess.id)
	}
	if len(topics) == 0 {
		// Nothing running now: the job may have just finished. Remember the
		// topic from the latest job in this chat if it matches.
		if p := s.latestJobPrompt(msg.AccountID, msg.ChatID); p != "" && sameTopic(context, p) {
			rec.Topic += "\n" + p
		}
	}
	s.saveTakeover(rec)

	// Drop the takeover message from any pending buffer so it is not
	// judged again later.
	q.mu.Lock()
	q.pending = removeMsgID(q.pending, msg.MsgID)
	q.mu.Unlock()
	s.markTurn(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "silent")
	s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)

	if s.Store != nil {
		s.Store.LogChat("info", msg.AccountID, msg.ChatID,
			fmt.Sprintf("operator_takeover msg=%d by=%s cancelled_jobs=%v", msg.MsgID, rec.By, rec.JobIDs))
	}
	if len(cancelled) > 0 {
		s.sendChatNotice(msg, takeoverAckText)
	}
	return true
}

func removeMsgID(msgs []core.IncomingMessage, id int) []core.IncomingMessage {
	out := msgs[:0:0]
	for _, m := range msgs {
		if m.MsgID != id {
			out = append(out, m)
		}
	}
	return out
}

func (s *Service) latestJobPrompt(accountID string, chatID int64) string {
	if s.Store == nil {
		return ""
	}
	var p string
	_ = s.Store.DB().QueryRow(`SELECT user_prompt FROM agent_jobs WHERE account_id=? AND chat_id=? ORDER BY started_at DESC LIMIT 1`,
		accountID, chatID).Scan(&p)
	return p
}

func (as *activeSession) markTakenOver() {
	if as == nil {
		return
	}
	as.mu.Lock()
	as.takenOver = true
	as.mu.Unlock()
}

func (as *activeSession) wasTakenOver() bool {
	if as == nil {
		return false
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.takenOver
}

// operatorTakeoverSince looks for an operator takeover message in this chat
// stored after the trigger batch (tg msg id greater than the batch max, or
// recorded in memory after the session started). Returns the message.
func (s *Service) operatorTakeoverSince(acct *Account, chatID int64, afterMsgID int) (core.IncomingMessage, bool) {
	if s.Store == nil || acct == nil || acct.OperatorUserID == 0 || afterMsgID <= 0 {
		return core.IncomingMessage{}, false
	}
	rows, err := s.Store.DB().Query(`SELECT tg_msg_id, sender_id, sender_name, content, reply_to_id, chat_type FROM messages
		WHERE account_id=? AND chat_id=? AND role='user' AND tg_msg_id>? AND sender_id=? ORDER BY tg_msg_id`,
		acct.ID, chatID, afterMsgID, acct.OperatorUserID)
	if err != nil {
		return core.IncomingMessage{}, false
	}
	defer rows.Close()
	for rows.Next() {
		var m core.IncomingMessage
		if rows.Scan(&m.MsgID, &m.SenderID, &m.SenderName, &m.Text, &m.ReplyToID, &m.ChatType) != nil {
			continue
		}
		m.AccountID, m.ChatID, m.IsOperator = acct.ID, chatID, true
		if isTakeoverText(m.Text) {
			return m, true
		}
	}
	return core.IncomingMessage{}, false
}

// stopForTakeover records a takeover found by a recheck and acknowledges it
// once per takeover message.
func (s *Service) stopForTakeover(acct *Account, msg core.IncomingMessage, trigger []core.IncomingMessage, stage string) {
	prev, had := s.loadTakeover(acct.ID, msg.ChatID)
	if had && prev.MsgID == msg.MsgID {
		return
	}
	rec := takeoverRecord{
		AccountID: acct.ID, ChatID: msg.ChatID,
		By: s.speakerName(acct.ID, msg.SenderID, msg.SenderName), ByID: msg.SenderID,
		At: time.Now(), MsgID: msg.MsgID, Text: strings.TrimSpace(msg.Text),
		Topic: batchPromptText(trigger) + "\n" + strings.TrimSpace(msg.Text),
	}
	s.saveTakeover(rec)
	s.markTurn(acct.ID, msg.ChatID, []int{msg.MsgID}, "silent")
	if s.Store != nil {
		s.Store.LogChat("info", acct.ID, msg.ChatID,
			fmt.Sprintf("operator_takeover msg=%d by=%s detected=%s; stopping without reply", msg.MsgID, rec.By, stage))
	}
	s.sendChatNotice(msg, takeoverAckText)
}

// batchTakenOver reports whether a recorded takeover covers this batch, so a
// later sample or follow-up must not resume it. A batch that directly
// addresses the bot with a new request is not suppressed.
func (s *Service) batchTakenOver(msgs []core.IncomingMessage) bool {
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	rec, ok := s.loadTakeover(last.AccountID, last.ChatID)
	if !ok {
		return false
	}
	for _, m := range msgs {
		if m.MsgID > rec.MsgID && (s.addressesBot(m) || looksStandaloneRequest(m.Text)) && !isTakeoverText(m.Text) {
			return false
		}
	}
	text := batchPromptText(msgs)
	for _, m := range msgs {
		if m.MsgID > 0 && m.MsgID <= rec.MsgID {
			// Messages that were already around when the operator took over.
			if sameTopic(text, rec.Topic) {
				return true
			}
		}
	}
	return sameTopic(text, rec.Topic) && !batchHasNewRequest(msgs, rec.MsgID)
}

func batchHasNewRequest(msgs []core.IncomingMessage, after int) bool {
	for _, m := range msgs {
		if m.MsgID > after && !isTakeoverText(m.Text) {
			return true
		}
	}
	return false
}

// noteTakeoverInBatch records takeover messages contained in a batch that was
// judged after the fact (e.g. a debounce batch that flushed after the job
// ended). Returns true when the batch contains an operator takeover.
func (s *Service) noteTakeoverInBatch(msgs []core.IncomingMessage) bool {
	found := false
	for _, m := range msgs {
		if !s.isOperatorTakeover(m) {
			continue
		}
		found = true
		if prev, ok := s.loadTakeover(m.AccountID, m.ChatID); ok && prev.MsgID == m.MsgID {
			continue
		}
		ctx := batchPromptText(msgs) + "\n" + s.recentChatText(m.AccountID, m.ChatID, m.MsgID, 12)
		if p := s.latestJobPrompt(m.AccountID, m.ChatID); p != "" {
			ctx += "\n" + p
		}
		s.saveTakeover(takeoverRecord{
			AccountID: m.AccountID, ChatID: m.ChatID,
			By: s.speakerName(m.AccountID, m.SenderID, m.SenderName), ByID: m.SenderID,
			At: time.Now(), MsgID: m.MsgID, Text: strings.TrimSpace(m.Text), Topic: ctx,
		})
		if s.Store != nil {
			s.Store.LogChat("info", m.AccountID, m.ChatID,
				fmt.Sprintf("operator_takeover msg=%d recorded after the job ended; follow-ups on this topic will not resume it", m.MsgID))
		}
	}
	return found
}

// dropSessionWithoutRun removes a session that was registered but must not
// run (the operator took over its topic) and marks its batch silent.
func (s *Service) dropSessionWithoutRun(key string, q *chatQueue, sess *activeSession, msgs []core.IncomingMessage) {
	s.untrackSession(sess)
	q.mu.Lock()
	for i, cur := range q.sessions {
		if cur == sess {
			q.sessions = append(q.sessions[:i], q.sessions[i+1:]...)
			break
		}
	}
	if len(q.sessions) == 0 {
		q.running = false
		q.steerable = false
	}
	q.mu.Unlock()
	if len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		s.markTurn(last.AccountID, last.ChatID, msgIDsOf(msgs), "silent")
	}
}

// recheckTakeoverBeforeStart runs right before a job starts reasoning.
func (s *Service) recheckTakeoverBeforeStart(acct *Account, msgs []core.IncomingMessage, sess *activeSession) bool {
	if len(msgs) == 0 || acct == nil {
		return false
	}
	last := msgs[len(msgs)-1]
	if m, ok := s.operatorTakeoverSince(acct, last.ChatID, maxMsgID(msgs)); ok {
		if sess != nil {
			sess.markTakenOver()
		}
		s.stopForTakeover(acct, m, msgs, "before_start")
		return true
	}
	if sess.wasTakenOver() {
		return true
	}
	return false
}
