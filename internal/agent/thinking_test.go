package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestThinkingSettingControlsReasoningEffort(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		wantSent bool
	}{
		{"thinking on (default) sends nothing", false, false},
		{"thinking off sends none", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				mu.Lock()
				bodies = append(bodies, m)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"[\"bash\"]"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			}))
			defer srv.Close()
			r := &Runner{}
			p := Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "m", APIKey: "k", DisableThinking: tc.disabled}
			out, err := r.Generate(context.Background(), "a1", p, "sys", "user")
			if err != nil {
				t.Fatal(err)
			}
			if out != `["bash"]` {
				t.Fatalf("out=%q", out)
			}
			// Also exercise the streaming/agent path via the built model.
			m, err := r.buildModel(context.Background(), "a1", p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err != nil {
				t.Fatal(err)
			}
			if len(bodies) != 2 {
				t.Fatalf("requests=%d", len(bodies))
			}
			for _, b := range bodies {
				v, present := b["reasoning_effort"]
				if tc.wantSent && (!present || v != "none") {
					t.Fatalf("reasoning_effort=%v present=%v, want none", v, present)
				}
				if !tc.wantSent && present {
					t.Fatalf("reasoning_effort sent while thinking on: %v", v)
				}
			}
		})
	}
}
