package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Mobile emulation on about:blank lays out at 980px wide. After navigating to a
// page with <meta name="viewport" content="width=device-width"> the layout
// viewport becomes the device width, and the viewport reported to the Mini App
// (used to map taps) must follow it.
func TestRemoteBrowserViewportFollowsNavigationInMobileMode(t *testing.T) {
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><input id="u" name="username"><p>hello</p></body></html>`))
	}))
	defer page.Close()

	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()
	if _, err := rb.StartSession(sessCtx, func(RemoteFrame) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := rb.SetMode(ctx, RemoteModeMobile, 390, 741, 2, false); err != nil {
		t.Fatal(err)
	}
	st, err := rb.Navigate(ctx, page.URL)
	if err != nil {
		t.Fatal(err)
	}
	if st.Width != 390 {
		t.Errorf("after navigate in mobile mode reported width=%d, want 390 (live layout viewport)", st.Width)
	}
	list, err := rb.ListVisibleInputs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if list.ViewportW != 390 {
		t.Errorf("inputs viewport_w=%d, want 390", list.ViewportW)
	}
	if w, _ := rb.viewportSize(); w != list.ViewportW {
		t.Errorf("stored viewport width=%d, inputs viewport_w=%d; frames would report a stale viewport", w, list.ViewportW)
	}
}
