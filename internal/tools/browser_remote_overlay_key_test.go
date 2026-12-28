package tools

import (
	"context"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// Keyed overlay targeting must hit the exact scanned element even when the
// supplied coordinates are wrong (e.g. shifted by layout changes).
func TestOverlayKeyTargetingLive(t *testing.T) {
	rb, bctx, _ := startOverlayTestBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := rb.ListVisibleInputs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for _, it := range list.Items {
		keys[it.Name] = it.Key
	}
	if keys["username"] == "" || keys["password"] == "" || keys["note"] == "" {
		t.Fatalf("missing keys: %v", keys)
	}
	stored, err := chromedp.Run(bctx, chromedp.Evaluate[int](`window.__tgOverlayEls ? window.__tgOverlayEls.size : -1`))
	if err != nil || stored != len(list.Items) {
		t.Fatalf("stored overlay elements = %d, want %d (err %v)", stored, len(list.Items), err)
	}

	// Wrong coordinates (0,0) on purpose: key must win.
	if err := rb.FocusInputAt(ctx, 0, 0, keys["username"]); err != nil {
		t.Fatal(err)
	}
	if got := evalMap(t, bctx, `({id: document.activeElement && document.activeElement.id})`); got["id"] != "user" {
		t.Errorf("focus by key: active = %v, want user", got["id"])
	}
	for _, c := range []struct{ name, val string }{{"username", "alice"}, {"password", "pw-秘密"}, {"note", "備註"}} {
		if err := rb.SyncInputValue(ctx, 2, 2, c.val, keys[c.name]); err != nil {
			t.Errorf("sync %s by key: %v", c.name, err)
		}
	}
	// shadow root field by key
	for _, it := range list.Items {
		if contains(it.Key, "shadow") {
			if err := rb.SyncInputValue(ctx, 0, 0, "shadowed-val", it.Key); err != nil {
				t.Errorf("shadow sync: %v", err)
			}
		}
		if contains(it.Key, "frame") {
			if err := rb.SyncInputValue(ctx, 0, 0, "frame-val", it.Key); err != nil {
				t.Errorf("frame sync: %v", err)
			}
		}
	}
	got := evalMap(t, bctx, `({user: document.getElementById('user').value, pw: document.getElementById('pw').value, ta: document.getElementById('ta').value, shadow: document.getElementById('host').shadowRoot.getElementById('shadowed').value, inner: document.getElementById('fr').contentDocument.getElementById('inner').value, ev: window.ev})`)
	if got["user"] != "alice" || got["pw"] != "pw-秘密" || got["ta"] != "備註" || got["shadow"] != "shadowed-val" || got["inner"] != "frame-val" {
		t.Errorf("keyed sync values wrong: %v", got)
	}
	ev := got["ev"].(map[string]any)
	for _, id := range []string{"user", "pw", "ta"} {
		if ev[id].(map[string]any)["input"].(float64) < 1 {
			t.Errorf("%s: input event not fired", id)
		}
	}

	// Unknown key falls back to coordinates.
	m := evalMap(t, bctx, `(() => { const r = document.getElementById('email').getBoundingClientRect(); return {x: r.left + r.width/2, y: r.top + r.height/2}; })()`)
	if err := rb.SyncInputValue(ctx, m["x"].(float64), m["y"].(float64), "a@b.c", "no-such-key"); err != nil {
		t.Errorf("fallback sync: %v", err)
	}
	if got := evalMap(t, bctx, `({email: document.getElementById('email').value})`); got["email"] != "a@b.c" {
		t.Errorf("fallback by coordinates failed: %v", got)
	}
}
