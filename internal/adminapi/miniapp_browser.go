package adminapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"tgagent/internal/tools"
)

//go:embed miniapp_browser.html
var miniappBrowserHTML []byte

const browserTicketTTL = 60 * time.Second

// RemoteBrowserController is implemented by *tools.RemoteBrowser (and mocked in tests).
type RemoteBrowserController interface {
	StartSession(ctx context.Context, onFrame func(tools.RemoteFrame)) (tools.RemoteState, error)
	CurrentState(ctx context.Context) (tools.RemoteState, error)
	Click(ctx context.Context, x, y float64, button string, clickCount int) error
	Scroll(ctx context.Context, x, y, deltaX, deltaY float64) error
	TypeText(ctx context.Context, text string) error
	KeyPress(ctx context.Context, key string) error
	Navigate(ctx context.Context, rawURL string) (tools.RemoteState, error)
	Back(ctx context.Context) (tools.RemoteState, error)
	Forward(ctx context.Context) (tools.RemoteState, error)
	Reload(ctx context.Context) (tools.RemoteState, error)
	SetMode(ctx context.Context, mode string, width, height int, dpr float64, reload bool) (tools.RemoteState, error)
}

type browserTicket struct {
	AccountID      string
	OperatorUserID int64
	ExpiresAt      time.Time
}

func (s *Server) browserNow() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) issueBrowserTicket(accountID string, operatorID int64) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	now := s.browserNow()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.browserTickets == nil {
		s.browserTickets = make(map[string]browserTicket)
	}
	for k, v := range s.browserTickets {
		if now.After(v.ExpiresAt) {
			delete(s.browserTickets, k)
		}
	}
	s.browserTickets[tok] = browserTicket{
		AccountID:      accountID,
		OperatorUserID: operatorID,
		ExpiresAt:      now.Add(browserTicketTTL),
	}
	return tok, nil
}

func (s *Server) consumeBrowserTicket(tok string) (browserTicket, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return browserTicket{}, false
	}
	now := s.browserNow()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.browserTickets == nil {
		return browserTicket{}, false
	}
	for k, v := range s.browserTickets {
		if now.After(v.ExpiresAt) {
			delete(s.browserTickets, k)
		}
	}
	bt, ok := s.browserTickets[tok]
	if !ok {
		return browserTicket{}, false
	}
	delete(s.browserTickets, tok)
	if now.After(bt.ExpiresAt) {
		return browserTicket{}, false
	}
	return bt, true
}

func (s *Server) miniappBrowserPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(miniappBrowserHTML)
}

func (s *Server) helperBotToken() string {
	if s.Store == nil || s.Secrets == nil {
		return ""
	}
	enc := s.Store.GetSetting("helper_bot_token_enc")
	if enc == "" {
		return ""
	}
	tok, err := s.Secrets.DecryptString(enc)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tok)
}

// resolveOperatorAccount verifies that userID is the configured operator_user_id
// for the requested account (or any enabled account when accountID is empty).
func (s *Server) resolveOperatorAccount(accountID string, userID int64) (string, bool) {
	if s.Store == nil || userID == 0 {
		return "", false
	}
	accountID = strings.TrimSpace(accountID)
	if accountID != "" {
		var opID int64
		err := s.Store.DB().QueryRow(`SELECT COALESCE(operator_user_id, 0) FROM accounts WHERE id=?`, accountID).Scan(&opID)
		if err != nil || opID == 0 || opID != userID {
			return "", false
		}
		return accountID, true
	}
	var foundID string
	err := s.Store.DB().QueryRow(`SELECT id FROM accounts WHERE operator_user_id=? ORDER BY enabled DESC, created_at ASC LIMIT 1`, userID).Scan(&foundID)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false
		}
		return "", false
	}
	return foundID, true
}

func (s *Server) miniappBrowserSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.RemoteBrowser == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "remote browser unavailable"})
		return
	}
	var in struct {
		InitData  string `json:"init_data"`
		InitDataC string `json:"initData"`
		AccountID string `json:"account_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	initData := strings.TrimSpace(in.InitData)
	if initData == "" {
		initData = strings.TrimSpace(in.InitDataC)
	}
	if initData == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "missing Telegram initData"})
		return
	}
	botToken := s.helperBotToken()
	user, err := VerifyTelegramInitData(initData, botToken, s.browserNow(), time.Hour)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Telegram 身分驗證失敗: " + err.Error()})
		return
	}
	acctID, ok := s.resolveOperatorAccount(in.AccountID, user.ID)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "此遠端瀏覽器僅限系統管理員開啟"})
		return
	}
	ticket, err := s.issueBrowserTicket(acctID, user.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket":     ticket,
		"account_id": acctID,
		"expires_in": int(browserTicketTTL.Seconds()),
	})
}

var browserWSUpgrader = websocket.Upgrader{
	ReadBufferSize:  16 << 10,
	WriteBufferSize: 128 << 10,
	// Authentication is enforced via the one-time operator ticket before Upgrade.
	CheckOrigin: func(r *http.Request) bool { return true },
}

type browserWSCommand struct {
	Type       string  `json:"type"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	DeltaX     float64 `json:"delta_x"`
	DeltaY     float64 `json:"delta_y"`
	Button     string  `json:"button"`
	ClickCount int     `json:"click_count"`
	Text       string  `json:"text"`
	Key        string  `json:"key"`
	URL        string  `json:"url"`
	Mode       string  `json:"mode"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	DPR        float64 `json:"dpr"`
	Reload     bool    `json:"reload"`
	Value      *string `json:"value"`
	FieldKey   string  `json:"field_key"`
}

func (s *Server) miniappBrowserWS(w http.ResponseWriter, r *http.Request) {
	if s.RemoteBrowser == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "remote browser unavailable"})
		return
	}
	bt, ok := s.consumeBrowserTicket(r.URL.Query().Get("ticket"))
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid or expired session ticket"})
		return
	}
	conn, err := browserWSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	if s.Store != nil {
		s.Store.Log("info", "remote browser session opened account="+bt.AccountID)
		defer s.Store.Log("info", "remote browser session closed account="+bt.AccountID)
	}

	var writeMu sync.Mutex
	sendJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return conn.WriteJSON(v)
	}

	sessCtx, sessCancel := context.WithCancel(r.Context())
	defer sessCancel()

	inputs := newInputsPusher(sessCtx, s.RemoteBrowser, sendJSON)

	conn.SetReadLimit(64 << 10)
	_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		return nil
	})

	state, err := s.RemoteBrowser.StartSession(sessCtx, func(frame tools.RemoteFrame) {
		if err := sendJSON(map[string]any{
			"type":            "frame",
			"data":            frame.Data,
			"width":           frame.Width,
			"height":          frame.Height,
			"url":             frame.URL,
			"title":           frame.Title,
			"mode":            frame.Mode,
			"viewport_width":  frame.Width,
			"viewport_height": frame.Height,
			"gen":             frame.Gen,
		}); err != nil {
			sessCancel()
			return
		}
		// Piggyback an input-field scan on frame updates (throttled, and only
		// sent when the field list actually changed).
		inputs.schedule(false)
	})
	if err != nil {
		_ = sendJSON(map[string]any{"type": "error", "error": "啟動瀏覽器串流失敗: " + err.Error()})
		return
	}
	_ = sendJSON(browserStateMsg("state", state))
	inputs.schedule(true)

	// Keepalive pings for mobile networks and reverse proxies.
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
				err := conn.WriteMessage(websocket.PingMessage, nil)
				writeMu.Unlock()
				if err != nil {
					sessCancel()
					return
				}
			}
		}
	}()

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		var cmd browserWSCommand
		if err := json.Unmarshal(raw, &cmd); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": "invalid command JSON"})
			continue
		}
		s.handleBrowserWSCommand(sessCtx, cmd, sendJSON, inputs)
	}
}

func (s *Server) handleBrowserWSCommand(ctx context.Context, cmd browserWSCommand, sendJSON func(any) error, inputs *inputsPusher) {
	switch strings.ToLower(strings.TrimSpace(cmd.Type)) {
	case "ping":
		_ = sendJSON(map[string]any{"type": "pong"})
	case "click":
		if err := s.RemoteBrowser.Click(ctx, cmd.X, cmd.Y, cmd.Button, cmd.ClickCount); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		s.sendInputState(ctx, sendJSON)
		inputs.later(150*time.Millisecond, true)
	case "input_state":
		// Client asks for the current focus state (e.g. after Tab / Enter).
		s.sendInputState(ctx, sendJSON)
	case "scroll":
		if err := s.RemoteBrowser.Scroll(ctx, cmd.X, cmd.Y, cmd.DeltaX, cmd.DeltaY); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
		}
		inputs.later(250*time.Millisecond, false)
	case "type":
		if err := s.RemoteBrowser.TypeText(ctx, cmd.Text); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
		}
		s.pushBrowserSnapshot(ctx)
	case "key":
		if err := s.RemoteBrowser.KeyPress(ctx, cmd.Key); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		s.pushBrowserSnapshot(ctx)
		switch strings.ToLower(strings.TrimSpace(cmd.Key)) {
		case "tab", "enter", "escape", "esc":
			// Focus may have moved to another field (or left it).
			s.sendInputState(ctx, sendJSON)
		}
	case "navigate":
		st, err := s.RemoteBrowser.Navigate(ctx, cmd.URL)
		if err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		_ = sendJSON(browserStateMsg("state", st))
		inputs.later(300*time.Millisecond, true)
	case "back":
		st, err := s.RemoteBrowser.Back(ctx)
		if err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		_ = sendJSON(browserStateMsg("state", st))
		inputs.later(300*time.Millisecond, true)
	case "forward":
		st, err := s.RemoteBrowser.Forward(ctx)
		if err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		_ = sendJSON(browserStateMsg("state", st))
		inputs.later(300*time.Millisecond, true)
	case "reload":
		st, err := s.RemoteBrowser.Reload(ctx)
		if err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		_ = sendJSON(browserStateMsg("state", st))
		inputs.later(300*time.Millisecond, true)
	case "set_mode", "set_viewport":
		st, err := s.RemoteBrowser.SetMode(ctx, cmd.Mode, cmd.Width, cmd.Height, cmd.DPR, cmd.Reload)
		if err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			return
		}
		_ = sendJSON(browserStateMsg("meta", st))
		inputs.later(200*time.Millisecond, true)
		inputs.later(1200*time.Millisecond, false)
	case "overlay_focus":
		if f, ok := s.RemoteBrowser.(remoteOverlayController); ok {
			if err := f.FocusInputAt(ctx, cmd.X, cmd.Y, cmd.FieldKey); err != nil {
				_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
			}
		}
		s.pushBrowserSnapshot(ctx)
		inputs.later(200*time.Millisecond, false)
	case "set_input_value", "sync_input":
		f, ok := s.RemoteBrowser.(remoteOverlayController)
		if !ok {
			_ = sendJSON(map[string]any{"type": "error", "error": "overlay input sync unavailable"})
			return
		}
		val := ""
		if cmd.Value != nil {
			val = *cmd.Value
		} else {
			val = cmd.Text
		}
		if err := f.SyncInputValue(ctx, cmd.X, cmd.Y, val, cmd.FieldKey); err != nil {
			_ = sendJSON(map[string]any{"type": "error", "error": err.Error()})
		}
		s.pushBrowserSnapshot(ctx)
		inputs.later(200*time.Millisecond, false)
	case "list_inputs":
		inputs.later(0, true)
	default:
		_ = sendJSON(map[string]any{"type": "error", "error": "unknown command: " + cmd.Type})
	}
}

// browserStateMsg builds a state/meta message that always carries the live CSS
// viewport so the Mini App maps touch coordinates against the real viewport.
func browserStateMsg(kind string, st tools.RemoteState) map[string]any {
	mode := st.Mode
	if mode == "" {
		mode = tools.RemoteModeDesktop
	}
	vw, vh := st.ViewportWidth, st.ViewportHeight
	if vw <= 0 {
		vw = st.Width
	}
	if vh <= 0 {
		vh = st.Height
	}
	return map[string]any{
		"type":            kind,
		"url":             st.URL,
		"title":           st.Title,
		"width":           st.Width,
		"height":          st.Height,
		"mode":            mode,
		"viewport_width":  vw,
		"viewport_height": vh,
		"dpr":             st.DPR,
	}
}

// remoteInputStateReader is implemented by *tools.RemoteBrowser. It is optional
// so existing RemoteBrowserController implementations keep working.
type remoteInputStateReader interface {
	ActiveInputState(ctx context.Context) (tools.RemoteInputState, error)
}

// sendInputState pushes {type:"input_state", editable, input_type, placeholder}
// so the Mini App can raise the native keyboard when an editable field has focus.
func (s *Server) sendInputState(ctx context.Context, sendJSON func(any) error) {
	reader, ok := s.RemoteBrowser.(remoteInputStateReader)
	if !ok {
		return
	}
	st, err := reader.ActiveInputState(ctx)
	if err != nil {
		return
	}
	_ = sendJSON(map[string]any{
		"type":        "input_state",
		"editable":    st.Editable,
		"input_type":  st.InputType,
		"placeholder": st.Placeholder,
		"x":           st.X,
		"y":           st.Y,
		"w":           st.W,
		"h":           st.H,
	})
}

// remoteInputLister is implemented by *tools.RemoteBrowser.
type remoteInputLister interface {
	ListVisibleInputs(ctx context.Context) (tools.RemoteInputList, error)
}

// remoteOverlayController is implemented by *tools.RemoteBrowser.
type remoteOverlayController interface {
	FocusInputAt(ctx context.Context, x, y float64, key string) error
	SyncInputValue(ctx context.Context, x, y float64, value string, key string) error
}

// inputsPusher scans visible editable fields and pushes {type:"inputs"} to the
// Mini App, suppressing sends when the serialized list has not changed.
type inputsPusher struct {
	ctx      context.Context
	ctl      any
	sendJSON func(any) error

	mu       sync.Mutex
	last     string
	lastScan time.Time
	running  bool
	pending  bool
	force    bool
}

func newInputsPusher(ctx context.Context, ctl any, sendJSON func(any) error) *inputsPusher {
	return &inputsPusher{ctx: ctx, ctl: ctl, sendJSON: sendJSON}
}

const inputsScanMinInterval = 300 * time.Millisecond

// schedule requests a scan soon; force sends the list even if unchanged.
func (p *inputsPusher) schedule(force bool) {
	if p == nil {
		return
	}
	if _, ok := p.ctl.(remoteInputLister); !ok {
		return
	}
	p.mu.Lock()
	if force {
		p.force = true
	}
	if p.running {
		p.pending = true
		p.mu.Unlock()
		return
	}
	p.running = true
	wait := inputsScanMinInterval - time.Since(p.lastScan)
	p.mu.Unlock()
	go func() {
		if wait > 0 {
			t := time.NewTimer(wait)
			defer t.Stop()
			select {
			case <-p.ctx.Done():
				return
			case <-t.C:
			}
		}
		for {
			p.mu.Lock()
			force := p.force
			p.force = false
			p.pending = false
			p.lastScan = time.Now()
			p.mu.Unlock()

			p.scan(force)

			p.mu.Lock()
			if !p.pending || p.ctx.Err() != nil {
				p.running = false
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(inputsScanMinInterval):
			}
		}
	}()
}

// later schedules a scan after d.
func (p *inputsPusher) later(d time.Duration, force bool) {
	if p == nil {
		return
	}
	if d <= 0 {
		p.schedule(force)
		return
	}
	go func() {
		select {
		case <-p.ctx.Done():
		case <-time.After(d):
			p.schedule(force)
		}
	}()
}

func (p *inputsPusher) scan(force bool) {
	lister, ok := p.ctl.(remoteInputLister)
	if !ok || p.ctx.Err() != nil {
		return
	}
	list, err := lister.ListVisibleInputs(p.ctx)
	if err != nil {
		return
	}
	if list.Items == nil {
		list.Items = []tools.RemoteInputField{}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return
	}
	p.mu.Lock()
	unchanged := string(b) == p.last
	p.last = string(b)
	p.mu.Unlock()
	if unchanged && !force {
		return
	}
	_ = p.sendJSON(map[string]any{
		"type":       "inputs",
		"viewport_w": list.ViewportW,
		"viewport_h": list.ViewportH,
		"items":      list.Items,
	})
}

// remoteSnapshotPusher is implemented by *tools.RemoteBrowser.
type remoteSnapshotPusher interface {
	PushSnapshot(ctx context.Context)
}

func (s *Server) pushBrowserSnapshot(ctx context.Context) {
	if p, ok := s.RemoteBrowser.(remoteSnapshotPusher); ok {
		p.PushSnapshot(ctx)
	}
}
