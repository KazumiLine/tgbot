package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
)

// AskPersonButtonPrefix tags helper-bot button values that answer a
// pending ask_person approval: "askperson:<approvalID>:<option>".
const AskPersonButtonPrefix = "askperson:"

func (s *Service) operatorChatID(accountID string) (int64, error) {
	acct, err := s.LoadAccount(accountID)
	if err != nil {
		return 0, err
	}
	if acct.OperatorUserID == 0 {
		return 0, fmt.Errorf("operator_user_id not set")
	}
	return acct.OperatorUserID, nil
}

// NotifyOperatorMessage sends text to the operator private chat as a
// single message and returns (chatID, sent message id).
func (s *Service) NotifyOperatorMessage(ctx context.Context, accountID, text string) (int64, int, error) {
	chatID, err := s.operatorChatID(accountID)
	if err != nil {
		return 0, 0, err
	}
	if s.BridgeFor == nil {
		return chatID, 0, errors.New("no bridge")
	}
	b, ok := s.BridgeFor(accountID)
	if !ok || b == nil {
		return chatID, 0, errors.New("account bridge offline")
	}
	id, err := b.SendText(ctx, chatID, text, 0)
	return chatID, id, err
}

type inlineMsgSender interface {
	SendInlineBotMsg(ctx context.Context, chatID int64, botUsername string, query string, replyToMsgID int) (int, error)
}

func askOptionsText(question string, options []string) string {
	var sb strings.Builder
	sb.WriteString(question)
	for _, o := range options {
		sb.WriteString("\n• " + o)
	}
	return sb.String()
}

// SendOperatorQuestion delivers an ask_person question to the operator
// DM. With options it tries the helper bot's inline mode (buttons whose
// values are tagged with the approval id); if that is unavailable it
// falls back to the plain question with the options listed as bullets.
// Returns (chatID, sent message id).
func (s *Service) SendOperatorQuestion(ctx context.Context, accountID, approvalID, question string, options []string) (int64, int, error) {
	chatID, err := s.operatorChatID(accountID)
	if err != nil {
		return 0, 0, err
	}
	if len(options) > 0 {
		if id, ok := s.sendOperatorQuestionButtons(ctx, accountID, chatID, approvalID, question, options); ok {
			return chatID, id, nil
		}
		question = askOptionsText(question, options)
	}
	return s.NotifyOperatorMessage(ctx, accountID, question)
}

func (s *Service) sendOperatorQuestionButtons(ctx context.Context, accountID string, chatID int64, approvalID, question string, options []string) (int, bool) {
	var ib *inlinebot.Service
	if s.ToolsDeps != nil {
		if d := s.ToolsDeps(accountID); d != nil {
			ib, _ = d.InlineButtons.(*inlinebot.Service)
		}
	}
	if ib == nil || !ib.Configured() || s.BridgeFor == nil {
		return 0, false
	}
	b, ok := s.BridgeFor(accountID)
	if !ok || b == nil {
		return 0, false
	}
	sender, ok := b.(inlineMsgSender)
	if !ok {
		return 0, false
	}
	botUser, err := ib.EnsureUsername(ctx)
	if err != nil || botUser == "" {
		return 0, false
	}
	var rows [][]inlinebot.Button
	for _, o := range options {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		rows = append(rows, []inlinebot.Button{{Label: o, Value: AskPersonButtonPrefix + approvalID + ":" + o}})
	}
	if len(rows) == 0 {
		return 0, false
	}
	qtoken, err := ib.PrepareInline(accountID, chatID, question, rows)
	if err != nil {
		return 0, false
	}
	id, err := sender.SendInlineBotMsg(ctx, chatID, botUser, qtoken, 0)
	if err != nil {
		ib.CancelInline(qtoken)
		s.Store.LogChat("warn", accountID, chatID, "ask_person inline buttons failed, sending plain question: "+err.Error())
		return 0, false
	}
	return id, true
}

var askDeclineWords = map[string]bool{
	"取消": true, "不用": true, "拒絕": true, "算了": true, "先不要": true,
	"skip": true, "cancel": true, "deny": true, "no": true,
	"先取消": true,
}

func isAskDecline(text string) bool {
	return askDeclineWords[strings.ToLower(strings.TrimSpace(text))]
}

type pendingAsk struct {
	id string
}

// pendingAsks lists non-expired pending ask_person rows for the account,
// optionally restricted to a chat (rows with chat_id 0 are legacy).
func (s *Service) pendingAsks(accountID string, chatID int64) []pendingAsk {
	rows, err := s.Store.DB().Query(`SELECT id, expires_at FROM approvals
		WHERE kind='ask_person' AND status='pending' AND ref_id=? AND (chat_id=? OR chat_id=0)
		ORDER BY created_at`, accountID, chatID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []pendingAsk
	now := time.Now().UTC()
	for rows.Next() {
		var p pendingAsk
		var exp string
		if rows.Scan(&p.id, &exp) != nil {
			continue
		}
		if exp != "" {
			if t, err := time.Parse(time.RFC3339, exp); err == nil && now.After(t) {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

// resolveAsk finishes a pending ask_person row. decline marks it rejected.
func (s *Service) resolveAsk(id, answer string, decline bool) bool {
	var res interface{ RowsAffected() (int64, error) }
	var err error
	if decline {
		res, err = s.Store.DB().Exec(`UPDATE approvals SET status='rejected' WHERE id=? AND status='pending'`, id)
	} else {
		res, err = s.Store.DB().Exec(`UPDATE approvals SET answer=?, status='approved' WHERE id=? AND status='pending'`, answer, id)
	}
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *Service) ackAsk(msg core.IncomingMessage) {
	if msg.MsgID <= 0 || s.BridgeFor == nil {
		return
	}
	if b, ok := s.BridgeFor(msg.AccountID); ok && b != nil {
		_ = b.React(context.Background(), msg.ChatID, msg.MsgID, "👍")
	}
}

// matchAskReply resolves a pending ask_person question from a natural
// operator reply: an explicit Telegram reply to the question message, or
// (in the operator DM) the single pending question. Returns true when
// the message was consumed.
func (s *Service) matchAskReply(msg core.IncomingMessage) bool {
	if !msg.IsOperator || s.Store == nil || strings.TrimSpace(msg.Text) == "" {
		return false
	}
	var id string
	if msg.ReplyToID > 0 {
		_ = s.Store.DB().QueryRow(`SELECT id, expires_at FROM approvals WHERE kind='ask_person' AND status='pending'
			AND ref_id=? AND chat_id=? AND tg_msg_id=? AND tg_msg_id<>0 LIMIT 1`,
			msg.AccountID, msg.ChatID, msg.ReplyToID).Scan(&id, new(string))
		if id != "" {
			for _, p := range s.pendingAsks(msg.AccountID, msg.ChatID) {
				if p.id == id {
					return s.finishAskReply(msg, id)
				}
			}
			return false
		}
		// A reply to some other message is not an answer.
		return false
	}
	if msg.ChatType != "private" {
		return false
	}
	pending := s.pendingAsks(msg.AccountID, msg.ChatID)
	if len(pending) != 1 {
		return false
	}
	return s.finishAskReply(msg, pending[0].id)
}

func (s *Service) finishAskReply(msg core.IncomingMessage, id string) bool {
	text := strings.TrimSpace(msg.Text)
	decline := isAskDecline(text)
	if !s.resolveAsk(id, text, decline) {
		return false
	}
	s.Store.Audit(msg.AccountID, "ask_person_answer", "operator", id, text, "")
	s.ackAsk(msg)
	s.signalTaskAnswer(id, text, decline) // awakeable: wake parked task
	return true
}

// matchAskButton resolves a pending ask_person from a helper-bot button
// press tagged with the approval id. Returns true when consumed.
func (s *Service) matchAskButton(msg core.IncomingMessage) bool {
	if !msg.IsButtonCallback && !strings.HasPrefix(msg.Text, "[按鈕選擇]") {
		return false
	}
	v := strings.TrimSpace(strings.TrimPrefix(msg.Text, "[按鈕選擇]"))
	if !strings.HasPrefix(v, AskPersonButtonPrefix) {
		return false
	}
	rest := strings.TrimPrefix(v, AskPersonButtonPrefix)
	id, option, ok := strings.Cut(rest, ":")
	if !ok || id == "" {
		return false
	}
	var status, ref string
	if err := s.Store.DB().QueryRow(`SELECT status, ref_id FROM approvals WHERE id=? AND kind='ask_person'`, id).Scan(&status, &ref); err != nil {
		return false
	}
	if ref != msg.AccountID {
		return false
	}
	if status != "pending" {
		// Already answered or expired: fall back to a normal button message
		// carrying just the chosen option.
		return false
	}
	if !s.resolveAsk(id, option, isAskDecline(option)) {
		return false
	}
	s.Store.Audit(msg.AccountID, "ask_person_answer", "button", id, option, "")
	s.signalTaskAnswer(id, option, isAskDecline(option))
	return true
}
