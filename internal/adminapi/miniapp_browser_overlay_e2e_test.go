package adminapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"tgagent/internal/tools"
)

// End-to-end: Mini App WS -> real headless Chrome. Overlay focus + typing via
// set_input_value (with field_key) must update the remote input and push a
// fresh screenshot frame right away.
func TestMiniAppBrowserOverlayTypingEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("google-chrome"); err != nil {
		if _, err2 := exec.LookPath("chromium"); err2 != nil {
			t.Skip("chrome not available")
		}
	}
	const botToken = "777:E2E-TEST-TOKEN"
	const operatorID int64 = 7818297399
	srv, _, now := newBrowserTestServer(t, botToken, operatorID)

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"></head>
<body style="background:#fff"><div style="padding:40px"><label>account <input id="u" name="username" style="width:260px;height:40px;font-size:18px"></label><br>
<input id="p" name="password" type="password" style="width:260px;height:40px;margin-top:20px"></div>
<script>window.inputs=0;document.getElementById('u').addEventListener('input',()=>window.inputs++)</script></body></html>`))
	}))
	defer page.Close()

	dir := filepath.Join(t.TempDir(), "profile")
	_ = os.MkdirAll(dir, 0o700)
	rb := tools.NewRemoteBrowser(dir)
	srv.RemoteBrowser = rb

	ts := httptest.NewServer(srv.Handler())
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

	type inItem struct {
		Key  string  `json:"key"`
		Name string  `json:"name"`
		X    float64 `json:"x"`
		Y    float64 `json:"y"`
		W    float64 `json:"w"`
		H    float64 `json:"h"`
	}
	type msg struct {
		Type  string   `json:"type"`
		Data  string   `json:"data"`
		Items []inItem `json:"items"`
		Error string   `json:"error"`
	}
	inbox := make(chan msg, 512)
	go func() {
		for {
			var m msg
			if err := conn.ReadJSON(&m); err != nil {
				close(inbox)
				return
			}
			inbox <- m
		}
	}()

	_ = conn.WriteJSON(map[string]any{"type": "navigate", "url": page.URL})
	_ = conn.WriteJSON(map[string]any{"type": "set_mode", "mode": "mobile", "width": 390, "height": 740, "dpr": 2, "reload": false})
	_ = conn.WriteJSON(map[string]any{"type": "list_inputs"})

	var user, pass inItem
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && (user.Key == "" || pass.Key == "") {
		_ = conn.WriteJSON(map[string]any{"type": "list_inputs"})
		timeout := time.After(1 * time.Second)
	loop:
		for {
			select {
			case m, ok := <-inbox:
				if !ok {
					t.Fatal("ws closed")
				}
				if m.Type == "error" {
					t.Logf("error: %s", m.Error)
				}
				if m.Type == "inputs" {
					for _, it := range m.Items {
						if it.Name == "username" {
							user = it
						}
						if it.Name == "password" {
							pass = it
						}
					}
				}
			case <-timeout:
				break loop
			}
		}
	}
	if user.Key == "" || pass.Key == "" {
		t.Fatalf("inputs not reported: user=%+v pass=%+v", user, pass)
	}

	collect := func(d time.Duration) []msg {
		var out []msg
		dl := time.After(d)
		for {
			select {
			case m, ok := <-inbox:
				if !ok {
					return out
				}
				if m.Type == "frame" {
					out = append(out, m)
				}
			case <-dl:
				return out
			}
		}
	}
	last := func(ms []msg) string {
		if len(ms) == 0 {
			return ""
		}
		return ms[len(ms)-1].Data
	}

	time.Sleep(700 * time.Millisecond)
	base := last(collect(300 * time.Millisecond))
	_ = conn.WriteJSON(map[string]any{"type": "overlay_focus", "x": 1, "y": 1, "field_key": user.Key})
	focusFrames := collect(1500 * time.Millisecond)
	if len(focusFrames) == 0 {
		t.Errorf("overlay_focus: no fresh frame pushed")
	}
	_ = conn.WriteJSON(map[string]any{"type": "set_input_value", "x": 1, "y": 1, "field_key": user.Key, "value": "alice"})
	fr1 := collect(1500 * time.Millisecond)
	f1 := msg{Data: last(fr1)}
	_ = conn.WriteJSON(map[string]any{"type": "set_input_value", "x": 1, "y": 1, "field_key": user.Key, "value": "alice123"})
	fr2 := collect(1500 * time.Millisecond)
	f2 := msg{Data: last(fr2)}
	_ = conn.WriteJSON(map[string]any{"type": "set_input_value", "x": 1, "y": 1, "field_key": pass.Key, "value": "Secret!9"})
	fr3 := collect(1500 * time.Millisecond)
	t.Logf("frames: focus=%d type1=%d type2=%d pw=%d", len(focusFrames), len(fr1), len(fr2), len(fr3))
	if len(fr1) == 0 || len(fr2) == 0 || len(fr3) == 0 {
		t.Errorf("set_input_value did not push a fresh frame")
	}
	if base != "" && f1.Data == base {
		t.Errorf("frame after typing 'alice' equals the frame before typing")
	}
	if f1.Data == f2.Data {
		t.Errorf("frames identical after typing more text; screenshot did not change")
	}
	if f2.Data == last(fr3) {
		t.Errorf("frame after password entry did not change")
	}

	for _, d := range []string{f1.Data, f2.Data} {
		raw, _ := base64.StdEncoding.DecodeString(d)
		if _, _, err := image.Decode(bytes.NewReader(raw)); err != nil {
			t.Errorf("bad jpeg frame: %v", err)
		}
	}

}
