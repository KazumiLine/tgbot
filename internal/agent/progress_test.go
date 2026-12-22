package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestProgressTextAlongsideToolCalls(t *testing.T) {
	for _, background := range []bool{false, true} {
		calls := 0
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch n {
			case 1:
				fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"我幫你看一下 log",
					"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"a\"}"}}]}}],
					"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			case 2:
				fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"再查一下 DB",
					"tool_calls":[{"id":"c2","type":"function","function":{"name":"echo","arguments":"{\"text\":\"b\"}"}}]}}],
					"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			default:
				fmt.Fprint(w, `{"id":"3","object":"chat.completion","created":1,"model":"fake",
					"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"根因是 X"}}],
					"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
			}
		}))
		var progress []string
		toolRunsAtProgress := []int{}
		ctx := WithRunHooks(context.Background(), &RunHooks{
			Background: background,
			OnProgressText: func(_ context.Context, text string) {
				progress = append(progress, text)
				mu.Lock()
				toolRunsAtProgress = append(toolRunsAtProgress, calls)
				mu.Unlock()
			},
		})
		res, err := (&Runner{}).Run(ctx, "acct1",
			Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
			"sys", []*schema.Message{schema.UserMessage("為什麼壞了")},
			[]tool.BaseTool{echoTool{}}, 10)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.Text != "根因是 X" || res.ToolCalls != 2 {
			t.Fatalf("result=%+v", res)
		}
		if background {
			if len(progress) != 0 {
				t.Fatalf("background run emitted progress: %v", progress)
			}
			continue
		}
		if len(progress) != 2 || progress[0] != "我幫你看一下 log" || progress[1] != "再查一下 DB" {
			t.Fatalf("progress=%v", progress)
		}
		// Progress is delivered before the loop finishes (before the next model call).
		if toolRunsAtProgress[0] != 1 || toolRunsAtProgress[1] != 2 {
			t.Fatalf("progress not immediate: %v", toolRunsAtProgress)
		}
	}
}
