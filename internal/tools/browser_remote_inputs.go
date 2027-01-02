package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
)

// RemoteInputField describes one visible editable element in the remote
// viewport, in top-level CSS viewport pixels. Password values are never
// included; HasValue only tells whether the field currently holds text.
type RemoteInputField struct {
	Key          string  `json:"key"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	W            float64 `json:"w"`
	H            float64 `json:"h"`
	Tag          string  `json:"tag"`
	Type         string  `json:"type"`
	Autocomplete string  `json:"autocomplete"`
	Name         string  `json:"name"`
	Placeholder  string  `json:"placeholder"`
	Focused      bool    `json:"focused"`
	HasValue     bool    `json:"has_value"`
	Value        *string `json:"value,omitempty"`
}

// RemoteInputList is the payload pushed to the Mini App as {type:"inputs"}.
type RemoteInputList struct {
	ViewportW int                `json:"viewport_w"`
	ViewportH int                `json:"viewport_h"`
	Items     []RemoteInputField `json:"items"`
}

const maxRemoteInputFields = 24

// listVisibleInputsJS walks the document (open shadow roots and same-origin
// iframes included) and returns visible editable fields intersecting the
// viewport, sorted top-to-bottom. Keys are stable across scans (DOM path plus
// id/name) so the Mini App can move existing overlay nodes instead of
// recreating them, which would close the iOS keyboard.
const listVisibleInputsJS = `(() => {
  const nonText = new Set(["button","submit","reset","checkbox","radio","file","hidden","range","color","image"]);
  const vw = window.innerWidth, vh = window.innerHeight;
  const out = [];
  const seen = new Set();
  const keyCount = new Map();
  const elMap = new Map();
  const elList = [];

  function editableKind(el) {
    const tag = (el.tagName || "").toLowerCase();
    if (el.disabled || el.readOnly) return null;
    if (tag === "input") {
      let t = (el.getAttribute("type") || "text").toLowerCase();
      if (nonText.has(t)) return null;
      if (!["text","password","email","tel","number","search","url"].includes(t)) t = "text";
      return {tag: "input", type: t};
    }
    if (tag === "textarea") return {tag: "textarea", type: "textarea"};
    if (el.isContentEditable) {
      // Skip editing hosts that merely wrap form controls / buttons / links
      // (e.g. a contenteditable container around a login form): an overlay over
      // them would swallow taps on the Login button.
      try { if (el.querySelector("input,textarea,button,select,a[href]")) return null; } catch (_) {}
      return {tag: "textarea", type: "contenteditable"};
    }
    if ((el.getAttribute("role") || "").toLowerCase() === "textbox" && el.getAttribute("aria-readonly") !== "true") {
      try { if (el.querySelector("input,textarea,button,select,a[href]")) return null; } catch (_) {}
      return {tag: "textarea", type: "textbox"};
    }
    return null;
  }

  function pathOf(el, prefix) {
    const parts = [];
    let n = el;
    for (let depth = 0; n && n.nodeType === 1 && depth < 60; depth++) {
      const p = n.parentNode;
      if (!p) break;
      const idx = Array.prototype.indexOf.call(p.children || p.childNodes, n);
      parts.push((n.tagName || "").toLowerCase() + idx);
      if (p.host) { parts.push("shadow"); n = p.host; continue; }
      n = p.nodeType === 11 ? p.host : n.parentElement;
      if (!n && p.nodeType === 9 && p.defaultView && p.defaultView.frameElement) {
        parts.push("frame");
        n = p.defaultView.frameElement;
      }
    }
    return prefix + parts.reverse().join("/");
  }

  function visible(el, win) {
    for (let n = el, depth = 0; n && depth < 60; depth++) {
      if (n.nodeType === 1) {
        let cs;
        try { cs = (n.ownerDocument.defaultView || win).getComputedStyle(n); } catch (_) { cs = null; }
        if (cs && (cs.visibility === "hidden" || cs.visibility === "collapse" || cs.display === "none" || parseFloat(cs.opacity) === 0)) return false;
      }
      const p = n.parentNode;
      if (!p) break;
      if (p.host) { n = p.host; continue; }
      if (n.parentElement) { n = n.parentElement; continue; }
      const doc = n.ownerDocument;
      if (doc && doc.defaultView && doc.defaultView.frameElement) { n = doc.defaultView.frameElement; continue; }
      break;
    }
    return true;
  }

  function deepActive() {
    let a = document.activeElement;
    for (let d = 0; a && d < 10; d++) {
      if (a.shadowRoot && a.shadowRoot.activeElement) { a = a.shadowRoot.activeElement; continue; }
      if (a.tagName === "IFRAME" || a.tagName === "FRAME") {
        try { const dd = a.contentDocument; if (dd && dd.activeElement && dd.activeElement !== dd.body) { a = dd.activeElement; continue; } } catch (_) {}
      }
      break;
    }
    return a;
  }
  const active = deepActive();

  function visit(root, offX, offY, clip, prefix, depth) {
    if (!root || depth > 8) return;
    let all;
    try { all = root.querySelectorAll("*"); } catch (_) { return; }
    for (const el of all) {
      if (el.shadowRoot) visit(el.shadowRoot, offX, offY, clip, prefix, depth + 1);
      const tag = (el.tagName || "").toLowerCase();
      if (tag === "iframe" || tag === "frame") {
        try {
          const d = el.contentDocument;
          if (d) {
            const fr = el.getBoundingClientRect();
            const fx = offX + fr.left + el.clientLeft, fy = offY + fr.top + el.clientTop;
            const fc = {l: Math.max(clip.l, fx), t: Math.max(clip.t, fy), r: Math.min(clip.r, fx + el.clientWidth), b: Math.min(clip.b, fy + el.clientHeight)};
            visit(d, fx, fy, fc, prefix, depth + 1);
          }
        } catch (_) {}
        continue;
      }
      const kind = editableKind(el);
      if (!kind || seen.has(el)) continue;
      seen.add(el);
      let r;
      try { r = el.getBoundingClientRect(); } catch (_) { continue; }
      if (r.width < 16 || r.height < 12) continue;
      const x = r.left + offX, y = r.top + offY;
      const il = Math.max(x, clip.l, 0), it = Math.max(y, clip.t, 0);
      const ir = Math.min(x + r.width, clip.r, vw), ib = Math.min(y + r.height, clip.b, vh);
      if (ir - il < 8 || ib - it < 8) continue;
      const win = el.ownerDocument.defaultView || window;
      if (!visible(el, win)) continue;
      // Skip fields covered by another element (modal backdrops, cookie banners...).
      try {
        const cx = (il + ir) / 2 - offX, cy = (it + ib) / 2 - offY;
        const rootNode = el.getRootNode();
        const hit = rootNode.elementFromPoint ? rootNode.elementFromPoint(cx, cy) : el.ownerDocument.elementFromPoint(cx, cy);
        if (hit && hit !== el && !el.contains(hit) && !(hit.contains && hit.contains(el) && hit.tagName === "LABEL")) continue;
      } catch (_) {}
      let key = pathOf(el, prefix) + "#" + (el.id || "") + "#" + (el.getAttribute("name") || "") + "#" + kind.type;
      const c = keyCount.get(key) || 0;
      keyCount.set(key, c + 1);
      if (c > 0) key += "#" + c;
      let val = "";
      try { val = (kind.type === "contenteditable" || kind.type === "textbox") ? (el.textContent || "") : (el.value || ""); } catch (_) {}
      const item = {
        key: key,
        x: Math.round(x * 10) / 10, y: Math.round(y * 10) / 10,
        w: Math.round(r.width * 10) / 10, h: Math.round(r.height * 10) / 10,
        tag: kind.tag, type: kind.type,
        autocomplete: (el.getAttribute("autocomplete") || "").slice(0, 60),
        name: (el.getAttribute("name") || "").slice(0, 80),
        placeholder: (el.getAttribute("placeholder") || el.getAttribute("aria-placeholder") || el.getAttribute("aria-label") || "").slice(0, 120),
        focused: el === active,
        has_value: val.length > 0,
      };
      if (kind.type !== "password") item.value = val.slice(0, 4096);
      out.push(item);
      elList.push(el);
    }
  }

  visit(document, 0, 0, {l: 0, t: 0, r: vw, b: vh}, "", 0);
  const order = out.map((_, i) => i).sort((a, b) => (out[a].y - out[b].y) || (out[a].x - out[b].x));
  const items = [];
  for (const i of order.slice(0, ` + "MAXFIELDS" + `)) {
    items.push(out[i]);
    elMap.set(out[i].key, elList[i]);
  }
  // Keep direct references so overlay_focus / set_input_value can target the
  // exact element by key instead of relying on elementFromPoint.
  try { window.__tgOverlayEls = elMap; } catch (_) {}
  return {viewport_w: vw, viewport_h: vh, items: items};
})()`

// ListVisibleInputs scans the current page for visible editable fields.
func (r *RemoteBrowser) ListVisibleInputs(ctx context.Context) (RemoteInputList, error) {
	bctx, err := browserContext(r.dir)
	if err != nil {
		return RemoteInputList{}, err
	}
	cctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	js := strings.Replace(listVisibleInputsJS, "MAXFIELDS", fmt.Sprint(maxRemoteInputFields), 1)
	list, err := chromedp.Run(cctx, chromedp.Evaluate[RemoteInputList](js))
	if err != nil {
		return RemoteInputList{}, err
	}
	if list.Items == nil {
		list.Items = []RemoteInputField{}
	}
	if list.ViewportW <= 0 || list.ViewportH <= 0 {
		list.ViewportW, list.ViewportH = r.viewportSize()
	} else {
		// Keep the viewport reported on screencast frames in step with the live
		// CSS layout viewport. SetMode records it once, but a later navigation can
		// change it (e.g. about:blank lays out at 980px in mobile emulation, while
		// a page with <meta viewport width=device-width> lays out at the device
		// width). A stale value makes the Mini App map taps to the wrong spot.
		r.mu.Lock()
		emulated := r.emulated
		r.mu.Unlock()
		if emulated {
			r.setViewportSize(list.ViewportW, list.ViewportH)
		}
	}
	return list, nil
}

// FocusInputAt focuses the editable field identified by key (from the last
// ListVisibleInputs scan) or, if that is unavailable, the one at (x, y).
func (r *RemoteBrowser) FocusInputAt(ctx context.Context, x, y float64, key string) error {
	if math.IsNaN(x) || math.IsNaN(y) {
		x, y = 0, 0
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 5*time.Second)
	defer cancel()
	kb, _ := json.Marshal(key)
	expr := fmt.Sprintf("%s(%s, %s, \"\", %s, true)", syncInputValueJS, jsonNum(x), jsonNum(y), string(kb))
	res, err := chromedp.Run(cctx, chromedp.Evaluate[syncInputResult](expr))
	if err == nil && res.OK {
		return nil
	}
	if x == 0 && y == 0 {
		return err
	}
	return r.Click(ctx, x, y, "left", 1)
}

// syncInputValueJS finds the editable element at (x, y) (piercing open shadow
// roots and same-origin iframes), focuses it, and replaces its content.
// Inputs/textareas use the native prototype value setter so React/Vue/Angular
// controlled inputs observe the change, then fire input + change. Rich text
// editors get their contents selected so the caller can insert via CDP.
const syncInputValueJS = `((x, y, val, key, focusOnly) => {
  function deep(px, py) {
    let el = document.elementFromPoint(px, py);
    let offX = 0, offY = 0;
    for (let d = 0; el && d < 10; d++) {
      if (el.shadowRoot) {
        const inner = el.shadowRoot.elementFromPoint(px - offX, py - offY);
        if (inner && inner !== el) { el = inner; continue; }
      }
      if (el.tagName === "IFRAME" || el.tagName === "FRAME") {
        try {
          const doc = el.contentDocument;
          if (doc) {
            const r = el.getBoundingClientRect();
            offX += r.left + el.clientLeft; offY += r.top + el.clientTop;
            const inner = doc.elementFromPoint(px - offX, py - offY);
            if (inner) { el = inner; continue; }
          }
        } catch (_) {}
      }
      break;
    }
    return el;
  }
  let el = null;
  if (key) {
    try {
      const m = window.__tgOverlayEls;
      const cand = m && m.get ? m.get(key) : null;
      if (cand && cand.isConnected) el = cand;
    } catch (_) {}
  }
  if (!el) el = deep(x, y);
  const nonText = new Set(["button","submit","reset","checkbox","radio","file","hidden","range","color","image"]);
  const isEdit = (n) => {
    if (!n || n.nodeType !== 1) return false;
    const t = (n.tagName || "").toLowerCase();
    if (t === "input") return !nonText.has((n.getAttribute("type") || "text").toLowerCase()) && !n.disabled && !n.readOnly;
    if (t === "textarea") return !n.disabled && !n.readOnly;
    return !!n.isContentEditable || ((n.getAttribute("role") || "").toLowerCase() === "textbox");
  };
  // The point may land on a wrapper or label: look for an editable ancestor,
  // descendant, or the control a label points to.
  if (el && !isEdit(el)) {
    let found = null;
    if (el.tagName === "LABEL") {
      try { found = el.control || el.querySelector("input,textarea"); } catch (_) {}
    }
    for (let n = el, d = 0; !found && n && d < 4; d++, n = n.parentElement) {
      if (isEdit(n)) found = n;
    }
    if (!found && el.querySelector) { const q = el.querySelector("input,textarea,[contenteditable=true]"); if (isEdit(q)) found = q; }
    if (!found && el.closest) { const c = el.closest("input,textarea,[contenteditable]"); if (isEdit(c)) found = c; }
    if (found && isEdit(found)) el = found;
  }
  if (!isEdit(el)) return {ok: false, reason: "no editable element at point"};
  const tag = (el.tagName || "").toLowerCase();
  try { el.focus({preventScroll: true}); } catch (_) { try { el.focus(); } catch (_) {} }
  if (focusOnly) {
    // Put the caret at the end, like tapping into a filled field.
    try {
      if (tag === "input" || tag === "textarea") { const n = (el.value || "").length; el.setSelectionRange(n, n); }
    } catch (_) {}
    return {ok: true, rich: false, value: ""};
  }
  if (tag === "input" || tag === "textarea") {
    const proto = tag === "textarea" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const desc = Object.getOwnPropertyDescriptor(proto, "value");
    const prev = el.value;
    if (tag === "input" && (el.getAttribute("type") || "").toLowerCase() === "number" && val !== "" && isNaN(Number(val))) {
      return {ok: false, reason: "number field"};
    }
    try {
      if (desc && desc.set) desc.set.call(el, val); else el.value = val;
    } catch (_) { return {ok: false, reason: "value rejected"}; }
    // React 16+ caches the last value in _valueTracker; reset it so the
    // synthetic input event is seen as a change.
    try { if (el._valueTracker) el._valueTracker.setValue(prev === val ? prev + "\u0001" : prev); } catch (_) {}
    el.dispatchEvent(new Event("input", {bubbles: true, composed: true}));
    el.dispatchEvent(new Event("change", {bubbles: true, composed: true}));
    let end = val.length;
    try { el.setSelectionRange(end, end); } catch (_) {}
    return {ok: true, rich: false, value: el.value};
  }
  // contenteditable / role=textbox: replace text and notify listeners.
  try { el.textContent = val; } catch (_) { try { el.innerText = val; } catch (_) {} }
  try {
    const doc = el.ownerDocument;
    const sel = doc.getSelection();
    const range = doc.createRange();
    range.selectNodeContents(el);
    range.collapse(false);
    sel.removeAllRanges();
    sel.addRange(range);
  } catch (_) {}
  try { el.dispatchEvent(new InputEvent("input", {bubbles: true, composed: true, inputType: "insertText", data: val})); }
  catch (_) { el.dispatchEvent(new Event("input", {bubbles: true, composed: true})); }
  return {ok: true, rich: false, value: el.textContent || ""};
})`

type syncInputResult struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
	Rich   bool   `json:"rich"`
	Value  string `json:"value"`
	Empty  bool   `json:"empty"`
}

// SyncInputValue replaces the content of the editable field at viewport point
// (x, y) with value. It works for plain inputs, password inputs, textareas,
// React/Vue controlled inputs and contenteditable editors.
func (r *RemoteBrowser) SyncInputValue(ctx context.Context, x, y float64, value string, key string) error {
	if math.IsNaN(x) || math.IsNaN(y) {
		x, y = 0, 0
	}
	if len(value) > maxRemoteTypeLen {
		value = value[:maxRemoteTypeLen]
	}
	bctx, err := browserContext(r.dir)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	vb, _ := json.Marshal(value)
	kb, _ := json.Marshal(key)
	expr := fmt.Sprintf("%s(%s, %s, %s, %s, false)", syncInputValueJS, jsonNum(x), jsonNum(y), string(vb), string(kb))
	res, err := chromedp.Run(cctx, chromedp.Evaluate[syncInputResult](expr))
	if err != nil {
		return err
	}
	if !res.OK {
		// Fall back to a click, which still helps widgets at that point.
		if x != 0 || y != 0 {
			if err := r.Click(ctx, x, y, "left", 1); err != nil {
				return err
			}
		}
		return fmt.Errorf("無法同步輸入欄位: %s", res.Reason)
	}
	return nil
}

func jsonNum(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
