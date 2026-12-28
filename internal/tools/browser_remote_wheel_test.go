package tools

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

// Chrome rejects mouseWheel unless both deltaX and deltaY are present, so the
// serialized payload must keep zero deltas.
func TestMouseWheelPayloadAlwaysHasBothDeltas(t *testing.T) {
	cases := []struct {
		name           string
		dx, dy         float64
		wantDX, wantDY float64
	}{
		{"vertical", 0, 120, 0, 120},
		{"horizontal", -80, 0, -80, 0},
		{"diagonal", 15, -30, 15, -30},
		{"nan deltaX", math.NaN(), 50, 0, 50},
		{"inf deltaY", 40, math.Inf(1), 40, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, noop := newMouseWheelParams(10, 20, tc.dx, tc.dy)
			if noop {
				t.Fatalf("unexpected no-op for dx=%v dy=%v", tc.dx, tc.dy)
			}
			b, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if m["type"] != "mouseWheel" {
				t.Errorf("type = %v, want mouseWheel; payload %s", m["type"], b)
			}
			dx, okX := m["deltaX"]
			dy, okY := m["deltaY"]
			if !okX || !okY {
				t.Fatalf("payload %s missing deltaX or deltaY", b)
			}
			if dx.(float64) != tc.wantDX || dy.(float64) != tc.wantDY {
				t.Errorf("payload %s deltas = %v,%v want %v,%v", b, dx, dy, tc.wantDX, tc.wantDY)
			}
			if !strings.Contains(string(b), `"deltaX":`) || !strings.Contains(string(b), `"deltaY":`) {
				t.Errorf("payload %s lacks literal delta fields", b)
			}
		})
	}

	for _, z := range [][2]float64{{0, 0}, {math.NaN(), 0}, {0, math.Inf(-1)}} {
		if _, noop := newMouseWheelParams(1, 1, z[0], z[1]); !noop {
			t.Errorf("deltas %v should be a no-op", z)
		}
	}

	// Document the root cause: cdproto's generated params drop a zero delta.
	b, _ := json.Marshal(input.DispatchMouseEventParams{Type: input.DispatchMouseEventTypeMouseWheel, DeltaY: 120})
	if strings.Contains(string(b), `"deltaX"`) {
		t.Logf("cdproto now serializes zero deltaX: %s", b)
	}
}

// TestRemoteBrowserScrollAndInputStateLive reproduces the vertical-scroll error
// against a real headless Chromium and checks editable-field detection.
func TestRemoteBrowserScrollAndInputStateLive(t *testing.T) {
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0">
<div style="height:6000px;width:6000px">
<input id="t" placeholder="帳號" style="position:absolute;left:20px;top:20px;width:200px;height:30px">
<input id="p" type="password" style="position:absolute;left:20px;top:70px;width:200px;height:30px">
<input id="c" type="checkbox" style="position:absolute;left:20px;top:120px">
<textarea id="a" style="position:absolute;left:20px;top:160px"></textarea>
<div id="e" contenteditable="true" style="position:absolute;left:20px;top:230px;width:200px;height:30px">x</div>
<button id="b" style="position:absolute;left:20px;top:290px">go</button>
</div></body></html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	// Show that the old cdproto path fails for a pure vertical wheel.
	_, oldErr := chromedp.Call(bctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type: input.DispatchMouseEventTypeMouseWheel, X: 300, Y: 300, DeltaY: 100,
	})
	t.Logf("cdproto vertical mouseWheel error: %v", oldErr)

	scrollY := func() float64 {
		v, err := chromedp.Run(bctx, chromedp.Evaluate[float64](`window.scrollY`))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := rb.Scroll(ctx, 300, 300, 0, 400); err != nil {
		t.Fatalf("vertical Scroll: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if y := scrollY(); y <= 0 {
		t.Errorf("vertical scroll did not move page, scrollY=%v", y)
	}
	if err := rb.Scroll(ctx, 300, 300, 300, 0); err != nil {
		t.Fatalf("horizontal Scroll: %v", err)
	}
	if err := rb.Scroll(ctx, 300, 300, 0, 0); err != nil {
		t.Fatalf("no-op Scroll: %v", err)
	}
	time.Sleep(800 * time.Millisecond)
	_, _ = chromedp.Run(bctx, chromedp.Evaluate[any](`window.scrollTo(0, 0)`))
	_, _ = chromedp.Run(bctx, chromedp.Evaluate[any](`document.documentElement.scrollLeft = 0; document.body.scrollLeft = 0`))
	time.Sleep(200 * time.Millisecond)

	checks := []struct {
		sel      string
		editable bool
		typ      string
	}{
		{"#t", true, "text"},
		{"#p", true, "password"},
		{"#c", false, ""},
		{"#a", true, "textarea"},
		{"#e", true, "contenteditable"},
		{"#b", false, ""},
	}
	for _, c := range checks {
		var cx, cy float64
		pt, err := chromedp.Run(bctx, chromedp.Evaluate[[]float64](`(() => { const r = document.querySelector("`+c.sel+`").getBoundingClientRect(); return [r.left + r.width/2, r.top + r.height/2]; })()`))
		if err != nil {
			t.Fatal(err)
		}
		cx, cy = pt[0], pt[1]
		_, _ = chromedp.Run(bctx, chromedp.Evaluate[any](`document.activeElement && document.activeElement.blur()`))
		if err := rb.Click(ctx, cx, cy, "left", 1); err != nil {
			t.Fatalf("click %s: %v", c.sel, err)
		}
		st, err := rb.ActiveInputState(ctx)
		if err != nil {
			t.Fatalf("state %s: %v", c.sel, err)
		}
		if st.Editable != c.editable || st.InputType != c.typ {
			t.Errorf("%s: state = %+v, want editable=%v type=%q", c.sel, st, c.editable, c.typ)
		}
		if c.sel == "#t" && (st.Placeholder != "帳號" || st.W < 100) {
			t.Errorf("#t placeholder/bounds = %+v", st)
		}
	}

	// Live typing into the text field via insertText, including Chinese.
	_, _ = chromedp.Run(bctx, chromedp.Evaluate[any](`document.getElementById('t').focus()`))
	if err := rb.TypeText(ctx, "你好"); err != nil {
		t.Fatal(err)
	}
	v, _ := chromedp.Run(bctx, chromedp.Evaluate[string](`document.getElementById('t').value`))
	if v != "你好" {
		t.Errorf("typed value = %q", v)
	}
}
