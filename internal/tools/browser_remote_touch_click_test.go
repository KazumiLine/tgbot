package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

const touchClickPage = `<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1"></head>
<body style="margin:0">
<button id="b" onclick="window.__hits.b_click++" style="position:absolute;left:20px;top:20px;width:300px;height:60px">Login</button>
<div id="p" onpointerup="window.__hits.p_pointerup++" style="position:absolute;left:20px;top:120px;width:300px;height:60px;background:#ccc">pointer</div>
<div id="t" ontouchend="window.__hits.t_touchend++" style="position:absolute;left:20px;top:220px;width:300px;height:60px;background:#ddd">touch</div>
<div id="m" onclick="window.__hits.m_click++" style="position:absolute;left:20px;top:320px;width:300px;height:60px;background:#eee">mouse</div>
<script>
window.__hits = {b_click:0, p_pointerup:0, t_touchend:0, m_click:0};
window.__touch = {b:0, p:0, t:0, m:0};
document.addEventListener('touchend', e => { const id = e.target.id; if (id in window.__touch) window.__touch[id]++; }, true);
</script>
</body></html>`

type touchClickEnv struct {
	rb   *RemoteBrowser
	ctx  context.Context
	bctx context.Context
}

func (e touchClickEnv) center(t *testing.T, sel string) (float64, float64) {
	t.Helper()
	pt, err := chromedp.Run(e.bctx, chromedp.Evaluate[[]float64](`(() => { const r = document.querySelector("`+sel+`").getBoundingClientRect(); return [r.left + r.width/2, r.top + r.height/2]; })()`))
	if err != nil {
		t.Fatal(err)
	}
	return pt[0], pt[1]
}

func (e touchClickEnv) counters(t *testing.T, expr string) map[string]int {
	t.Helper()
	m, err := chromedp.Run(e.bctx, chromedp.Evaluate[map[string]int](expr))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (e touchClickEnv) reset(t *testing.T) {
	t.Helper()
	_, _ = chromedp.Run(e.bctx, chromedp.Evaluate[any](`window.__hits = {b_click:0, p_pointerup:0, t_touchend:0, m_click:0}; window.__touch = {b:0, p:0, t:0, m:0}`))
}

// tap clicks each target once and returns handler hit counters plus touchend
// counters per element.
func (e touchClickEnv) tap(t *testing.T, button string, count int, sels ...string) (map[string]int, map[string]int) {
	t.Helper()
	e.reset(t)
	for _, sel := range sels {
		x, y := e.center(t, sel)
		if err := e.rb.Click(e.ctx, x, y, button, count); err != nil {
			t.Fatalf("click %s: %v", sel, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(400 * time.Millisecond)
	return e.counters(t, `window.__hits`), e.counters(t, `window.__touch`)
}

// TestRemoteBrowserMobileTapFiresTouchEventsLive checks that in mobile mode a
// normal left tap from RemoteBrowser.Click lands on the intended element and
// reaches <button onclick>, <div onpointerup> and <div ontouchend> handlers,
// including with DPR 2 where Chrome scales dispatched input coordinates.
// Desktop mode and mobile right/multi clicks keep the mouse path.
func TestRemoteBrowserMobileTapFiresTouchEventsLive(t *testing.T) {
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(touchClickPage))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()
	if _, err := rb.StartSession(sessCtx, func(RemoteFrame) {}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	bctx, err := browserContext(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chromedp.Run(bctx, chromedp.Navigate(srv.URL+"/")); err != nil {
		t.Fatal(err)
	}
	e := touchClickEnv{rb: rb, ctx: ctx, bctx: bctx}
	setMode := func(mode string, w, h int, dpr float64) {
		t.Helper()
		if _, err := rb.SetMode(ctx, mode, w, h, dpr, true); err != nil {
			t.Fatalf("set %s: %v", mode, err)
		}
		// Wait until the reloaded document (with its counters) is in place, so a
		// late reload cannot wipe the recorded hits mid-tap.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ok, err := chromedp.Run(bctx, chromedp.Evaluate[bool]("document.readyState === 'complete' && !!window.__hits"))
			if err == nil && ok {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		if got, _ := rb.currentMode(); got != mode {
			t.Fatalf("mode = %q, want %q", got, mode)
		}
	}

	// Desktop mode: mouse path, clicks land, no touch events.
	setMode(RemoteModeDesktop, 1280, 800, 1)
	h, tc := e.tap(t, "left", 1, "#b", "#p", "#t", "#m")
	if h["b_click"] == 0 || h["p_pointerup"] == 0 || h["m_click"] == 0 || tc["b"]+tc["p"]+tc["t"]+tc["m"] != 0 {
		t.Errorf("desktop left click hits=%v touch=%v, want clicks landed and no touch events", h, tc)
	} else {
		t.Logf("desktop left click hits=%v touch=%v", h, tc)
	}

	for _, dpr := range []float64{2, 1} {
		t.Run(fmt.Sprintf("mobile_dpr_%v", dpr), func(t *testing.T) {
			setMode(RemoteModeMobile, 390, 844, dpr)

			h, tc := e.tap(t, "left", 1, "#b", "#p", "#t")
			if h["b_click"] == 0 || h["p_pointerup"] == 0 || h["t_touchend"] == 0 {
				t.Errorf("mobile tap hits=%v, want onclick, onpointerup and ontouchend all fired", h)
			}
			if tc["b"] == 0 || tc["p"] == 0 || tc["t"] == 0 {
				t.Errorf("mobile tap touchend per element=%v, want each tapped element to receive touchend", tc)
			}
			t.Logf("mobile tap hits=%v touch=%v", h, tc)

			// Right-click and double-click keep the mouse path but must still
			// land on the intended element.
			h, tc = e.tap(t, "right", 1, "#m")
			if tc["m"] != 0 {
				t.Errorf("mobile right click touch=%v, want mouse path", tc)
			}
			h, tc = e.tap(t, "left", 2, "#b", "#m")
			if h["b_click"] == 0 || h["m_click"] == 0 {
				t.Errorf("mobile double click hits=%v, want clicks landed on #b and #m", h)
			}
			if tc["b"]+tc["m"] != 0 {
				t.Errorf("mobile double click touch=%v, want mouse path", tc)
			}
			t.Logf("mobile double click hits=%v touch=%v", h, tc)
		})
	}
}
