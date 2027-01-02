package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

type fakeModeCall struct {
	Mode   string
	Width  int
	Height int
	DPR    float64
	Reload bool
}

type fakeRemoteBrowser struct {
	modes     []fakeModeCall
	mu        sync.Mutex
	state     tools.RemoteState
	clicks    [][2]float64
	scrolls   [][2]float64
	typed     []string
	keys      []string
	navigated []string
	backs     int
	forwards  int
	reloads   int
}

func (f *fakeRemoteBrowser) StartSession(ctx context.Context, onFrame func(tools.RemoteFrame)) (tools.RemoteState, error) {
	f.mu.Lock()
	st := f.state
	f.mu.Unlock()
	if onFrame != nil {
		onFrame(tools.RemoteFrame{Data: "ZmFrZWpwZWc=", Width: st.Width, Height: st.Height, URL: st.URL, Title: st.Title})
	}
	return st, nil
}

func (f *fakeRemoteBrowser) CurrentState(ctx context.Context) (tools.RemoteState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *fakeRemoteBrowser) Click(ctx context.Context, x, y float64, button string, clickCount int) error {
	f.mu.Lock()
	f.clicks = append(f.clicks, [2]float64{x, y})
	f.mu.Unlock()
	return nil
}

func (f *fakeRemoteBrowser) Scroll(ctx context.Context, x, y, deltaX, deltaY float64) error {
	f.mu.Lock()
	f.scrolls = append(f.scrolls, [2]float64{deltaX, deltaY})
	f.mu.Unlock()
	return nil
}

func (f *fakeRemoteBrowser) TypeText(ctx context.Context, text string) error {
	f.mu.Lock()
	f.typed = append(f.typed, text)
	f.mu.Unlock()
	return nil
}

func (f *fakeRemoteBrowser) KeyPress(ctx context.Context, key string) error {
	f.mu.Lock()
	f.keys = append(f.keys, key)
	f.mu.Unlock()
	return nil
}

func (f *fakeRemoteBrowser) Navigate(ctx context.Context, rawURL string) (tools.RemoteState, error) {
	u, err := tools.ValidateRemoteURL(rawURL)
	if err != nil {
		return tools.RemoteState{}, err
	}
	f.mu.Lock()
	f.navigated = append(f.navigated, u)
	f.state.URL = u
	f.state.Title = "Navigated"
	st := f.state
	f.mu.Unlock()
	return st, nil
}

func (f *fakeRemoteBrowser) Back(ctx context.Context) (tools.RemoteState, error) {
	f.mu.Lock()
	f.backs++
	st := f.state
	f.mu.Unlock()
	return st, nil
}

func (f *fakeRemoteBrowser) Forward(ctx context.Context) (tools.RemoteState, error) {
	f.mu.Lock()
	f.forwards++
	st := f.state
	f.mu.Unlock()
	return st, nil
}

func (f *fakeRemoteBrowser) Reload(ctx context.Context) (tools.RemoteState, error) {
	f.mu.Lock()
	f.reloads++
	st := f.state
	f.mu.Unlock()
	return st, nil
}

func newBrowserTestServer(t *testing.T, botToken string, operatorID int64) (*Server, *fakeRemoteBrowser, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sec, err := secrets.NewBox([]byte(strings.Repeat("b", 32)))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := sec.EncryptString(botToken)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetSetting("helper_bot_token_enc", enc)
	_, err = st.DB().Exec(`INSERT INTO accounts(id,name,operator_user_id,enabled,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
		"acct-1", "Test Bot", operatorID, 1, store.Now(), store.Now())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1760000000, 0)
	fake := &fakeRemoteBrowser{state: tools.RemoteState{URL: "https://example.com", Title: "Example", Width: 1280, Height: 800}}
	srv := &Server{
		Store:         st,
		Secrets:       sec,
		DataDir:       dir,
		RemoteBrowser: fake,
		Now:           func() time.Time { return now },
	}
	return srv, fake, &now
}

func TestMiniAppBrowserAuthAndTickets(t *testing.T) {
	const botToken = "777:BROWSER-TEST-TOKEN"
	const operatorID int64 = 7818297399
	srv, _, now := newBrowserTestServer(t, botToken, operatorID)
	h := srv.Handler()

	// 1. GET /miniapp/browser serves HTML
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/miniapp/browser", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /miniapp/browser = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "telegram-web-app.js") || !strings.Contains(rec.Body.String(), "/miniapp/browser/session") {
		t.Fatalf("unexpected miniapp browser HTML")
	}

	postSession := func(body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/miniapp/browser/session", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// 2. Missing initData -> 401
	if w := postSession(map[string]any{}); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing initData = %d, want 401", w.Code)
	}

	// 3. Invalid signature -> 401
	badInit := buildSignedInitData("777:WRONG-TOKEN", operatorID, *now)
	if w := postSession(map[string]any{"init_data": badInit}); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", w.Code)
	}

	// 4. Expired initData (>1h) -> 401
	expInit := buildSignedInitData(botToken, operatorID, now.Add(-2*time.Hour))
	if w := postSession(map[string]any{"init_data": expInit}); w.Code != http.StatusUnauthorized {
		t.Fatalf("expired initData = %d, want 401", w.Code)
	}

	// 5. Valid initData for non-operator -> 403
	otherInit := buildSignedInitData(botToken, 999999999, *now)
	if w := postSession(map[string]any{"init_data": otherInit}); w.Code != http.StatusForbidden {
		t.Fatalf("non-operator = %d, want 403 (body=%s)", w.Code, w.Body.String())
	}

	// 6. Valid initData for operator -> 200 with ticket
	opInit := buildSignedInitData(botToken, operatorID, *now)
	w := postSession(map[string]any{"init_data": opInit})
	if w.Code != http.StatusOK {
		t.Fatalf("operator session = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	var resp struct {
		Ticket    string `json:"ticket"`
		AccountID string `json:"account_id"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Ticket == "" || resp.AccountID != "acct-1" || resp.ExpiresIn != 60 {
		t.Fatalf("unexpected session response: %+v", resp)
	}

	// 7. Expired ticket -> 401 on WS endpoint
	*now = now.Add(61 * time.Second)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/miniapp/browser/ws?ticket="+resp.Ticket, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired ticket ws = %d, want 401", rec.Code)
	}
}

func TestMiniAppBrowserWebSocketCommandsAndOneTimeTicket(t *testing.T) {
	const botToken = "777:WS-TEST-TOKEN"
	const operatorID int64 = 7818297399
	srv, fake, now := newBrowserTestServer(t, botToken, operatorID)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Issue ticket via POST /miniapp/browser/session
	opInit := buildSignedInitData(botToken, operatorID, *now)
	body, _ := json.Marshal(map[string]any{"init_data": opInit})
	res, err := http.Post(ts.URL+"/miniapp/browser/session", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(res.Body).Decode(&sess)
	res.Body.Close()
	if sess.Ticket == "" {
		t.Fatal("empty ticket")
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/miniapp/browser/ws?ticket=" + sess.Ticket
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()

	// Ticket cannot be reused while or after connected
	_, badResp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		t.Fatal("expected reused ticket to fail")
	}
	if badResp == nil || badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused ticket status = %v, want 401", badResp)
	}

	// Read initial frame and state
	readMsg := func() map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var m map[string]any
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatalf("read ws json: %v", err)
		}
		return m
	}
	m1 := readMsg()
	m2 := readMsg()
	seenFrame := m1["type"] == "frame" || m2["type"] == "frame"
	seenState := m1["type"] == "state" || m2["type"] == "state"
	if !seenFrame || !seenState {
		t.Fatalf("expected initial frame and state, got %v and %v", m1["type"], m2["type"])
	}

	// Send ping -> pong
	_ = conn.WriteJSON(map[string]any{"type": "ping"})
	if pong := readMsg(); pong["type"] != "pong" {
		t.Fatalf("ping reply = %v, want pong", pong)
	}

	// Send click, scroll, type, key, back, forward, reload
	_ = conn.WriteJSON(map[string]any{"type": "click", "x": 320, "y": 240})
	_ = conn.WriteJSON(map[string]any{"type": "scroll", "x": 100, "y": 100, "delta_x": 0, "delta_y": 180})
	_ = conn.WriteJSON(map[string]any{"type": "type", "text": "hello123"})
	_ = conn.WriteJSON(map[string]any{"type": "key", "key": "Enter"})
	_ = conn.WriteJSON(map[string]any{"type": "navigate", "url": "file:///etc/passwd"})
	errMsg := readMsg()
	if errMsg["type"] != "error" {
		t.Fatalf("blocked file:// navigate = %v, want error", errMsg)
	}
	_ = conn.WriteJSON(map[string]any{"type": "navigate", "url": "example.org/app"})
	navState := readMsg()
	if navState["type"] != "state" || navState["url"] != "https://example.org/app" {
		t.Fatalf("navigate state = %v", navState)
	}
	_ = conn.WriteJSON(map[string]any{"type": "back"})
	_ = readMsg()
	_ = conn.WriteJSON(map[string]any{"type": "reload"})
	_ = readMsg()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.clicks) != 1 || fake.clicks[0] != [2]float64{320, 240} {
		t.Fatalf("clicks = %v", fake.clicks)
	}
	if len(fake.scrolls) != 1 || fake.scrolls[0] != [2]float64{0, 180} {
		t.Fatalf("scrolls = %v", fake.scrolls)
	}
	if len(fake.typed) != 1 || fake.typed[0] != "hello123" {
		t.Fatalf("typed = %v", fake.typed)
	}
	if len(fake.keys) != 1 || fake.keys[0] != "Enter" {
		t.Fatalf("keys = %v", fake.keys)
	}
	if fake.backs != 1 || fake.reloads != 1 {
		t.Fatalf("backs=%d reloads=%d", fake.backs, fake.reloads)
	}
}

func (f *fakeRemoteBrowser) SetMode(ctx context.Context, mode string, width, height int, dpr float64, reload bool) (tools.RemoteState, error) {
	spec := tools.ClampRemoteMode(mode, width, height, dpr)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modes = append(f.modes, fakeModeCall{spec.Mode, spec.Width, spec.Height, spec.DPR, reload})
	f.state.Mode = spec.Mode
	f.state.Width, f.state.Height = spec.Width, spec.Height
	f.state.ViewportWidth, f.state.ViewportHeight = spec.Width, spec.Height
	f.state.DPR = spec.DPR
	return f.state, nil
}

func TestMiniAppBrowserSetModeAndSafariUI(t *testing.T) {
	const botToken = "777:MODE-TEST-TOKEN"
	const operatorID int64 = 7818297399
	srv, fake, now := newBrowserTestServer(t, botToken, operatorID)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/miniapp/browser", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`id="btnMode"`, `id="btnKeyboard"`, `id="btnForward"`, `id="btnBack"`,
		`id="drawer"`, `class="pill"`, `backdrop-filter: blur(20px)`, `safe-area-inset-bottom`,
		`type: "set_mode"`, `viewport_width`, `disableVerticalSwipes`, `tg.platform`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("miniapp browser HTML missing %q", want)
		}
	}
	if !strings.Contains(body, "nx * vw") || !strings.Contains(body, "const vw = overlayVP.w || viewportW;") {
		t.Errorf("coordinate mapping should use live viewportW")
	}

	ts := httptest.NewServer(h)
	defer ts.Close()
	opInit := buildSignedInitData(botToken, operatorID, *now)
	b, _ := json.Marshal(map[string]any{"init_data": opInit})
	res, err := http.Post(ts.URL+"/miniapp/browser/session", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var sess struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(res.Body).Decode(&sess)
	res.Body.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/miniapp/browser/ws?ticket="+sess.Ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	readMsg := func() map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var m map[string]any
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatalf("read ws json: %v", err)
		}
		return m
	}
	readMsg()
	readMsg()

	// Initial connect from a phone: mobile, no reload, oversized dpr clamped to 2.
	_ = conn.WriteJSON(map[string]any{"type": "set_mode", "mode": "mobile", "width": 393, "height": 690, "dpr": 3, "reload": false})
	m := readMsg()
	if m["type"] != "meta" || m["mode"] != "mobile" || m["viewport_width"] != float64(393) || m["viewport_height"] != float64(690) || m["dpr"] != float64(2) {
		t.Fatalf("mobile meta = %v", m)
	}
	// Out-of-range mobile dimensions are clamped.
	_ = conn.WriteJSON(map[string]any{"type": "set_viewport", "mode": "mobile", "width": 1000, "height": 100, "dpr": 2})
	m = readMsg()
	if m["type"] != "meta" || m["viewport_width"] != float64(480) || m["viewport_height"] != float64(500) {
		t.Fatalf("clamped mobile meta = %v", m)
	}
	// Manual toggle to desktop reloads and uses 1280x800.
	_ = conn.WriteJSON(map[string]any{"type": "set_mode", "mode": "desktop", "width": 393, "height": 690, "dpr": 3, "reload": true})
	m = readMsg()
	if m["type"] != "meta" || m["mode"] != "desktop" || m["viewport_width"] != float64(1280) || m["viewport_height"] != float64(800) {
		t.Fatalf("desktop meta = %v", m)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	want := []fakeModeCall{
		{"mobile", 393, 690, 2, false},
		{"mobile", 480, 500, 2, false},
		{"desktop", 1280, 800, 1, true},
	}
	if len(fake.modes) != len(want) {
		t.Fatalf("modes = %+v", fake.modes)
	}
	for i := range want {
		if fake.modes[i] != want[i] {
			t.Errorf("mode call %d = %+v, want %+v", i, fake.modes[i], want[i])
		}
	}
}
