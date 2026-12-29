// Package inlinebot implements the Telegram Inline Button Helper Bot.
//
// MTProto user accounts cannot attach InlineKeyboardMarkup to their own
// messages, so inline buttons are sent by a separate Bot API bot whose
// token is configured in Settings (helper_bot_token, stored encrypted).
// Button presses arrive as Bot API callback_query updates (long-polled via
// getUpdates) and are routed back into the message pipeline.
package inlinebot

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// SettingKey is the encrypted settings key holding the helper bot token.
const SettingKey = "helper_bot_token_enc"

const callbackPrefix = "btn:"

// Button is one inline keyboard button. URL makes it a link button;
// otherwise pressing it sends Value (or Label when Value is empty) back
// into the conversation.
type Button struct {
	Label     string `json:"label"`
	Value     string `json:"value,omitempty"`
	URL       string `json:"url,omitempty"`
	WebAppURL string `json:"web_app_url,omitempty"`
}

// Service sends inline keyboards via the helper bot and polls its updates.
type Service struct {
	Store   *store.Store
	Secrets *secrets.Box
	// OnClick receives a button press as an incoming message.
	OnClick func(core.IncomingMessage)
	// BaseURL overrides the Bot API base (tests). Empty = https://api.telegram.org.
	BaseURL string
	// PollTimeout is the getUpdates long-poll timeout in seconds (default 25).
	PollTimeout int

	client *http.Client

	mu       sync.Mutex
	rootCtx  context.Context
	token    string
	cancel   context.CancelFunc
	done     chan struct{}
	username string
	botID    int64

	pendMu  sync.Mutex
	pending map[string]*pendingInline
}

func New(st *store.Store, sec *secrets.Box, onClick func(core.IncomingMessage)) *Service {
	return &Service{Store: st, Secrets: sec, OnClick: onClick,
		client: &http.Client{Timeout: 60 * time.Second}}
}

func (s *Service) log(level, accountID string, chatID int64, msg string) {
	if s.Store != nil {
		s.Store.LogChat(level, accountID, chatID, "inline helper bot: "+msg)
	}
}

// Token returns the configured helper bot token ("" if unset).
func (s *Service) Token() string {
	if s.Store == nil || s.Secrets == nil {
		return ""
	}
	enc := s.Store.GetSetting(SettingKey)
	if enc == "" {
		return ""
	}
	v, err := s.Secrets.DecryptString(enc)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

// Configured reports whether a helper bot token is saved.
func (s *Service) Configured() bool { return s.Token() != "" }

func (s *Service) base() string {
	if s.BaseURL != "" {
		return strings.TrimRight(s.BaseURL, "/")
	}
	return "https://api.telegram.org"
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

type apiError struct {
	method string
	code   int
	desc   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("telegram bot api %s: %d %s", e.method, e.code, e.desc)
}

// call posts a Bot API method. The token is never included in errors.
func (s *Service) call(ctx context.Context, token, method string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base()+"/bot"+token+"/"+method, bytes.NewReader(body))
		if err != nil {
			return errors.New("telegram bot api: bad request")
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.client.Do(req)
		if err != nil {
			// net/http errors embed the URL (which contains the token): strip it.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("telegram bot api %s: request failed", method)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		var ar apiResponse
		if err := json.Unmarshal(data, &ar); err != nil {
			return fmt.Errorf("telegram bot api %s: bad response (http %d)", method, resp.StatusCode)
		}
		if !ar.OK {
			if ar.ErrorCode == 429 && ar.Parameters.RetryAfter > 0 && ar.Parameters.RetryAfter <= 30 && attempt < 2 {
				t := time.NewTimer(time.Duration(ar.Parameters.RetryAfter) * time.Second)
				select {
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				case <-t.C:
					continue
				}
			}
			return &apiError{method: method, code: ar.ErrorCode, desc: ar.Description}
		}
		if out != nil {
			return json.Unmarshal(ar.Result, out)
		}
		return nil
	}
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

type webAppInfo struct {
	URL string `json:"url"`
}

type inlineKeyboardButton struct {
	Text         string      `json:"text"`
	CallbackData string      `json:"callback_data,omitempty"`
	URL          string      `json:"url,omitempty"`
	WebApp       *webAppInfo `json:"web_app,omitempty"`
}

// ValidateButtons checks rows and returns a user-facing error.
func ValidateButtons(rows [][]Button) error {
	n := 0
	for _, row := range rows {
		for _, b := range row {
			n++
			if strings.TrimSpace(b.Label) == "" {
				return errors.New("every button needs a non-empty label")
			}
			if b.URL != "" && !strings.HasPrefix(b.URL, "http://") && !strings.HasPrefix(b.URL, "https://") && !strings.HasPrefix(b.URL, "tg://") {
				return fmt.Errorf("button %q: url must start with http://, https:// or tg://", b.Label)
			}
		}
	}
	if n == 0 {
		return errors.New("at least one button is required")
	}
	if n > 40 {
		return errors.New("too many buttons (max 40)")
	}
	return nil
}

// buildKeyboard stores callback mappings for rows and returns the keyboard.
// cleanup removes the stored rows (used when sending fails).
func (s *Service) buildKeyboard(accountID string, chatID int64, rows [][]Button) (string, [][]inlineKeyboardButton, func(), error) {
	batch := newID()
	var ids []string
	keyboard := make([][]inlineKeyboardButton, 0, len(rows))
	cleanup := func() {
		for _, id := range ids {
			_, _ = s.Store.DB().Exec(`DELETE FROM inline_button_callbacks WHERE id=?`, id)
		}
	}
	for _, row := range rows {
		kbRow := make([]inlineKeyboardButton, 0, len(row))
		for _, b := range row {
			label := strings.TrimSpace(b.Label)
			if b.WebAppURL != "" {
				kbRow = append(kbRow, inlineKeyboardButton{Text: label, WebApp: &webAppInfo{URL: b.WebAppURL}})
				continue
			}
			if b.URL != "" {
				kbRow = append(kbRow, inlineKeyboardButton{Text: label, URL: b.URL})
				continue
			}
			id := newID()
			value := strings.TrimSpace(b.Value)
			if value == "" {
				value = label
			}
			if _, err := s.Store.DB().Exec(`INSERT INTO inline_button_callbacks(id,account_id,chat_id,label,value,created_at,batch)
				VALUES(?,?,?,?,?,?,?)`, id, accountID, chatID, label, value, store.Now(), batch); err != nil {
				cleanup()
				return "", nil, nil, fmt.Errorf("store inline button: %w", err)
			}
			ids = append(ids, id)
			kbRow = append(kbRow, inlineKeyboardButton{Text: label, CallbackData: callbackPrefix + id})
		}
		keyboard = append(keyboard, kbRow)
	}
	return batch, keyboard, cleanup, nil
}

// SendButtons sends text with an inline keyboard to chatID via the helper
// bot and returns the Bot API message id.
func (s *Service) SendButtons(ctx context.Context, accountID string, chatID int64, text string, rows [][]Button) (int, error) {
	token := s.Token()
	if token == "" {
		return 0, errors.New("helper_bot_token is not configured")
	}
	if err := ValidateButtons(rows); err != nil {
		return 0, err
	}
	if strings.TrimSpace(text) == "" {
		text = "請選擇："
	}
	batch, keyboard, cleanup, err := s.buildKeyboard(accountID, chatID, rows)
	if err != nil {
		return 0, err
	}
	var sent struct {
		MessageID int `json:"message_id"`
	}
	err = s.call(ctx, token, "sendMessage", map[string]any{
		"chat_id":      chatID,
		"text":         text,
		"reply_markup": map[string]any{"inline_keyboard": keyboard},
	}, &sent)
	if err != nil {
		cleanup()
		return 0, err
	}
	_, _ = s.Store.DB().Exec(`UPDATE inline_button_callbacks SET message_id=? WHERE batch=?`, sent.MessageID, batch)
	// Opportunistic cleanup of week-old mappings.
	_, _ = s.Store.DB().Exec(`DELETE FROM inline_button_callbacks WHERE created_at < ?`,
		time.Now().UTC().Add(-7*24*time.Hour).Format(time.RFC3339))
	return sent.MessageID, nil
}

// --- polling ---

// Start begins watching the configured token. Safe to call once at boot.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.rootCtx = ctx
	s.mu.Unlock()
	s.Reload()
}

// Reload re-reads the token from settings and (re)starts or stops the
// poller if it changed. Called after Settings are saved.
func (s *Service) Reload() {
	token := s.Token()
	s.mu.Lock()
	if token == s.token {
		root := s.rootCtx
		s.mu.Unlock()
		if token != "" && root != nil && root.Err() == nil {
			go s.syncBrowserMenu(root, token)
		}
		return
	}
	oldCancel, oldDone := s.cancel, s.done
	s.cancel, s.done = nil, nil
	s.token = token
	s.username, s.botID = "", 0
	root := s.rootCtx
	s.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
		<-oldDone
	}
	if token == "" || root == nil || root.Err() != nil {
		if token == "" {
			s.log("info", "", 0, "disabled (no token configured)")
		}
		return
	}
	ctx, cancel := context.WithCancel(root)
	done := make(chan struct{})
	s.mu.Lock()
	s.cancel, s.done = cancel, done
	s.mu.Unlock()
	go s.pollLoop(ctx, done, token)
}

// Running reports whether the poller is active.
func (s *Service) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancel != nil
}

// BotUsername returns the helper bot's @username learned from getMe ("" if unknown).
func (s *Service) BotUsername() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.username
}

type tgUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type tgChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"` // private | group | supergroup | channel
	Title string `json:"title"`
}

type update struct {
	UpdateID      int64 `json:"update_id"`
	CallbackQuery *struct {
		ID      string `json:"id"`
		From    tgUser `json:"from"`
		Message *struct {
			MessageID int    `json:"message_id"`
			Chat      tgChat `json:"chat"`
		} `json:"message"`
		InlineMessageID string `json:"inline_message_id"`
		Data            string `json:"data"`
	} `json:"callback_query"`
	InlineQuery *inlineQuery `json:"inline_query"`
	Message     *tgMessage   `json:"message"`
}

type tgMessage struct {
	MessageID int    `json:"message_id"`
	From      tgUser `json:"from"`
	Chat      tgChat `json:"chat"`
	Text      string `json:"text"`
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Service) pollLoop(ctx context.Context, done chan struct{}, token string) {
	defer close(done)
	// Verify token and learn bot identity.
	for {
		var me tgUser
		err := s.call(ctx, token, "getMe", map[string]any{}, &me)
		if err == nil {
			s.mu.Lock()
			s.username, s.botID = me.Username, me.ID
			s.mu.Unlock()
			s.log("info", "", 0, "connected as @"+me.Username)
			s.syncBrowserMenu(ctx, token)
			break
		}
		if ctx.Err() != nil {
			return
		}
		s.log("warn", "", 0, "getMe failed: "+err.Error())
		var ae *apiError
		if errors.As(err, &ae) && (ae.code == 401 || ae.code == 404) {
			return // bad token: wait for a settings change
		}
		if !sleepCtx(ctx, 10*time.Second) {
			return
		}
	}
	timeout := s.PollTimeout
	if timeout <= 0 {
		timeout = 25
	}
	var offset int64
	for ctx.Err() == nil {
		var updates []update
		err := s.call(ctx, token, "getUpdates", map[string]any{
			"offset": offset, "timeout": timeout, "allowed_updates": []string{"callback_query", "inline_query", "message"},
		}, &updates)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log("warn", "", 0, "getUpdates failed: "+err.Error())
			var ae *apiError
			if errors.As(err, &ae) && ae.code == 401 {
				return
			}
			wait := 5 * time.Second
			if errors.As(err, &ae) && ae.code == 409 {
				wait = 30 * time.Second
			}
			if !sleepCtx(ctx, wait) {
				return
			}
			continue
		}
		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.CallbackQuery != nil {
				s.handleCallback(ctx, token, u)
			}
			if u.InlineQuery != nil {
				s.handleInlineQuery(ctx, token, u.InlineQuery)
			}
			if u.Message != nil {
				s.handleMessage(ctx, token, u.Message)
			}
		}
	}
}

func displayName(u tgUser) string {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	if name == "" {
		name = u.Username
	}
	return name
}

func (s *Service) answer(ctx context.Context, token, id, text string) {
	payload := map[string]any{"callback_query_id": id}
	if text != "" {
		payload["text"] = text
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.call(actx, token, "answerCallbackQuery", payload, nil); err != nil {
		s.log("warn", "", 0, "answerCallbackQuery: "+err.Error())
	}
}

func (s *Service) handleCallback(ctx context.Context, token string, u update) {
	cq := u.CallbackQuery
	if !strings.HasPrefix(cq.Data, callbackPrefix) {
		s.answer(ctx, token, cq.ID, "")
		return
	}
	id := strings.TrimPrefix(cq.Data, callbackPrefix)
	var (
		accountID, label, value, clickedAt, batch string
		chatID                                    int64
	)
	err := s.Store.DB().QueryRow(`SELECT account_id,chat_id,label,value,clicked_at,message_id,batch
		FROM inline_button_callbacks WHERE id=?`, id).Scan(&accountID, &chatID, &label, &value, &clickedAt, new(int), &batch)
	if err == sql.ErrNoRows {
		s.answer(ctx, token, cq.ID, "這個按鈕已失效")
		return
	}
	if err != nil {
		s.answer(ctx, token, cq.ID, "")
		s.log("warn", "", 0, "lookup callback: "+err.Error())
		return
	}
	if cq.Message != nil && cq.Message.Chat.ID != 0 && cq.Message.Chat.ID != chatID {
		s.answer(ctx, token, cq.ID, "")
		return
	}
	// Double-click protection: only the first press of any button in the
	// same keyboard wins (atomic claim on the whole batch).
	now := store.Now()
	res, err := s.Store.DB().Exec(`UPDATE inline_button_callbacks SET clicked_by=?, clicked_at=?
		WHERE batch=? AND NOT EXISTS (SELECT 1 FROM inline_button_callbacks WHERE batch=? AND clicked_at<>'')`,
		cq.From.ID, now, batch, batch)
	claimed := false
	if err == nil {
		n, _ := res.RowsAffected()
		claimed = n > 0
	}
	if !claimed {
		s.answer(ctx, token, cq.ID, "已經選擇過了")
		return
	}
	s.answer(ctx, token, cq.ID, "已選擇："+label)

	if cq.InlineMessageID != "" || cq.Message != nil {
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		edit := map[string]any{"reply_markup": map[string]any{"inline_keyboard": [][]inlineKeyboardButton{}}}
		if cq.InlineMessageID != "" {
			// Inline-mode messages have no chat/message id.
			edit["inline_message_id"] = cq.InlineMessageID
		} else {
			edit["chat_id"] = chatID
			edit["message_id"] = cq.Message.MessageID
		}
		// Remove buttons and append the choice so it cannot be pressed twice.
		if err := s.call(ectx, token, "editMessageReplyMarkup", edit, nil); err != nil {
			s.log("warn", accountID, chatID, "editMessageReplyMarkup: "+err.Error())
		}
		cancel()
	}

	if s.OnClick == nil {
		return
	}
	chatType := "private"
	title := ""
	if cq.Message != nil {
		chatType = cq.Message.Chat.Type
		title = cq.Message.Chat.Title
	} else if chatID < 0 {
		chatType = "group"
	}
	if value == "" {
		value = label
	}
	s.OnClick(core.IncomingMessage{
		AccountID:        accountID,
		ChatID:           chatID,
		ChatType:         chatType,
		ChatTitle:        title,
		SenderID:         cq.From.ID,
		SenderName:       displayName(cq.From),
		SenderUsername:   cq.From.Username,
		Text:             "[按鈕選擇] " + value,
		IsButtonCallback: true,
		At:               time.Now(),
	})
}

func (s *Service) browserMiniAppURL() string {
	if s.Store == nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(s.Store.GetSetting("public_base_url")), "/")
	if !strings.HasPrefix(strings.ToLower(base), "https://") {
		return ""
	}
	return base + "/miniapp/browser"
}

func (s *Service) isOperator(userID int64) bool {
	if s.Store == nil || userID == 0 {
		return false
	}
	var dummy int
	err := s.Store.DB().QueryRow(`SELECT 1 FROM accounts WHERE operator_user_id=? LIMIT 1`, userID).Scan(&dummy)
	return err == nil
}

func (s *Service) operatorIDs() []int64 {
	if s.Store == nil {
		return nil
	}
	rows, err := s.Store.DB().Query(`SELECT DISTINCT operator_user_id FROM accounts WHERE enabled=1 AND operator_user_id<>0`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil && id != 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// syncBrowserMenu registers /browser via setMyCommands and sets a WebApp menu
// button for each operator private chat when public_base_url is HTTPS.
func (s *Service) syncBrowserMenu(ctx context.Context, token string) {
	mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.call(mctx, token, "setMyCommands", map[string]any{
		"commands": []map[string]string{
			{"command": "browser", "description": "開啟機器人遠端瀏覽器"},
		},
	}, nil); err != nil {
		s.log("warn", "", 0, "setMyCommands: "+err.Error())
	}
	appURL := s.browserMiniAppURL()
	if appURL == "" {
		return
	}
	for _, opID := range s.operatorIDs() {
		if err := s.call(mctx, token, "setChatMenuButton", map[string]any{
			"chat_id": opID,
			"menu_button": map[string]any{
				"type":    "web_app",
				"text":    "瀏覽器",
				"web_app": map[string]string{"url": appURL},
			},
		}, nil); err != nil {
			s.log("warn", "", opID, "setChatMenuButton: "+err.Error())
		}
	}
}

func (s *Service) handleMessage(ctx context.Context, token string, msg *tgMessage) {
	if msg == nil || msg.Chat.Type != "private" {
		return
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return
	}
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	if idx := strings.IndexByte(cmd, '@'); idx > 0 {
		cmd = cmd[:idx]
	}
	isBrowserCmd := cmd == "/browser" || (cmd == "/start" && len(fields) > 1 && strings.EqualFold(fields[1], "browser"))
	if !isBrowserCmd {
		return
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if !s.isOperator(msg.From.ID) {
		_ = s.call(sctx, token, "sendMessage", map[string]any{
			"chat_id": msg.Chat.ID,
			"text":    "此功能僅限系統管理員使用。",
		}, nil)
		return
	}
	appURL := s.browserMiniAppURL()
	if appURL == "" {
		_ = s.call(sctx, token, "sendMessage", map[string]any{
			"chat_id": msg.Chat.ID,
			"text":    "尚未設定 HTTPS 的 Public Base URL，請先在後台設定後再試。",
		}, nil)
		return
	}
	keyboard := [][]inlineKeyboardButton{{
		{Text: "🌐 開啟機器人瀏覽器", WebApp: &webAppInfo{URL: appURL}},
	}}
	if err := s.call(sctx, token, "sendMessage", map[string]any{
		"chat_id":      msg.Chat.ID,
		"text":         "點下方按鈕直接在 Telegram 內檢視並操作機器人的持久化瀏覽器：",
		"reply_markup": map[string]any{"inline_keyboard": keyboard},
	}, nil); err != nil {
		s.log("warn", "", msg.Chat.ID, "sendMessage /browser: "+err.Error())
	}
}
