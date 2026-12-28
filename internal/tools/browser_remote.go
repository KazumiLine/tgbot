package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	DefaultRemoteViewportW = 1280
	DefaultRemoteViewportH = 800
	defaultScreencastQual  = int64(65)
	maxRemoteTypeLen       = 4096
)

// RemoteState describes the current browser page and viewport.
type RemoteState struct {
	URL    string `json:"url"`
	Title  string `json:"title"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// RemoteFrame is one JPEG frame pushed to a connected remote viewer.
type RemoteFrame struct {
	Data   string `json:"data"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
}

// RemoteBrowser shares the persistent chromedp instance used by browser_* tools
// and exposes CDP screencast streaming + input injection for the Telegram Mini App.
type RemoteBrowser struct {
	dir string

	mu           sync.Mutex
	activeCancel context.CancelFunc
	activeDone   chan struct{}
	viewportW    int
	viewportH    int
	lastURL      string
	lastTitle    string
	lastMetaAt   time.Time
}

// NewRemoteBrowser creates a controller bound to the same UserDataDir as browser_* tools.
func NewRemoteBrowser(dir string) *RemoteBrowser {
	return &RemoteBrowser{
		dir:       dir,
		viewportW: DefaultRemoteViewportW,
		viewportH: DefaultRemoteViewportH,
	}
}

// ValidateRemoteURL normalizes and validates a user-supplied URL for navigation.
// Only http:// and https:// schemes are permitted; scheme-less inputs get https://.
func ValidateRemoteURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("URL 不能為空")
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", errors.New("URL 不可包含空白字元")
	}
	low := strings.ToLower(s)
	for _, blocked := range []string{"javascript:", "data:", "file:", "vbscript:", "chrome:", "chrome-extension:", "about:"} {
		if strings.HasPrefix(low, blocked) {
			return "", fmt.Errorf("不支援的網址協定: %s", strings.TrimSuffix(blocked, ":"))
		}
	}
	if !strings.Contains(s, "://") {
		if idx := strings.IndexByte(s, ':'); idx > 0 {
			prefix := s[:idx]
			isHostPort := (strings.Contains(prefix, ".") || strings.EqualFold(prefix, "localhost")) &&
				idx+1 < len(s) && s[idx+1] >= '0' && s[idx+1] <= '9'
			if !isHostPort {
				return "", fmt.Errorf("不支援的網址協定: %s", prefix)
			}
		}
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("無效的網址: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("僅支援 http 與 https 網址，不支援 %s", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("網址缺少主機名稱")
	}
	return u.String(), nil
}

// StartSession begins streaming CDP screencast frames to onFrame until ctx is
// cancelled or another viewer replaces this session. Only one remote viewer is
// active at a time; a new connection cleanly replaces the previous one.
func (r *RemoteBrowser) StartSession(ctx context.Context, onFrame func(RemoteFrame)) (RemoteState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}

	// Replace any existing viewer cleanly.
	r.mu.Lock()
	oldCancel, oldDone := r.activeCancel, r.activeDone
	r.activeCancel, r.activeDone = nil, nil
	r.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
		if oldDone != nil {
			select {
			case <-oldDone:
			case <-time.After(3 * time.Second):
			}
		}
	}

	r.ensureViewport(bctx)
	state, _ := r.refreshState(bctx)

	// Send an immediate screenshot so static pages render right away.
	if initData, err := r.captureJPEG(bctx); err == nil && len(initData) > 0 && onFrame != nil {
		onFrame(RemoteFrame{
			Data:   base64.StdEncoding.EncodeToString(initData),
			Width:  state.Width,
			Height: state.Height,
			URL:    state.URL,
			Title:  state.Title,
		})
	}

	// Child context derived from bctx cancels only our CDP event subscription,
	// never the shared persistent browser itself.
	subCtx, subCancel := context.WithCancel(bctx)
	done := make(chan struct{})

	r.mu.Lock()
	r.activeCancel = subCancel
	r.activeDone = done
	r.mu.Unlock()

	events := chromedp.Events(subCtx, page.ScreencastFrame)

	qual := defaultScreencastQual
	startCtx, startCancel := context.WithTimeout(bctx, 10*time.Second)
	_, err = chromedp.Call(startCtx, page.StartScreencast, page.StartScreencastParams{
		Format:        page.StartScreencastFormatJpeg,
		Quality:       &qual,
		MaxWidth:      DefaultRemoteViewportW,
		MaxHeight:     DefaultRemoteViewportH,
		EveryNthFrame: 1,
	})
	startCancel()
	if err != nil {
		subCancel()
		close(done)
		r.clearActive(done)
		return state, fmt.Errorf("start screencast: %w", err)
	}

	go func() {
		<-ctx.Done()
		subCancel()
	}()

	go func() {
		defer func() {
			stopCtx, stopCancel := context.WithTimeout(bctx, 5*time.Second)
			_, _ = chromedp.Call(stopCtx, page.StopScreencast, cdp.Empty{})
			stopCancel()
			subCancel()
			close(done)
			r.clearActive(done)
		}()

		for ev, evErr := range events {
			if evErr != nil {
				return
			}
			sid := ev.SessionID
			go func() {
				ackCtx, ackCancel := context.WithTimeout(bctx, 5*time.Second)
				_, _ = chromedp.Call(ackCtx, page.ScreencastFrameAck, page.ScreencastFrameAckParams{
					SessionID: sid,
				})
				ackCancel()
			}()

			if len(ev.Data) == 0 || onFrame == nil {
				continue
			}

			w, h := r.viewportSize()
			if ev.Metadata != nil {
				if ev.Metadata.DeviceWidth > 0 {
					w = int(ev.Metadata.DeviceWidth)
				}
				if ev.Metadata.DeviceHeight > 0 {
					h = int(ev.Metadata.DeviceHeight)
				}
				r.setViewportSize(w, h)
			}

			u, t := r.cachedMeta(bctx)
			onFrame(RemoteFrame{
				Data:   base64.StdEncoding.EncodeToString(ev.Data),
				Width:  w,
				Height: h,
				URL:    u,
				Title:  t,
			})
		}
	}()

	return state, nil
}

func (r *RemoteBrowser) clearActive(done chan struct{}) {
	r.mu.Lock()
	if r.activeDone == done {
		r.activeCancel = nil
		r.activeDone = nil
	}
	r.mu.Unlock()
}

func (r *RemoteBrowser) viewportSize() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, h := r.viewportW, r.viewportH
	if w <= 0 {
		w = DefaultRemoteViewportW
	}
	if h <= 0 {
		h = DefaultRemoteViewportH
	}
	return w, h
}

func (r *RemoteBrowser) setViewportSize(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	r.mu.Lock()
	r.viewportW = w
	r.viewportH = h
	r.mu.Unlock()
}

func (r *RemoteBrowser) ensureViewport(bctx context.Context) {
	vctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	w, h := 0, 0
	res, err := chromedp.Run(vctx, chromedp.Evaluate[map[string]float64](`({w: window.innerWidth || 0, h: window.innerHeight || 0})`))
	if err == nil {
		w = int(res["w"])
		h = int(res["h"])
	}
	if w < 800 || h < 600 {
		_ = chromedp.Do(vctx, chromedp.EmulateViewport(DefaultRemoteViewportW, DefaultRemoteViewportH))
		r.setViewportSize(DefaultRemoteViewportW, DefaultRemoteViewportH)
		return
	}
	r.setViewportSize(w, h)
}

func (r *RemoteBrowser) captureJPEG(bctx context.Context) ([]byte, error) {
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	qual := defaultScreencastQual
	res, err := chromedp.Call(cctx, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format:  page.CaptureScreenshotFormatJpeg,
		Quality: &qual,
	})
	if err != nil {
		return nil, err
	}
	return res.Data, nil
}

func (r *RemoteBrowser) cachedMeta(bctx context.Context) (string, string) {
	r.mu.Lock()
	fresh := time.Since(r.lastMetaAt) < 1500*time.Millisecond
	u, t := r.lastURL, r.lastTitle
	r.mu.Unlock()
	if fresh {
		return u, t
	}
	st, err := r.refreshState(bctx)
	if err != nil {
		return u, t
	}
	return st.URL, st.Title
}

func (r *RemoteBrowser) refreshState(bctx context.Context) (RemoteState, error) {
	sctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	u, err := chromedp.Run(sctx, chromedp.Location())
	if err != nil {
		return RemoteState{}, err
	}
	t, _ := chromedp.Run(sctx, chromedp.Title())
	w, h := r.viewportSize()
	r.mu.Lock()
	r.lastURL = u
	r.lastTitle = t
	r.lastMetaAt = time.Now()
	r.mu.Unlock()
	return RemoteState{URL: u, Title: t, Width: w, Height: h}, nil
}

// CurrentState returns the browser's current URL, title, and viewport size.
func (r *RemoteBrowser) CurrentState(ctx context.Context) (RemoteState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	return r.refreshState(bctx)
}

// Click dispatches mouseMoved -> mousePressed -> mouseReleased at (x, y).
func (r *RemoteBrowser) Click(ctx context.Context, x, y float64, button string, clickCount int) error {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	if clickCount <= 0 {
		clickCount = 1
	}
	if clickCount > 3 {
		clickCount = 3
	}
	btn := input.MouseButtonLeft
	btnMask := int64(1)
	if strings.EqualFold(button, "right") {
		btn = input.MouseButtonRight
		btnMask = 2
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type: input.DispatchMouseEventTypeMouseMoved,
		X:    x,
		Y:    y,
	}); err != nil {
		return err
	}
	if _, err := chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type:       input.DispatchMouseEventTypeMousePressed,
		X:          x,
		Y:          y,
		Button:     btn,
		Buttons:    btnMask,
		ClickCount: int64(clickCount),
	}); err != nil {
		return err
	}
	_, err = chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type:       input.DispatchMouseEventTypeMouseReleased,
		X:          x,
		Y:          y,
		Button:     btn,
		Buttons:    0,
		ClickCount: int64(clickCount),
	})
	return err
}

// Scroll dispatches a mouseWheel event at (x, y).
func (r *RemoteBrowser) Scroll(ctx context.Context, x, y, deltaX, deltaY float64) error {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	_, err = chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type:   input.DispatchMouseEventTypeMouseWheel,
		X:      x,
		Y:      y,
		DeltaX: deltaX,
		DeltaY: deltaY,
	})
	return err
}

// TypeText inserts text into the currently focused element via Input.insertText.
func (r *RemoteBrowser) TypeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if len(text) > maxRemoteTypeLen {
		text = text[:maxRemoteTypeLen]
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	_, err = chromedp.Call(cctx, input.InsertText, input.InsertTextParams{Text: text})
	return err
}

type keySpec struct {
	Key  string
	Code string
	VK   int64
	Text string
}

var namedKeys = map[string]keySpec{
	"enter":      {Key: "Enter", Code: "Enter", VK: 13, Text: "\r"},
	"backspace":  {Key: "Backspace", Code: "Backspace", VK: 8},
	"tab":        {Key: "Tab", Code: "Tab", VK: 9},
	"escape":     {Key: "Escape", Code: "Escape", VK: 27},
	"esc":        {Key: "Escape", Code: "Escape", VK: 27},
	"arrowup":    {Key: "ArrowUp", Code: "ArrowUp", VK: 38},
	"arrowdown":  {Key: "ArrowDown", Code: "ArrowDown", VK: 40},
	"arrowleft":  {Key: "ArrowLeft", Code: "ArrowLeft", VK: 37},
	"arrowright": {Key: "ArrowRight", Code: "ArrowRight", VK: 39},
	"delete":     {Key: "Delete", Code: "Delete", VK: 46},
	"home":       {Key: "Home", Code: "Home", VK: 36},
	"end":        {Key: "End", Code: "End", VK: 35},
	"pageup":     {Key: "PageUp", Code: "PageUp", VK: 33},
	"pagedown":   {Key: "PageDown", Code: "PageDown", VK: 34},
	"space":      {Key: " ", Code: "Space", VK: 32, Text: " "},
}

// KeyPress dispatches keyDown + keyUp for named control keys or single characters.
func (r *RemoteBrowser) KeyPress(ctx context.Context, key string) error {
	k := strings.TrimSpace(key)
	if k == "" {
		return errors.New("key 不能為空")
	}
	spec, ok := namedKeys[strings.ToLower(k)]
	if !ok {
		runes := []rune(k)
		if len(runes) != 1 {
			return fmt.Errorf("不支援的按鍵: %s", k)
		}
		spec = keySpec{Key: k, Text: k}
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	down := input.DispatchKeyEventParams{
		Type:                  input.DispatchKeyEventTypeKeyDown,
		Key:                   spec.Key,
		Code:                  spec.Code,
		WindowsVirtualKeyCode: spec.VK,
		NativeVirtualKeyCode:  spec.VK,
		Text:                  spec.Text,
		UnmodifiedText:        spec.Text,
	}
	if _, err := chromedp.Call(cctx, input.DispatchKeyEvent, down); err != nil {
		return err
	}
	up := input.DispatchKeyEventParams{
		Type:                  input.DispatchKeyEventTypeKeyUp,
		Key:                   spec.Key,
		Code:                  spec.Code,
		WindowsVirtualKeyCode: spec.VK,
		NativeVirtualKeyCode:  spec.VK,
	}
	_, err = chromedp.Call(cctx, input.DispatchKeyEvent, up)
	return err
}

// Navigate validates rawURL, navigates the shared browser, and persists last_url.
func (r *RemoteBrowser) Navigate(ctx context.Context, rawURL string) (RemoteState, error) {
	u, err := ValidateRemoteURL(rawURL)
	if err != nil {
		return RemoteState{}, err
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	nctx, cancel := context.WithTimeout(bctx, 30*time.Second)
	defer cancel()
	if err := chromedp.Do(nctx, chromedp.Navigate(u)); err != nil {
		return RemoteState{}, err
	}
	st, err := r.refreshState(bctx)
	if err == nil {
		saveBrowserLastURL(r.dir, st.URL)
	}
	return st, err
}

// Back navigates back in history.
func (r *RemoteBrowser) Back(ctx context.Context) (RemoteState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	nctx, cancel := context.WithTimeout(bctx, 20*time.Second)
	defer cancel()
	_ = chromedp.Do(nctx, chromedp.NavigateBack())
	st, err := r.refreshState(bctx)
	if err == nil {
		saveBrowserLastURL(r.dir, st.URL)
	}
	return st, err
}

// Forward navigates forward in history.
func (r *RemoteBrowser) Forward(ctx context.Context) (RemoteState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	nctx, cancel := context.WithTimeout(bctx, 20*time.Second)
	defer cancel()
	_ = chromedp.Do(nctx, chromedp.NavigateForward())
	st, err := r.refreshState(bctx)
	if err == nil {
		saveBrowserLastURL(r.dir, st.URL)
	}
	return st, err
}

// Reload reloads the current page.
func (r *RemoteBrowser) Reload(ctx context.Context) (RemoteState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	nctx, cancel := context.WithTimeout(bctx, 20*time.Second)
	defer cancel()
	if err := chromedp.Do(nctx, chromedp.Reload()); err != nil {
		return RemoteState{}, err
	}
	return r.refreshState(bctx)
}
