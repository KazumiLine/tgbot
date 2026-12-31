package pipeline

import (
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
)

// operatorJoinWindow is how long an operator's participation in a group
// discussion keeps the bot from auto-replying to members' messages on that
// topic. It is at least 10 minutes, and never shorter than the chat's
// sampling interval.
const operatorJoinWindow = 10 * time.Minute

// selectiveGroupBatch reports whether msgs belong to a selective group chat
// (including interval-sampled groups).
func selectiveGroupBatch(pol chatPolicy, msgs []core.IncomingMessage) bool {
	if len(msgs) == 0 || !pol.Selective {
		return false
	}
	return isGroupChat(msgs[len(msgs)-1].ChatType)
}

// operatorContextOnly reports an operator message that does not @ the bot,
// reply to the bot, or press its button: in a selective group it is context.
func (s *Service) operatorContextOnly(acct *Account, m core.IncomingMessage) bool {
	if acct == nil || acct.OperatorUserID == 0 {
		return false
	}
	if !m.IsOperator && m.SenderID != acct.OperatorUserID {
		return false
	}
	return !s.addressesBot(m)
}

// filterOperatorContext removes operator context-only messages from a
// selective-group batch before judgment. It returns the remaining candidates
// and the removed messages.
func (s *Service) filterOperatorContext(acct *Account, pol chatPolicy, msgs []core.IncomingMessage) (kept, removed []core.IncomingMessage) {
	if !selectiveGroupBatch(pol, msgs) {
		return msgs, nil
	}
	for _, m := range msgs {
		if s.operatorContextOnly(acct, m) {
			removed = append(removed, m)
			continue
		}
		kept = append(kept, m)
	}
	return kept, removed
}

func (s *Service) operatorJoinWindowFor(pol chatPolicy) time.Duration {
	w := operatorJoinWindow
	if pol.SamplingMode == SamplingModeInterval && pol.SamplingIntervalMin > 0 {
		if d := time.Duration(pol.SamplingIntervalMin) * time.Minute; d > w {
			w = d
		}
	}
	return w
}

// operatorJoinedDiscussion reports whether the operator recently took part
// in the group discussion around msgs without addressing the bot: an
// operator context-only message inside the batch, or one stored in the chat
// within the join window before the batch. It returns that message's text
// plus the message it replied to, as topic context.
func (s *Service) operatorJoinedDiscussion(acct *Account, pol chatPolicy, msgs []core.IncomingMessage) (string, bool) {
	if !selectiveGroupBatch(pol, msgs) || acct == nil || acct.OperatorUserID == 0 || s.Store == nil {
		return "", false
	}
	last := msgs[len(msgs)-1]
	minID := 0
	for _, m := range msgs {
		if m.MsgID > 0 && (minID == 0 || m.MsgID < minID) {
			minID = m.MsgID
		}
	}
	var topic strings.Builder
	found := false
	for _, m := range msgs {
		if s.operatorContextOnly(acct, m) {
			found = true
			topic.WriteString(m.Text + "\n")
			if m.ReplyToID > 0 && s.Memory != nil {
				if ref, err := s.Memory.FindByTGMsgID(m.AccountID, m.ChatID, m.ReplyToID); err == nil && ref != nil {
					topic.WriteString(ref.Content + "\n")
				}
			}
		}
	}
	anchor := time.Now()
	for _, m := range msgs {
		if !m.At.IsZero() && m.At.Before(anchor) {
			anchor = m.At
		}
	}
	since := anchor.Add(-s.operatorJoinWindowFor(pol)).UTC().Format(time.RFC3339)
	rows, err := s.Store.DB().Query("SELECT tg_msg_id, content, reply_to_id FROM messages WHERE account_id=? AND chat_id=? AND role='user' AND sender_id=? AND tg_msg_id>0 AND tg_msg_id<? AND created_at>=? ORDER BY tg_msg_id DESC LIMIT 20",
		acct.ID, last.ChatID, acct.OperatorUserID, minID, since)
	if err != nil {
		return topic.String(), found
	}
	defer rows.Close()
	for rows.Next() {
		var id, replyTo int
		var content string
		if rows.Scan(&id, &content, &replyTo) != nil {
			continue
		}
		m := core.IncomingMessage{AccountID: acct.ID, ChatID: last.ChatID, ChatType: last.ChatType, MsgID: id,
			SenderID: acct.OperatorUserID, IsOperator: true, Text: content, ReplyToID: replyTo}
		if !s.operatorContextOnly(acct, m) {
			continue
		}
		found = true
		topic.WriteString(content + "\n")
		if replyTo > 0 && s.Memory != nil {
			if ref, err := s.Memory.FindByTGMsgID(acct.ID, last.ChatID, replyTo); err == nil && ref != nil {
				topic.WriteString(ref.Content + "\n")
			}
		}
	}
	return topic.String(), found
}

// suppressForOperatorJoin applies rules 1 and 2 to a selective-group batch
// that does not address the bot. It returns the candidates to judge and
// whether the batch must stay silent.
func (s *Service) suppressForOperatorJoin(acct *Account, pol chatPolicy, msgs []core.IncomingMessage, directlyAddressed bool) ([]core.IncomingMessage, bool) {
	if directlyAddressed || !selectiveGroupBatch(pol, msgs) {
		return msgs, false
	}
	kept, removed := s.filterOperatorContext(acct, pol, msgs)
	last := msgs[len(msgs)-1]
	if len(kept) == 0 {
		s.logSelective(acct.ID, last.ChatID, msgIDsOf(msgs), "ignore",
			fmt.Sprintf("operator messages %v do not address the bot; treated as context only", msgIDsOf(removed)))
		return kept, true
	}
	if topic, joined := s.operatorJoinedDiscussion(acct, pol, msgs); joined {
		batchText := batchPromptText(kept)
		for _, m := range kept {
			if m.ReplyToID > 0 && s.Memory != nil {
				if ref, err := s.Memory.FindByTGMsgID(m.AccountID, m.ChatID, m.ReplyToID); err == nil && ref != nil {
					batchText += "\n" + ref.Content
				}
			}
		}
		// Topic overlap is a hint only: the operator joining the recent
		// discussion is enough to keep the bot from auto-replying.
		_ = batchText
		_ = topic
		if true {
			s.logSelective(acct.ID, last.ChatID, msgIDsOf(msgs), "ignore",
				"operator joined this discussion without addressing the bot; not auto-replying")
			return kept, true
		}
	}
	return kept, false
}

// sessionCanceledByAdmin reports whether the session's job was canceled
// from the admin backend.
func (s *Service) sessionCanceledByAdmin(sess *activeSession) bool {
	if s.Store == nil || sess == nil || sess.id == "" {
		return false
	}
	var status string
	if err := s.Store.DB().QueryRow("SELECT status FROM agent_jobs WHERE id=?", sess.id).Scan(&status); err != nil {
		return false
	}
	if status != "canceled" && status != "canceling" {
		return false
	}
	var n int
	_ = s.Store.DB().QueryRow("SELECT COUNT(*) FROM agent_job_steps WHERE job_id=? AND summary LIKE '%管理員從後台手動中止%'", sess.id).Scan(&n)
	return n > 0
}
