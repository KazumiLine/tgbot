package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func drainFrames(ch chan RemoteFrame) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func TestClampRemoteMode(t *testing.T) {
	cases := []struct {
		mode         string
		w, h         int
		dpr          float64
		wantMode     string
		wantW, wantH int
		wantDPR      float64
	}{
		{"mobile", 390, 700, 3, "mobile", 390, 700, 2},
		{"mobile", 200, 300, 0.5, "mobile", 320, 500, 1},
		{"mobile", 900, 2000, 1.5, "mobile", 480, 960, 1.5},
		{"mobile", 0, 0, 0, "mobile", 390, 844, 2},
		{"MOBILE", 414, 800, 2, "mobile", 414, 800, 2},
		{"desktop", 390, 700, 3, "desktop", 1280, 800, 1},
		{"", 390, 700, 3, "desktop", 1280, 800, 1},
		{"weird", 100, 100, 1, "desktop", 1280, 800, 1},
	}
	for _, tc := range cases {
		got := ClampRemoteMode(tc.mode, tc.w, tc.h, tc.dpr)
		if got.Mode != tc.wantMode || got.Width != tc.wantW || got.Height != tc.wantH || got.DPR != tc.wantDPR {
			t.Errorf("ClampRemoteMode(%q,%d,%d,%v) = %+v, want %s %dx%d dpr %v", tc.mode, tc.w, tc.h, tc.dpr, got, tc.wantMode, tc.wantW, tc.wantH, tc.wantDPR)
		}
	}
}

func TestScreencastBounds(t *testing.T) {
	if w, h := screencastBounds(ClampRemoteMode("mobile", 390, 700, 2)); w != 780 || h != 1400 {
		t.Errorf("mobile 390x700@2 bounds = %dx%d, want 780x1400", w, h)
	}
	if w, h := screencastBounds(ClampRemoteMode("mobile", 480, 960, 2)); w != 960 || h != 1920 {
		t.Errorf("mobile 480x960@2 bounds = %dx%d, want 960x1920", w, h)
	}
	if w, h := screencastBounds(ClampRemoteMode("desktop", 0, 0, 0)); w != 1280 || h != 800 {
		t.Errorf("desktop bounds = %dx%d, want 1280x800", w, h)
	}
}

// TestRemoteBrowserSetModeLive drives a real headless Chromium when available.
func TestRemoteBrowserSetModeLive(t *testing.T) {
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><input id="u" value=""><script>window.loads=(window.loads||0)</script><p id="ua"></p></body></html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	frames := make(chan RemoteFrame, 64)
	sessCtx, sessCancel := context.WithCancel(ctx)
	if _, err := rb.StartSession(sessCtx, func(f RemoteFrame) {
		select {
		case frames <- f:
		default:
		}
	}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	bctx, err := browserContext(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chromedp.Run(bctx, chromedp.Navigate(srv.URL+"/")); err != nil {
		t.Fatal(err)
	}
	// Type into the form to verify mode switches without reload keep the value.
	if _, err := chromedp.Run(bctx, chromedp.SetValue("#u", "half-filled")); err != nil {
		t.Fatal(err)
	}

	probe := func() map[string]any {
		out, err := chromedp.Run(bctx, chromedp.Evaluate[map[string]any](`({w: innerWidth, h: innerHeight, dpr: devicePixelRatio, ua: navigator.userAgent, touch: navigator.maxTouchPoints, val: document.getElementById('u').value})`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	st, err := rb.SetMode(ctx, "mobile", 390, 700, 3, false)
	if err != nil {
		t.Fatalf("set mobile: %v", err)
	}
	p := probe()
	b, _ := json.Marshal(p)
	t.Logf("mobile probe: %s; state=%+v", b, st)
	if st.Mode != "mobile" || st.ViewportWidth != 390 || st.ViewportHeight != 700 {
		t.Errorf("mobile state = %+v", st)
	}
	if int(p["w"].(float64)) != 390 || p["val"].(string) != "half-filled" {
		t.Errorf("mobile emulation wrong or page reloaded: %v", p)
	}
	if ua, _ := p["ua"].(string); ua != mobileSafariUA {
		t.Errorf("mobile UA = %q", ua)
	}

	time.Sleep(1500 * time.Millisecond)
	t.Logf("queued frames: %d", len(frames))
	drainFrames(frames)
	_, _ = chromedp.Run(bctx, chromedp.Evaluate[any](`document.body.style.background = '#f00'`))
	var mf RemoteFrame
	select {
	case mf = <-frames:
	case <-time.After(5 * time.Second):
		t.Fatal("no frame after mobile mode")
	}
	raw, _ := base64.StdEncoding.DecodeString(mf.Data)
	cfg, _, _ := image.DecodeConfig(bytes.NewReader(raw))
	t.Logf("frame after mobile: meta %dx%d mode=%s jpeg=%dx%d", mf.Width, mf.Height, mf.Mode, cfg.Width, cfg.Height)
	if mf.Width != 390 || mf.Height != 700 || mf.Mode != "mobile" {
		t.Errorf("mobile frame meta = %dx%d mode=%s, want 390x700 mobile", mf.Width, mf.Height, mf.Mode)
	}
	if cfg.Width < 700 {
		t.Errorf("mobile frame jpeg width = %d, want device-pixel resolution (~780)", cfg.Width)
	}

	st, err = rb.SetMode(ctx, "desktop", 0, 0, 0, true)
	if err != nil {
		t.Fatalf("set desktop: %v", err)
	}
	p = probe()
	b, _ = json.Marshal(p)
	t.Logf("desktop probe: %s; state=%+v", b, st)
	if st.Mode != "desktop" || st.ViewportWidth != 1280 {
		t.Errorf("desktop state = %+v", st)
	}

	sessCancel()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rb.mu.Lock()
		done := rb.activeDone == nil
		rb.mu.Unlock()
		if done {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	p = probe()
	b, _ = json.Marshal(p)
	t.Logf("after disconnect: %s", b)
	if int(p["w"].(float64)) < 800 {
		t.Errorf("viewport not restored to desktop after disconnect: %v", p)
	}
	if ua, _ := p["ua"].(string); ua == mobileSafariUA {
		t.Errorf("mobile UA still active after disconnect")
	}
	browserMu.Lock()
	if browserCtx != nil {
		chromedp.Cancel(browserCtx)
		browserCtx, browserDir = nil, ""
	}
	browserMu.Unlock()
}
