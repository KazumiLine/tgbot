package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	DefaultRemoteViewportW = 1280
	DefaultRemoteViewportH = 800
	remoteScreencastQual   = int64(75)
	maxRemoteTypeLen       = 4096

	RemoteModeMobile  = "mobile"
	RemoteModeDesktop = "desktop"

	mobileMinW           = 320
	mobileMaxW           = 480
	mobileMinH           = 500
	mobileMaxH           = 960
	mobileMaxScreencastW = 960

	mobileSafariUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1"
	desktopChromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// RemoteState describes the current browser page and viewport.
// Width/Height are the live CSS viewport size; ViewportWidth/ViewportHeight mirror them.
type RemoteState struct {
	URL            string  `json:"url"`
	Title          string  `json:"title"`
	Width          int     `json:"width"`
	Height         int     `json:"height"`
	Mode           string  `json:"mode"`
	ViewportWidth  int     `json:"viewport_width"`
	ViewportHeight int     `json:"viewport_height"`
	DPR            float64 `json:"dpr"`
}

// RemoteFrame is one JPEG frame pushed to a connected remote viewer.
type RemoteFrame struct {
	Data   string `json:"data"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	URL    string `json:"url,omitempty"`
	Title  string `json:"title,omitempty"`
	Mode   string `json:"mode,omitempty"`
	// Gen increases whenever the viewer switches mobile/desktop mode. Frames
	// captured before a switch carry the old Gen so the Mini App can drop them.
	Gen int `json:"gen"`
}

// RemoteModeSpec is a clamped device-emulation request.
type RemoteModeSpec struct {
	Mode   string
	Width  int
	Height int
	DPR    float64
}

// ClampRemoteMode normalizes a requested viewer mode and viewport.
// Mobile: width 320..480 (default 390), height 500..960 (default 844), dpr 1..2 (default 2).
// Desktop: always 1280x800 at dpr 1. Unknown modes fall back to desktop.
func ClampRemoteMode(mode string, width, height int, dpr float64) RemoteModeSpec {
	if strings.EqualFold(strings.TrimSpace(mode), RemoteModeMobile) {
		if width <= 0 {
			width = 390
		}
		if height <= 0 {
			height = 844
		}
		width = min(max(width, mobileMinW), mobileMaxW)
		height = min(max(height, mobileMinH), mobileMaxH)
		if dpr <= 0 || math.IsNaN(dpr) {
			dpr = 2
		}
		dpr = math.Min(math.Max(dpr, 1), 2)
		return RemoteModeSpec{Mode: RemoteModeMobile, Width: width, Height: height, DPR: dpr}
	}
	return RemoteModeSpec{Mode: RemoteModeDesktop, Width: DefaultRemoteViewportW, Height: DefaultRemoteViewportH, DPR: 1}
}

// screencastBounds returns the max JPEG size for a spec. Mobile frames are rendered
// at device-pixel resolution (CSS size * dpr) so text stays sharp on phones.
func screencastBounds(spec RemoteModeSpec) (int64, int64) {
	if spec.Mode != RemoteModeMobile {
		return DefaultRemoteViewportW, DefaultRemoteViewportH
	}
	scale := math.Min(math.Max(spec.DPR, 1), 2)
	w := float64(spec.Width) * scale
	h := float64(spec.Height) * scale
	if w > mobileMaxScreencastW {
		h = h * mobileMaxScreencastW / w
		w = mobileMaxScreencastW
	}
	return int64(math.Round(w)), int64(math.Round(h))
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
	mode         string
	dpr          float64
	emulated     bool
	onFrame      func(RemoteFrame)
	lastURL      string
	lastTitle    string
	lastMetaAt   time.Time

	opMu sync.Mutex // serializes emulation changes / screencast restarts

	frameMu   sync.Mutex // orders frame delivery so stale frames never follow fresh ones
	gen       int
	switching bool
	switchAt  time.Time
}

// NewRemoteBrowser creates a controller bound to the same UserDataDir as browser_* tools.
func NewRemoteBrowser(dir string) *RemoteBrowser {
	return &RemoteBrowser{
		dir:       dir,
		viewportW: DefaultRemoteViewportW,
		viewportH: DefaultRemoteViewportH,
		mode:      RemoteModeDesktop,
		dpr:       1,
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
// When the session ends, screencast is stopped and any device emulation applied
// by the viewer is cleared (without reloading) so the bot's own browser_* tools
// return to the normal desktop viewport while cookies and page state stay intact.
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

	r.opMu.Lock()
	defer r.opMu.Unlock()

	r.ensureViewport(bctx)
	r.mu.Lock()
	r.mode = RemoteModeDesktop
	r.dpr = 1
	r.onFrame = onFrame
	r.mu.Unlock()
	state, _ := r.refreshState(bctx)

	// Send an immediate screenshot so static pages render right away.
	if initData, err := r.captureJPEG(bctx); err == nil && len(initData) > 0 && onFrame != nil {
		r.deliverFrame(RemoteFrame{
			Data:   base64.StdEncoding.EncodeToString(initData),
			Width:  state.Width,
			Height: state.Height,
			URL:    state.URL,
			Title:  state.Title,
			Mode:   state.Mode,
		}, -1)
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

	if err := r.startScreencast(bctx); err != nil {
		subCancel()
		close(done)
		r.clearActive(done)
		r.mu.Lock()
		r.onFrame = nil
		r.mu.Unlock()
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
			r.restoreDesktop(bctx)
			r.mu.Lock()
			if r.activeDone == done {
				r.onFrame = nil
			}
			r.mu.Unlock()
			close(done)
			r.clearActive(done)
		}()

		for ev, evErr := range events {
			if evErr != nil {
				return
			}
			// Generation of the screencast this event belongs to. Events that
			// were already queued when SetMode restarted the screencast still
			// carry the previous generation and are dropped on delivery.
			frameTS := 0.0
			if ev.Metadata != nil {
				frameTS = float64(ev.Metadata.Timestamp)
			}
			sid := ev.SessionID
			go func() {
				ackCtx, ackCancel := context.WithTimeout(bctx, 5*time.Second)
				_, _ = chromedp.Call(ackCtx, page.ScreencastFrameAck, page.ScreencastFrameAckParams{
					SessionID: sid,
				})
				ackCancel()
			}()

			if len(ev.Data) == 0 {
				continue
			}
			data := ev.Data
			// Screencast frames are CSS-pixel sized; on mobile (dpr > 1) grab a
			// device-pixel CaptureScreenshot instead so text stays sharp on phones.
			r.mu.Lock()
			hiRes := r.mode == RemoteModeMobile && r.dpr > 1
			r.mu.Unlock()
			if hiRes {
				if shot, err := r.captureJPEG(bctx); err == nil && len(shot) > 0 {
					data = shot
				}
			}

			w, h := r.viewportSize()
			// While the viewer emulates a device, screencast metadata reports the
			// device-pixel size (e.g. 780x1400 for 390x700 @2x), so keep the CSS
			// viewport recorded by SetMode for coordinate mapping.
			r.mu.Lock()
			emulated := r.emulated
			r.mu.Unlock()
			if ev.Metadata != nil && !emulated {
				if ev.Metadata.DeviceWidth > 0 {
					w = int(ev.Metadata.DeviceWidth)
				}
				if ev.Metadata.DeviceHeight > 0 {
					h = int(ev.Metadata.DeviceHeight)
				}
				r.setViewportSize(w, h)
			}

			u, t := r.cachedMeta(bctx)
			r.mu.Lock()
			mode := r.mode
			r.mu.Unlock()
			r.deliverFrame(RemoteFrame{
				Data:   base64.StdEncoding.EncodeToString(data),
				Width:  w,
				Height: h,
				URL:    u,
				Title:  t,
				Mode:   mode,
			}, frameTS)
		}
	}()

	return state, nil
}

func (r *RemoteBrowser) startScreencast(bctx context.Context) error {
	r.mu.Lock()
	spec := RemoteModeSpec{Mode: r.mode, Width: r.viewportW, Height: r.viewportH, DPR: r.dpr}
	r.mu.Unlock()
	maxW, maxH := screencastBounds(spec)
	qual := remoteScreencastQual
	startCtx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	_, err := chromedp.Call(startCtx, page.StartScreencast, page.StartScreencastParams{
		Format:        page.StartScreencastFormatJpeg,
		Quality:       &qual,
		MaxWidth:      maxW,
		MaxHeight:     maxH,
		EveryNthFrame: 1,
	})
	return err
}

// SetMode applies mobile or desktop device emulation for the connected viewer.
// Metrics/UA/touch overrides take effect immediately without reloading, so a
// half-filled form or captcha survives the initial connect (reload=false).
// When reload is true (user tapped the mode toggle) the page is reloaded so
// server-side UA detection switches too.
func (r *RemoteBrowser) SetMode(ctx context.Context, mode string, width, height int, dpr float64, reload bool) (RemoteState, error) {
	spec := ClampRemoteMode(mode, width, height, dpr)
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteState{}, err
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()

	ectx, cancel := context.WithTimeout(bctx, 10*time.Second)
	mobile := spec.Mode == RemoteModeMobile
	ua, platform := desktopChromeUA, "Win32"
	meta := &emulation.UserAgentMetadata{
		Brands: []*emulation.UserAgentBrandVersion{
			{Brand: "Google Chrome", Version: "131"},
			{Brand: "Chromium", Version: "131"},
			{Brand: "Not_A Brand", Version: "24"},
		},
		Platform: "Windows", PlatformVersion: "10.0.0", Architecture: "x86", Bitness: "64", Mobile: false,
	}
	if mobile {
		ua, platform = mobileSafariUA, "iPhone"
		meta = &emulation.UserAgentMetadata{
			Brands:   []*emulation.UserAgentBrandVersion{{Brand: "Safari", Version: "18"}},
			Platform: "iOS", PlatformVersion: "18.2.0", Mobile: true, Model: "iPhone",
		}
	}
	tp := int64(1)
	if mobile {
		tp = 5
	}
	r.mu.Lock()
	r.gen++
	r.switching = true
	r.switchAt = time.Now()
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.switching = false
		r.mu.Unlock()
	}()
	for _, call := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := chromedp.Call(ctx, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
				Width: int64(spec.Width), Height: int64(spec.Height), DeviceScaleFactor: spec.DPR, Mobile: mobile,
			})
			return err
		},
		func(ctx context.Context) error {
			_, err := chromedp.Call(ctx, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{UserAgent: ua, Platform: platform, UserAgentMetadata: meta})
			return err
		},
		func(ctx context.Context) error {
			_, err := chromedp.Call(ctx, emulation.SetTouchEmulationEnabled, emulation.SetTouchEmulationEnabledParams{Enabled: mobile, MaxTouchPoints: tp})
			return err
		},
	} {
		if err = call(ectx); err != nil {
			break
		}
	}
	cancel()
	if err != nil {
		return RemoteState{}, fmt.Errorf("套用裝置模擬失敗: %w", err)
	}
	r.mu.Lock()
	r.emulated = true
	r.mode = spec.Mode
	r.dpr = spec.DPR
	r.viewportW = spec.Width
	r.viewportH = spec.Height
	active := r.activeCancel != nil
	r.mu.Unlock()

	if reload {
		rctx, rcancel := context.WithTimeout(bctx, 20*time.Second)
		ignoreCache := true
		_, _ = chromedp.Call(rctx, page.Reload, page.ReloadParams{IgnoreCache: &ignoreCache})
		// Wait for the new document to load and settle (bounded), so the fresh
		// snapshot and input scan reflect the switched layout.
		time.Sleep(150 * time.Millisecond)
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			rs, err := chromedp.Run(rctx, chromedp.Evaluate[string](`document.readyState`))
			if err != nil || rs == "complete" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		rcancel()
		time.Sleep(250 * time.Millisecond)
	}

	// Read back the real layout viewport (mobile pages without a viewport meta
	// tag may lay out wider than the emulated device width).
	r.syncLiveViewport(bctx)

	if active {
		stopCtx, scancel := context.WithTimeout(bctx, 5*time.Second)
		_, _ = chromedp.Call(stopCtx, page.StopScreencast, cdp.Empty{})
		scancel()
		if err := r.startScreencast(bctx); err != nil {
			return RemoteState{}, fmt.Errorf("重新啟動畫面串流失敗: %w", err)
		}
	}

	st, err := r.refreshState(bctx)
	if err == nil {
		r.pushSnapshot(bctx)
	}
	return st, err
}

// syncViewportIfEmulated refreshes the recorded CSS viewport from the live page
// while a viewer emulates a device, so coordinate mapping follows navigations
// between pages with different layout widths. Desktop sessions are untouched.
func (r *RemoteBrowser) syncViewportIfEmulated(bctx context.Context) {
	r.mu.Lock()
	emulated := r.emulated
	r.mu.Unlock()
	if emulated {
		r.syncLiveViewport(bctx)
	}
}

func (r *RemoteBrowser) syncLiveViewport(bctx context.Context) {
	vctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	res, err := chromedp.Run(vctx, chromedp.Evaluate[map[string]float64](`({w: window.innerWidth || 0, h: window.innerHeight || 0})`))
	if err != nil {
		return
	}
	r.setViewportSize(int(res["w"]), int(res["h"]))
}

// PushSnapshot captures the current page and delivers it to the connected
// viewer immediately. Used after programmatic input changes that may not
// produce a screencast frame promptly.
func (r *RemoteBrowser) PushSnapshot(ctx context.Context) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return
	}
	r.pushSnapshot(bctx)
}

func (r *RemoteBrowser) pushSnapshot(bctx context.Context) {
	r.mu.Lock()
	cb := r.onFrame
	mode := r.mode
	r.mu.Unlock()
	if cb == nil {
		return
	}
	data, err := r.captureJPEG(bctx)
	if err != nil || len(data) == 0 {
		return
	}
	u, t := r.cachedMeta(bctx)
	w, h := r.viewportSize()
	r.deliverFrame(RemoteFrame{Data: base64.StdEncoding.EncodeToString(data), Width: w, Height: h, URL: u, Title: t, Mode: mode}, -1)
}

// deliverFrame sends a frame to the active viewer. frameTS is the screencast
// frame swap timestamp (seconds since epoch, 0 if unknown, -1 for snapshots
// taken on demand). Screencast frames painted before the latest mode switch,
// or arriving while a switch is still in progress, are dropped so an old
// mobile/desktop layout never overwrites the fresh post-switch snapshot.
func (r *RemoteBrowser) deliverFrame(f RemoteFrame, frameTS float64) {
	r.frameMu.Lock()
	defer r.frameMu.Unlock()
	r.mu.Lock()
	cb := r.onFrame
	gen := r.gen
	switching := r.switching
	switchAt := r.switchAt
	r.mu.Unlock()
	if cb == nil {
		return
	}
	if frameTS >= 0 {
		if switching {
			return
		}
		if frameTS > 0 && !switchAt.IsZero() && frameTS < float64(switchAt.UnixNano())/1e9 {
			return
		}
	}
	f.Gen = gen
	cb(f)
}

// restoreDesktop clears viewer device emulation after disconnect, without reloading.
func (r *RemoteBrowser) restoreDesktop(bctx context.Context) {
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.Lock()
	emulated := r.emulated
	r.emulated = false
	r.mode = RemoteModeDesktop
	r.dpr = 1
	r.mu.Unlock()
	if !emulated {
		return
	}
	ectx, cancel := context.WithTimeout(bctx, 8*time.Second)
	defer cancel()
	_, _ = chromedp.Call(ectx, emulation.ClearDeviceMetricsOverride, cdp.Empty{})
	_, _ = chromedp.Call(ectx, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{UserAgent: ""})
	_, _ = chromedp.Call(ectx, emulation.SetTouchEmulationEnabled, emulation.SetTouchEmulationEnabledParams{Enabled: false})
	// Bot tools expect a desktop-sized window; re-apply the default if needed.
	r.ensureViewport(bctx)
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
	qual := remoteScreencastQual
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

func (r *RemoteBrowser) currentMode() (string, float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mode := r.mode
	if mode == "" {
		mode = RemoteModeDesktop
	}
	dpr := r.dpr
	if dpr <= 0 {
		dpr = 1
	}
	return mode, dpr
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
	mode, dpr := r.currentMode()
	return RemoteState{URL: u, Title: t, Width: w, Height: h, Mode: mode, ViewportWidth: w, ViewportHeight: h, DPR: dpr}, nil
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
// In mobile mode a normal left single tap is dispatched as a real touch tap
// (touchStart -> touchEnd) so touch-only buttons respond.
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
	// In mobile mode the page has touch emulation enabled, and many mobile
	// sites only react to touch events (touchstart/touchend). A synthesized
	// mouse click fires click/pointerup but never touchstart/touchend, so a
	// normal left single tap is sent as a real touch tap instead. Chrome then
	// synthesizes the compatibility mouse/pointer/click events as well.
	// Desktop mode, right-clicks and multi-clicks keep the mouse path.
	mode, dpr := r.currentMode()
	scale := r.measureInputScale(cctx, mode, dpr, x, y)
	if mode == RemoteModeMobile && btn == input.MouseButtonLeft && clickCount == 1 {
		tx, ty := x*scale, y*scale
		if _, err := chromedp.Call(cctx, input.DispatchTouchEvent, input.DispatchTouchEventParams{
			Type:        input.DispatchTouchEventTypeTouchStart,
			TouchPoints: []*input.TouchPoint{{X: tx, Y: ty}},
		}); err != nil {
			return err
		}
		_, err = chromedp.Call(cctx, input.DispatchTouchEvent, input.DispatchTouchEventParams{
			Type:        input.DispatchTouchEventTypeTouchEnd,
			TouchPoints: []*input.TouchPoint{},
		})
		return err
	}
	// Mouse input is scaled the same way (see measureInputScale).
	mx, my := x*scale, y*scale
	if _, err := chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type: input.DispatchMouseEventTypeMouseMoved,
		X:    mx,
		Y:    my,
	}); err != nil {
		return err
	}
	if _, err := chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type:       input.DispatchMouseEventTypeMousePressed,
		X:          mx,
		Y:          my,
		Button:     btn,
		Buttons:    btnMask,
		ClickCount: int64(clickCount),
	}); err != nil {
		return err
	}
	_, err = chromedp.Call(cctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type:       input.DispatchMouseEventTypeMouseReleased,
		X:          mx,
		Y:          my,
		Button:     btn,
		Buttons:    0,
		ClickCount: int64(clickCount),
	})
	return err
}

// measureInputScale returns the factor that maps CSS-pixel viewer coordinates
// to CDP Input.dispatch* coordinates. In mobile emulation the factor Chrome
// applies is not reliably the configured DPR right after a mode switch or
// reload (it can lag one emulation change behind), so it is measured: a
// mouseMoved probe is dispatched and the clientX/clientY the page receives is
// compared with what was sent. Falls back to inputScale when the probe fails.
// Desktop mode needs no adjustment.
func (r *RemoteBrowser) measureInputScale(ctx context.Context, mode string, dpr float64, x, y float64) float64 {
	fallback := inputScale(mode, dpr)
	if mode != RemoteModeMobile {
		return 1
	}
	if _, err := chromedp.Run(ctx, chromedp.Evaluate[any](`(() => { window.__tgaProbe = null; if (!window.__tgaProbeOn) { window.__tgaProbeOn = true; window.addEventListener('mousemove', e => { window.__tgaProbe = [e.clientX, e.clientY]; }, true); } return 0; })()`)); err != nil {
		return fallback
	}
	// Probe a few px away from the target so the move is always observed.
	px, py := math.Max(x, 8)+3, math.Max(y, 8)+3
	if _, err := chromedp.Call(ctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type: input.DispatchMouseEventTypeMouseMoved, X: px, Y: py,
	}); err != nil {
		return fallback
	}
	got, err := chromedp.Run(ctx, chromedp.Evaluate[[]float64](`window.__tgaProbe || []`))
	if err != nil || len(got) != 2 || got[0] <= 0 || got[1] <= 0 {
		return fallback
	}
	sc := (px/got[0] + py/got[1]) / 2
	if math.IsNaN(sc) || sc < 0.25 || sc > 4 {
		return fallback
	}
	return sc
}

func inputScale(mode string, dpr float64) float64 {
	if mode == RemoteModeMobile && dpr > 1 {
		return dpr
	}
	return 1
}

// mouseWheelParams is the payload of CDP Input.dispatchMouseEvent for a
// mouseWheel event.
//
// cdproto's input.DispatchMouseEventParams tags DeltaX and DeltaY with
// json "deltaX,omitempty,omitzero", so a zero delta is dropped from the JSON.
// Chrome requires BOTH deltaX and deltaY to be present for mouseWheel and
// otherwise fails with "deltaX and deltaY are expected for mouseWheel", which
// breaks every pure vertical (deltaX == 0) or pure horizontal (deltaY == 0)
// scroll. These fields deliberately carry no omitempty so 0 is serialized.
type mouseWheelParams struct {
	Type   string  `json:"type"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	DeltaX float64 `json:"deltaX"`
	DeltaY float64 `json:"deltaY"`
}

// maxRemoteScrollDelta bounds a single wheel delta (CSS px) so a bad client
// value cannot fling the page arbitrarily far.
const maxRemoteScrollDelta = 10000

func finiteOrZero(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// newMouseWheelParams sanitizes the inputs and reports whether the scroll is a
// no-op (both deltas zero) that should not be dispatched.
func newMouseWheelParams(x, y, deltaX, deltaY float64) (mouseWheelParams, bool) {
	deltaX = math.Max(-maxRemoteScrollDelta, math.Min(maxRemoteScrollDelta, finiteOrZero(deltaX)))
	deltaY = math.Max(-maxRemoteScrollDelta, math.Min(maxRemoteScrollDelta, finiteOrZero(deltaY)))
	p := mouseWheelParams{
		Type:   string(input.DispatchMouseEventTypeMouseWheel),
		X:      finiteOrZero(x),
		Y:      finiteOrZero(y),
		DeltaX: deltaX,
		DeltaY: deltaY,
	}
	return p, deltaX == 0 && deltaY == 0
}

// Scroll dispatches a mouseWheel event at (x, y).
func (r *RemoteBrowser) Scroll(ctx context.Context, x, y, deltaX, deltaY float64) error {
	params, noop := newMouseWheelParams(x, y, deltaX, deltaY)
	if noop {
		return nil
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	// Send the raw command with our own params struct so zero deltas are kept.
	_, err = chromedp.Run(cctx, chromedp.Action[cdp.Empty](func(ctx context.Context, t *chromedp.Target) (cdp.Empty, error) {
		return cdp.Empty{}, t.Call(ctx, input.CommandDispatchMouseEvent, params, nil)
	}))
	return err
}

// RemoteInputState describes whether the page's focused element accepts text,
// so the Mini App can pop up the phone's native keyboard after a tap.
type RemoteInputState struct {
	Editable    bool   `json:"editable"`
	InputType   string `json:"input_type"`
	Placeholder string `json:"placeholder"`
	// Bounds of the focused editable element in top-level CSS viewport pixels
	// (best effort; zero when it cannot be resolved, e.g. cross-origin frames).
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

const activeInputStateJS = `(() => {
  const nonText = new Set(["button","submit","reset","checkbox","radio","file","hidden","range","color","image"]);
  let offX = 0, offY = 0;
  let el = document.activeElement;
  for (let depth = 0; el && depth < 10; depth++) {
    if (el.shadowRoot && el.shadowRoot.activeElement) { el = el.shadowRoot.activeElement; continue; }
    if ((el.tagName === "IFRAME" || el.tagName === "FRAME")) {
      try {
        const d = el.contentDocument;
        if (d && d.activeElement && d.activeElement !== d.body) {
          const r = el.getBoundingClientRect();
          offX += r.left + el.clientLeft; offY += r.top + el.clientTop;
          el = d.activeElement; continue;
        }
      } catch (_) {}
    }
    break;
  }
  const none = {editable: false, input_type: "", placeholder: "", x: 0, y: 0, w: 0, h: 0};
  if (!el || el === document.body || el === document.documentElement) return none;
  const tag = (el.tagName || "").toLowerCase();
  let editable = false, inputType = "";
  if (tag === "input") {
    const t = (el.getAttribute("type") || "text").toLowerCase();
    if (!nonText.has(t) && !el.disabled && !el.readOnly) { editable = true; inputType = t; }
  } else if (tag === "textarea") {
    if (!el.disabled && !el.readOnly) { editable = true; inputType = "textarea"; }
  } else if (el.isContentEditable) {
    editable = true; inputType = "contenteditable";
  } else if ((el.getAttribute("role") || "").toLowerCase() === "textbox" && el.getAttribute("aria-readonly") !== "true") {
    editable = true; inputType = "textbox";
  }
  if (!editable) return none;
  let x = 0, y = 0, w = 0, h = 0;
  try {
    const r = el.getBoundingClientRect();
    x = r.left + offX; y = r.top + offY; w = r.width; h = r.height;
  } catch (_) {}
  const ph = el.getAttribute("placeholder") || el.getAttribute("aria-placeholder") || el.getAttribute("aria-label") || "";
  return {editable: true, input_type: inputType, placeholder: String(ph).slice(0, 120), x, y, w, h};
})()`

// ActiveInputState evaluates document.activeElement and reports whether it is
// an editable text control.
func (r *RemoteBrowser) ActiveInputState(ctx context.Context) (RemoteInputState, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteInputState{}, err
	}
	cctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	st, err := chromedp.Run(cctx, chromedp.Evaluate[RemoteInputState](activeInputStateJS))
	if err != nil {
		return RemoteInputState{}, err
	}
	return st, nil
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
	r.syncViewportIfEmulated(bctx)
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
	r.syncViewportIfEmulated(bctx)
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
	r.syncViewportIfEmulated(bctx)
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
	r.syncViewportIfEmulated(bctx)
	return r.refreshState(bctx)
}
