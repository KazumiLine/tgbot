package pipeline

import (
	"fmt"
	"regexp"
	"strings"

	"tgagent/internal/core"
)

func chatKey(accountID string, chatID int64) string {
	return fmt.Sprintf("%s:%d", accountID, chatID)
}

func (s *Service) queueFor(accountID string, chatID int64) *chatQueue {
	key := chatKey(accountID, chatID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queues == nil {
		s.queues = map[string]*chatQueue{}
	}
	q, ok := s.queues[key]
	if !ok {
		q = &chatQueue{}
		s.queues[key] = q
	}
	return q
}

// replaceEdited overwrites the text/mention fields of the message with
// MsgID in list, returning whether it was found.
func replaceEdited(list []core.IncomingMessage, e core.IncomingMessage) bool {
	found := false
	for i := range list {
		if list[i].MsgID == e.MsgID && e.MsgID > 0 {
			list[i].Text = e.Text
			list[i].Mentioned = e.Mentioned
			list[i].Mentions = e.Mentions
			list[i].Edited = true
			found = true
		}
	}
	return found
}

func batchHasMsg(list []core.IncomingMessage, id int) bool {
	for _, m := range list {
		if m.MsgID == id && id > 0 {
			return true
		}
	}
	return false
}

// OnEdit handles Telegram message-edit updates.
//
//   - The stored message text is replaced by the edited text (edited_at set).
//   - Edits of the assistant's own messages, and edits that do not change
//     the text (e.g. link preview generation), are ignored.
//   - If the message is still waiting in the debounce queue / steering
//     buffer, the queued copy is updated so the decision and the answer
//     use the edited text.
//   - If a turn containing the message is running but has not sent
//     anything yet, its reply (based on the original text) is withheld and
//     the edited message is evaluated again afterwards.
//   - If the message's turn already finished without a reply, the edited
//     message is evaluated again under the same rules.
//   - If the assistant already replied, nothing more is sent.
func (s *Service) OnEdit(msg core.IncomingMessage) {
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
	if s.Memory == nil || msg.MsgID <= 0 {
		return
	}
	if stored, ferr := s.Memory.FindByTGMsgID(msg.AccountID, msg.ChatID, msg.MsgID); ferr == nil && stored != nil && stored.Role == "assistant" {
		return // edit of the assistant's own message
	}
	prev, ferr := s.Memory.FindUserByTGMsgID(msg.AccountID, msg.ChatID, msg.MsgID)
	if ferr != nil || prev == nil {
		s.Store.LogChat("info", msg.AccountID, msg.ChatID, fmt.Sprintf("edit ignored: msg=%d was not recorded", msg.MsgID))
		return
	}
	if prev.Content == msg.Text || sameTextIgnoringAttachmentMarker(prev.Content, msg.Text) {
		// No real text change (link preview, reaction metadata, or an edit
		// update that only differs by the bot's own attachment marker).
		// Keep the stored record, do not requeue, do not mark stale.
		return
	}
	old, state, found, err := s.Memory.ApplyEdit(msg.AccountID, msg.ChatID, msg.MsgID, msg.Text)
	if err != nil || !found {
		s.Store.LogChat("warn", msg.AccountID, msg.ChatID, fmt.Sprintf("edit: update stored message failed (found=%v): %v", found, err))
		return
	}
	msg.Edited = true
	// An operator edit that now says they took over stops the job right away.
	if s.isOperatorTakeover(msg) {
		s.handleOperatorTakeover(msg)
		return
	}
	logEdit := func(action string) {
		s.Store.LogChat("info", msg.AccountID, msg.ChatID, fmt.Sprintf(
			"message_edited msg=%d state=%s action=%s old=%q new=%q", msg.MsgID, state, action, truncateLog(old, 120), truncateLog(msg.Text, 120)))
	}

	q := s.queueFor(msg.AccountID, msg.ChatID)
	q.mu.Lock()
	if replaceEdited(q.pending, msg) {
		// An edit means the sender is still finishing the message: restart
		// the quiet window so the batch is judged with the final text.
		if s.addressesBot(msg) {
			q.fast = true
		}
		delay := s.policyDebounceDelay(pol)
		if q.fast {
			delay = s.fastTrackDelay()
		}
		s.schedulePendingLocked(chatKey(msg.AccountID, msg.ChatID), q, pol, delay)
		q.mu.Unlock()
		logEdit("updated queued message; it will be evaluated with the edited text")
		return
	}
	for _, sess := range q.sessions {
		sess.mu.Lock()
		if replaceEdited(sess.steering, msg) {
			sess.mu.Unlock()
			q.mu.Unlock()
			logEdit("updated buffered steering message")
			return
		}
		if batchHasMsg(sess.batch, msg.MsgID) {
			if sess.replied {
				sess.mu.Unlock()
				q.mu.Unlock()
				logEdit("assistant already replied; stored text updated only")
				return
			}
			sess.stale = true
			sess.staleEditUnchanged = batchTextUnchangedByEdit(sess.batch, msg)
			replaceEdited(sess.batch, msg)
			sess.mu.Unlock()
			q.activeStale = true
			if !batchHasMsg(q.pending, msg.MsgID) {
				q.pending = append(q.pending, msg)
			}
			q.mu.Unlock()
			logEdit("turn in progress without reply; original-text reply withheld, edited text will be re-evaluated")
			if s.Memory != nil {
				s.Memory.SetTurnState(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "pending", false)
			}
			return
		}
		sess.mu.Unlock()
	}
	for i := range q.queuedTurns {
		if replaceEdited(q.queuedTurns[i], msg) {
			q.mu.Unlock()
			logEdit("updated queued turn; it will run with the edited text")
			return
		}
	}
	if replaceEdited(q.deferredRoute, msg) {
		q.mu.Unlock()
		logEdit("updated deferred message; it will be re-evaluated with the edited text")
		return
	}
	if replaceEdited(q.steering, msg) {
		q.mu.Unlock()
		logEdit("updated buffered steering message")
		return
	}
	if q.running && batchHasMsg(q.activeBatch, msg.MsgID) {
		if q.activeReplied {
			q.mu.Unlock()
			logEdit("assistant already replied; stored text updated only")
			return
		}
		q.activeStale = true
		q.activeStaleEditUnchanged = batchTextUnchangedByEdit(q.activeBatch, msg)
		replaceEdited(q.activeBatch, msg)
		if !batchHasMsg(q.pending, msg.MsgID) {
			q.pending = append(q.pending, msg)
		}
		q.mu.Unlock()
		logEdit("turn in progress without reply; original-text reply withheld, edited text will be re-evaluated")
		if s.Memory != nil {
			s.Memory.SetTurnState(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "pending", false)
		}
		return
	}
	q.mu.Unlock()

	switch state {
	case "replied":
		logEdit("assistant already replied; stored text updated only")
		return
	case "silent":
		logEdit("no reply was produced; re-evaluating edited text")
		s.requeueEdited(msg, pol)
		return
	case "pending":
		// Recorded but not queued (e.g. process restarted). Treat like
		// not yet answered.
		logEdit("no outcome recorded; re-evaluating edited text")
		s.requeueEdited(msg, pol)
		return
	}
	// Unknown state (message recorded before edit tracking existed):
	// only update the stored text.
	logEdit("unknown turn state; stored text updated only")
}

// requeueEdited puts the edited message back into the chat queue as a
// pending message (marked pending again) so it goes through debounce and
// the normal selective rules with its new text.
func (s *Service) requeueEdited(msg core.IncomingMessage, pol chatPolicy) {
	if s.Memory != nil {
		s.Memory.SetTurnState(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "pending", false)
	}
	if strings.TrimSpace(msg.Text) == "" && msg.MediaPath == "" {
		return
	}
	s.enqueue(msg, pol)
}

// withholdStaleReply reports whether the running turn in this chat must
// not send anything because one of its messages was edited before the
// reply went out.
func (s *Service) withholdStaleReply(accountID string, chatID int64) bool {
	q := s.queueFor(accountID, chatID)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, sess := range q.sessions {
		sess.mu.Lock()
		stale := sess.stale && !sess.replied
		sess.mu.Unlock()
		if stale {
			return true
		}
	}
	return q.running && q.activeStale && !q.activeReplied
}

// noteTurnReplied records that the running turn sent something to the
// chat, so later edits of its messages do not trigger another reply.
func (s *Service) noteTurnReplied(accountID string, chatID int64) {
	q := s.queueFor(accountID, chatID)
	q.mu.Lock()
	var ids []int
	running := q.running || len(q.sessions) > 0
	for _, sess := range q.sessions {
		sess.mu.Lock()
		ids = append(ids, msgIDsOf(sess.batch)...)
		sess.replied = true
		sess.mu.Unlock()
	}
	if len(ids) == 0 {
		ids = msgIDsOf(q.activeBatch)
	}
	q.activeReplied = true
	q.mu.Unlock()
	if running && s.Memory != nil {
		s.Memory.SetTurnState(accountID, chatID, ids, "replied", false)
	}
}

var attachmentMarkerRe = regexp.MustCompile(`\[(?:圖片附件|檔案附件):[^\]\n]*\]`)

// stripAttachmentMarkers removes the "[圖片附件: ...]" / "[檔案附件: ...]"
// markers the bot appends to stored messages.
func stripAttachmentMarkers(s string) string {
	return strings.TrimSpace(attachmentMarkerRe.ReplaceAllString(s, ""))
}

// sameTextIgnoringAttachmentMarker reports whether two texts are equal once
// attachment markers and surrounding whitespace are ignored.
func sameTextIgnoringAttachmentMarker(a, b string) bool {
	return stripAttachmentMarkers(a) == stripAttachmentMarkers(b)
}

// batchTextUnchangedByEdit reports whether replacing msg in batch leaves the
// text effectively unchanged once attachment markers are ignored.
func batchTextUnchangedByEdit(batch []core.IncomingMessage, msg core.IncomingMessage) bool {
	for _, m := range batch {
		if m.MsgID == msg.MsgID && msg.MsgID > 0 {
			return sameTextIgnoringAttachmentMarker(m.Text, msg.Text)
		}
	}
	return false
}

// staleEditWasNoop reports whether the stale mark came from an edit that did
// not effectively change the message text. In that case the completed reply
// (including a Cursor result) is delivered normally and the message is not
// run again.
func (s *Service) staleEditWasNoop(accountID string, chatID int64) bool {
	q := s.queueFor(accountID, chatID)
	q.mu.Lock()
	defer q.mu.Unlock()
	seen := false
	allNoop := true
	for _, sess := range q.sessions {
		sess.mu.Lock()
		if sess.stale && !sess.replied {
			seen = true
			if !sess.staleEditUnchanged {
				allNoop = false
			}
		}
		sess.mu.Unlock()
	}
	if !seen && q.running && q.activeStale && !q.activeReplied {
		seen = true
		allNoop = q.activeStaleEditUnchanged
	}
	return seen && allNoop
}

// dropNoopEditedPending removes requeued copies of msgIDs that were only
// "edited" by an attachment-marker difference, so they are not run again.
func (s *Service) dropNoopEditedPending(accountID string, chatID int64, msgIDs []int) {
	q := s.queueFor(accountID, chatID)
	q.mu.Lock()
	defer q.mu.Unlock()
	kept := q.pending[:0]
	for _, m := range q.pending {
		drop := false
		for _, id := range msgIDs {
			if id > 0 && m.MsgID == id && m.Edited {
				drop = true
			}
		}
		if !drop {
			kept = append(kept, m)
		}
	}
	q.pending = kept
}
