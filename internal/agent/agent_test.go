package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type echoTool struct{}

func (echoTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "echo", Desc: "echo text"}, nil
}
func (echoTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	return "echoed:" + args, nil
}

// Fake OpenAI-compatible server: first call requests the echo tool,
// second call (with tool result) returns final text.
func TestRunWithToolCall(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"call1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"hi\"}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done hi"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer srv.Close()

	var usageAccount string
	var events []string
	r := &Runner{OnUsage: func(accountID string, p Profile, u Usage) { usageAccount = accountID },
		Sink: sinkFunc(func(accountID, kind, detail string) { events = append(events, accountID+":"+kind) })}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"you are helpful",
		[]*schema.Message{schema.UserMessage("say hi")},
		[]tool.BaseTool{echoTool{}}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "done hi") {
		t.Fatalf("text=%q calls=%d", res.Text, calls)
	}
	if calls < 2 {
		t.Fatalf("expected tool loop, calls=%d", calls)
	}
	if res.ToolCalls < 1 {
		t.Fatalf("tool calls not counted: %+v", res)
	}
	if usageAccount != "acct1" {
		t.Fatalf("usage account=%q", usageAccount)
	}
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "acct1:run_start") || !strings.Contains(joined, "acct1:run_finish") {
		t.Fatalf("sink events=%v", events)
	}
}

func TestGenerateUtility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ignore"}}],
			"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer srv.Close()
	r := &Runner{}
	out, err := r.Generate(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"decide", "hello")
	if err != nil || out != "ignore" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

type sinkFunc func(accountID, kind, detail string)

func (f sinkFunc) OnEvent(accountID, kind, detail string) { f(accountID, kind, detail) }
