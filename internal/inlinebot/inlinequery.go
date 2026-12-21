package inlinebot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// InlineQueryPrefix starts every pending inline query token ("q:<hex>").
const InlineQueryPrefix = "q:"

// PendingTTL is how long a prepared inline payload stays answerable.
const PendingTTL = 60 * time.Second

type pendingInline struct {
	Text      string
	Keyboard  [][]inlineKeyboardButton
	ResultID  string
	Title     string
	AccountID string
	Batch     string
	Cleanup   func()
	Expires   time.Time
}

// PrepareInline stores the button callbacks for (accountID, chatID) and
// registers the message + keyboard under a fresh unguessable query token
// "q:<hex>". The account then sends that token through the helper bot's
// inline mode (messages.getInlineBotResults / sendInlineBotResult); the
// poller answers the resulting inline_query with the registered payload.
// Call CancelInline(token) if the MTProto send fails.
func (s *Service) PrepareInline(accountID string, chatID int64, text string, rows [][]Button) (string, error) {
	if s.Token() == "" {
		return "", errors.New("helper_bot_token is not configured")
	}
	if err := ValidateButtons(rows); err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		text = "請選擇："
	}
	batch, keyboard, cleanup, err := s.buildKeyboard(accountID, chatID, rows)
	if err != nil {
		return "", err
	}
	token := InlineQueryPrefix + newID() + newID()
	title := strings.TrimSpace(text)
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60]) + "…"
	}
	now := time.Now()
	s.pendMu.Lock()
	if s.pending == nil {
		s.pending = map[string]*pendingInline{}
	}
	for k, p := range s.pending {
		if now.After(p.Expires) {
			delete(s.pending, k)
		}
	}
	s.pending[token] = &pendingInline{
		Text: text, Keyboard: keyboard, ResultID: newID(), Title: title,
		AccountID: accountID, Batch: batch, Cleanup: cleanup, Expires: now.Add(PendingTTL),
	}
	s.pendMu.Unlock()
	return token, nil
}

// CancelInline drops a pending payload and its callback rows.
func (s *Service) CancelInline(token string) {
	s.pendMu.Lock()
	p := s.pending[token]
	delete(s.pending, token)
	s.pendMu.Unlock()
	if p != nil && p.Cleanup != nil {
		p.Cleanup()
	}
}

func (s *Service) lookupPending(query string) *pendingInline {
	q := strings.TrimSpace(query)
	s.pendMu.Lock()
	defer s.pendMu.Unlock()
	p, ok := s.pending[q]
	if !ok {
		return nil
	}
	if time.Now().After(p.Expires) {
		delete(s.pending, q)
		return nil
	}
	return p
}

type inlineQuery struct {
	ID    string `json:"id"`
	From  tgUser `json:"from"`
	Query string `json:"query"`
}

// handleInlineQuery answers an inline query with the prepared payload.
// Unknown, expired or foreign queries get an empty result list.
func (s *Service) handleInlineQuery(ctx context.Context, token string, iq *inlineQuery) {
	results := []any{}
	if strings.HasPrefix(strings.TrimSpace(iq.Query), InlineQueryPrefix) {
		if p := s.lookupPending(iq.Query); p != nil && s.senderAllowed(p.AccountID, iq.From.ID) {
			results = append(results, map[string]any{
				"type":                  "article",
				"id":                    p.ResultID,
				"title":                 p.Title,
				"input_message_content": map[string]any{"message_text": p.Text},
				"reply_markup":          map[string]any{"inline_keyboard": p.Keyboard},
			})
		}
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.call(actx, token, "answerInlineQuery", map[string]any{
		"inline_query_id": iq.ID,
		"results":         results,
		"cache_time":      0,
		"is_personal":     true,
	}, nil); err != nil {
		s.log("warn", "", 0, "answerInlineQuery: "+err.Error())
	}
}

// senderAllowed reports whether fromID may receive the payload prepared for
// accountID: it must be that account's own Telegram user (inline queries
// come from the account that typed "@bot q:..."). Unknown ids are allowed.
func (s *Service) senderAllowed(accountID string, fromID int64) bool {
	if s.Store == nil || fromID == 0 {
		return true
	}
	var self int64
	if err := s.Store.DB().QueryRow(`SELECT tg_user_id FROM accounts WHERE id=?`, accountID).Scan(&self); err != nil {
		return true
	}
	return self == 0 || self == fromID
}

// EnsureUsername returns the helper bot username, asking getMe if the
// poller has not learned it yet.
func (s *Service) EnsureUsername(ctx context.Context) (string, error) {
	if u := s.BotUsername(); u != "" {
		return u, nil
	}
	token := s.Token()
	if token == "" {
		return "", errors.New("helper_bot_token is not configured")
	}
	var me tgUser
	if err := s.call(ctx, token, "getMe", map[string]any{}, &me); err != nil {
		return "", err
	}
	if me.Username == "" {
		return "", fmt.Errorf("helper bot has no username")
	}
	s.mu.Lock()
	if s.username == "" {
		s.username, s.botID = me.Username, me.ID
	}
	s.mu.Unlock()
	return me.Username, nil
}
