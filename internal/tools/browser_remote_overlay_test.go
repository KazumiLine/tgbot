package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

const overlayTestPage = `<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1">
<style>input,textarea{display:block;width:240px;height:36px;margin:8px;font-size:16px}</style></head><body>
<form id="f">
<input id="user" name="username" type="text" autocomplete="username" placeholder="帳號">
<input id="email" name="email" type="email">
<input id="pw" name="password" type="password" autocomplete="current-password">
<textarea id="ta" name="note"></textarea>
<input id="chk" type="checkbox">
<input id="hid" type="hidden">
<input id="gone" type="text" style="display:none">
<button type="submit">go</button>
</form>
<div id="host"></div>
<iframe id="fr" srcdoc="<input id='inner' type='text' style='width:200px;height:30px'>" style="width:260px;height:60px;border:0"></iframe>
<div id="react"></div>
<script>
window.ev = {};
['user','email','pw','ta'].forEach(id => { window.ev[id] = {input:0, change:0};
  const el = document.getElementById(id);
  el.addEventListener('input', () => window.ev[id].input++);
  el.addEventListener('change', () => window.ev[id].change++);
});
window.submitted = 0;
document.getElementById('f').addEventListener('submit', e => { e.preventDefault(); window.submitted++; });
// open shadow root field
const sr = document.getElementById('host').attachShadow({mode:'open'});
sr.innerHTML = "<input id='shadowed' type='text' style='width:200px;height:30px'>";
// Minimal React-style controlled input: tracks value via its own setter override.
(function(){
  const el = document.createElement('input');
  el.id = 'rx'; el.type = 'text';
  const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  let state = '';
  Object.defineProperty(el, 'value', {
    get() { return desc.get.call(el); },
    set(v) { desc.set.call(el, v); }
  });
  el._valueTracker = { setValue(v) { state = v; }, getValue() { return state; } };
  window.rxState = () => state;
  el.addEventListener('input', () => {
    // React ignores the event when the tracker equals the current value.
    if (el._valueTracker.getValue() !== desc.get.call(el)) { state = desc.get.call(el); window.rxChanged = (window.rxChanged||0)+1; }
  });
  document.getElementById('react').appendChild(el);
})();
</script>
</body></html>`

func startOverlayTestBrowser(t *testing.T) (*RemoteBrowser, context.Context, string) {
	t.Helper()
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(overlayTestPage))
	}))
	t.Cleanup(srv.Close)
	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	bctx, err := browserContext(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chromedp.Run(bctx, chromedp.Navigate(srv.URL+"/")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		browserMu.Lock()
		if browserCtx != nil {
			chromedp.Cancel(browserCtx)
			browserCtx, browserDir = nil, ""
		}
		browserMu.Unlock()
	})
	return rb, bctx, srv.URL
}

func evalMap(t *testing.T, bctx context.Context, js string) map[string]any {
	t.Helper()
	out, err := chromedp.Run(bctx, chromedp.Evaluate[map[string]any](js))
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	return out
}

func TestListVisibleInputsLive(t *testing.T) {
	rb, bctx, _ := startOverlayTestBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = chromedp.Run(bctx, chromedp.SetValue("#pw", "secret"))
	list, err := rb.ListVisibleInputs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(list)
	t.Logf("inputs: %s", b)
	if list.ViewportW <= 0 || list.ViewportH <= 0 {
		t.Errorf("viewport = %dx%d", list.ViewportW, list.ViewportH)
	}
	byID := map[string]RemoteInputField{}
	for _, it := range list.Items {
		byID[it.Name+"|"+it.Type] = it
	}
	want := map[string]string{"username|text": "username", "email|email": "email", "password|password": "password", "note|textarea": "note"}
	for k := range want {
		it, ok := byID[k]
		if !ok {
			t.Errorf("missing field %s", k)
			continue
		}
		if it.W < 200 || it.H < 30 {
			t.Errorf("%s bounds too small: %+v", k, it)
		}
	}
	if pw := byID["password|password"]; pw.Value != nil {
		t.Errorf("password value leaked: %q", *pw.Value)
	} else if !pw.HasValue {
		t.Errorf("password has_value = false, want true")
	}
	for _, it := range list.Items {
		if it.Type == "checkbox" || it.Type == "hidden" {
			t.Errorf("non-text field listed: %+v", it)
		}
	}
	// shadow root + same-origin iframe fields
	shadow, inner := false, false
	for _, it := range list.Items {
		if it.Key != "" && contains(it.Key, "shadow") {
			shadow = true
		}
		if contains(it.Key, "frame") {
			inner = true
		}
	}
	if !shadow {
		t.Errorf("shadow root input not found")
	}
	if !inner {
		t.Errorf("iframe input not found")
	}
	// sorted top-to-bottom
	for i := 1; i < len(list.Items); i++ {
		if list.Items[i].Y < list.Items[i-1].Y {
			t.Errorf("items not sorted by y: %v", list.Items)
			break
		}
	}
	// keys stable across scans
	list2, _ := rb.ListVisibleInputs(ctx)
	if len(list2.Items) != len(list.Items) {
		t.Fatalf("second scan count %d != %d", len(list2.Items), len(list.Items))
	}
	for i := range list.Items {
		if list.Items[i].Key != list2.Items[i].Key {
			t.Errorf("unstable key %q vs %q", list.Items[i].Key, list2.Items[i].Key)
		}
	}
	// compare with DOM rects
	rects := evalMap(t, bctx, `(() => { const o = {}; for (const id of ['user','email','pw','ta']) { const r = document.getElementById(id).getBoundingClientRect(); o[id] = [r.left, r.top, r.width, r.height]; } return o; })()`)
	ids := map[string]string{"username|text": "user", "email|email": "email", "password|password": "pw", "note|textarea": "ta"}
	for k, id := range ids {
		it, ok := byID[k]
		if !ok {
			continue
		}
		r := rects[id].([]any)
		if abs(it.X-r[0].(float64)) > 1 || abs(it.Y-r[1].(float64)) > 1 || abs(it.W-r[2].(float64)) > 1 || abs(it.H-r[3].(float64)) > 1 {
			t.Errorf("%s bounds %+v != DOM %v", k, it, r)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})())
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestSyncInputValueLive(t *testing.T) {
	rb, bctx, _ := startOverlayTestBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	center := func(sel string) (float64, float64) {
		m := evalMap(t, bctx, `(() => { const r = document.querySelector(`+"`"+sel+"`"+`).getBoundingClientRect(); return {x: r.left + r.width/2, y: r.top + r.height/2}; })()`)
		return m["x"].(float64), m["y"].(float64)
	}
	cases := []struct{ sel, val string }{
		{"#user", "alice"},
		{"#pw", "P@ss密碼"},
		{"#ta", "第一行\n第二行"},
		{"#user", "王小明"},
		{"iframe-inner", "framed"},
		{"#rx", "react-value"},
	}
	for _, c := range cases {
		var x, y float64
		if c.sel == "iframe-inner" {
			m := evalMap(t, bctx, `(() => { const f = document.getElementById('fr'); const fr = f.getBoundingClientRect(); const r = f.contentDocument.getElementById('inner').getBoundingClientRect(); return {x: fr.left + f.clientLeft + r.left + r.width/2, y: fr.top + f.clientTop + r.top + r.height/2}; })()`)
			x, y = m["x"].(float64), m["y"].(float64)
		} else {
			x, y = center(c.sel)
		}
		if err := rb.SyncInputValue(ctx, x, y, c.val, ""); err != nil {
			t.Errorf("sync %s: %v", c.sel, err)
		}
	}
	got := evalMap(t, bctx, `({user: document.getElementById('user').value, pw: document.getElementById('pw').value, ta: document.getElementById('ta').value, inner: document.getElementById('fr').contentDocument.getElementById('inner').value, rx: document.getElementById('rx').value, rxChanged: window.rxChanged || 0, ev: window.ev})`)
	b, _ := json.Marshal(got)
	t.Logf("after sync: %s", b)
	if got["user"] != "王小明" || got["pw"] != "P@ss密碼" || got["ta"] != "第一行\n第二行" || got["inner"] != "framed" {
		t.Errorf("values wrong: %s", b)
	}
	if got["rx"] != "react-value" || got["rxChanged"].(float64) < 1 {
		t.Errorf("react controlled input not updated: %s", b)
	}
	ev := got["ev"].(map[string]any)
	for _, id := range []string{"user", "pw", "ta"} {
		e := ev[id].(map[string]any)
		if e["input"].(float64) < 1 || e["change"].(float64) < 1 {
			t.Errorf("%s events = %v", id, e)
		}
	}
	// Enter submits the form from the focused field.
	x, y := center("#user")
	_ = rb.FocusInputAt(ctx, x, y, "")
	if err := rb.KeyPress(ctx, "Enter"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	got = evalMap(t, bctx, `({submitted: window.submitted})`)
	if got["submitted"].(float64) < 1 {
		t.Errorf("Enter did not submit: %v", got)
	}
}

func TestRemoteBrowserModeToggleLive(t *testing.T) {
	if findChromium() == "" {
		t.Skip("chromium not available")
	}
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Accept-CH", "Sec-CH-UA-Mobile, Sec-CH-UA-Platform")
		b, _ := json.Marshal(map[string]string{"ua": r.UserAgent(), "chm": r.Header.Get("Sec-CH-UA-Mobile"), "chp": r.Header.Get("Sec-CH-UA-Platform")})
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"></head><body><script>window.srv=` + string(b) + `</script><input style="width:200px;height:30px"></body></html>`))
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := NewRemoteBrowser(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	frames := make(chan RemoteFrame, 256)
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()
	if _, err := rb.StartSession(sessCtx, func(f RemoteFrame) {
		select {
		case frames <- f:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		browserMu.Lock()
		if browserCtx != nil {
			chromedp.Cancel(browserCtx)
			browserCtx, browserDir = nil, ""
		}
		browserMu.Unlock()
	}()
	bctx, _ := browserContext(dir)
	if _, err := chromedp.Run(bctx, chromedp.Navigate(srv.URL+"/")); err != nil {
		t.Fatal(err)
	}
	probe := func() map[string]any {
		return evalMap(t, bctx, `({w: innerWidth, ua: navigator.userAgent, plat: navigator.platform, touch: navigator.maxTouchPoints, mobile: navigator.userAgentData ? navigator.userAgentData.mobile : null, uap: navigator.userAgentData ? navigator.userAgentData.platform : null, srv: window.srv})`)
	}
	steps := []struct {
		mode      string
		wantW     int
		wantTouch float64
		wantCH    string
	}{
		{"mobile", 390, 5, "?1"},
		{"desktop", 1280, 0, "?0"},
		{"mobile", 390, 5, "?1"},
	}
	prevGen := -1
	for _, s := range steps {
		drainFrames(frames)
		st, err := rb.SetMode(ctx, s.mode, 390, 700, 2, true)
		if err != nil {
			t.Fatalf("set %s: %v", s.mode, err)
		}
		p := probe()
		b, _ := json.Marshal(p)
		t.Logf("%s: %s state=%+v", s.mode, b, st)
		if int(p["w"].(float64)) != s.wantW {
			t.Errorf("%s innerWidth = %v, want %d", s.mode, p["w"], s.wantW)
		}
		if p["touch"].(float64) != s.wantTouch {
			t.Errorf("%s maxTouchPoints = %v, want %v", s.mode, p["touch"], s.wantTouch)
		}
		if st.Mode != s.mode {
			t.Errorf("state mode = %s", st.Mode)
		}
		srvInfo, _ := p["srv"].(map[string]any)
		if s.mode == "mobile" {
			if p["ua"] != mobileSafariUA {
				t.Errorf("mobile UA = %v", p["ua"])
			}
			if p["mobile"] != true {
				t.Errorf("mobile navigator.userAgentData.mobile = %v", p["mobile"])
			}
		} else {
			if p["ua"] != desktopChromeUA {
				t.Errorf("desktop UA = %v", p["ua"])
			}
			if p["mobile"] != false {
				t.Errorf("desktop navigator.userAgentData.mobile = %v", p["mobile"])
			}
		}
		if srvInfo != nil && srvInfo["chm"] != s.wantCH {
			t.Errorf("%s request Sec-CH-UA-Mobile = %q, want %q", s.mode, srvInfo["chm"], s.wantCH)
		}
		// fresh snapshot delivered with increasing gen and matching mode
		var f RemoteFrame
		select {
		case f = <-frames:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no frame after switch", s.mode)
		}
		if f.Mode != s.mode || f.Gen <= prevGen {
			t.Errorf("%s: frame mode=%s gen=%d prevGen=%d", s.mode, f.Mode, f.Gen, prevGen)
		}
		prevGen = f.Gen
		if f.Width != s.wantW && !(s.mode == "mobile" && f.Width == 390) {
			t.Errorf("%s: frame width %d", s.mode, f.Width)
		}
	}
	if hits < 4 {
		t.Errorf("page requests = %d, want reloads on each toggle", hits)
	}
}
