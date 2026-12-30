package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

// calcTool records the raw arguments JSON it receives; optionally
// fails its first invocation with a Go error (a non-gateway tool,
// like the bench mocks or submit_plan).
type calcTool struct {
	mu       sync.Mutex
	received []string
	failOnce bool
}

func (t *calcTool) Info(context.Context) (*schema.ToolInfo, error) {
	var js jsonschema.Schema
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{`+
		`"a":{"type":"number"},"key":{"type":"string"}},"required":["a"]}`), &js)
	return &schema.ToolInfo{Name: "calc", Desc: "calc",
		ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&js)}, nil
}

func (t *calcTool) InvokableRun(_ context.Context, args string, _ ...tool.Option) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.received = append(t.received, args)
	if t.failOnce && len(t.received) == 1 {
		return "", errors.New("invalid argument: a must be a number")
	}
	return `{"result":3}`, nil
}

type fakeModel struct {
	mu     sync.Mutex
	calls  int
	bodies []string
	script func(call int, w http.ResponseWriter)
}

func (f *fakeModel) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		f.mu.Lock()
		f.calls++
		n := f.calls
		f.bodies = append(f.bodies, string(raw))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		f.script(n, w)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeAssistantText(w http.ResponseWriter, text string) {
	raw, _ := json.Marshal(text)
	fmt.Fprintf(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%s}}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, raw)
}

func writeCalcCall(w http.ResponseWriter, args string) {
	raw, _ := json.Marshal(args)
	fmt.Fprintf(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
		"tool_calls":[{"id":"call1","type":"function","function":{"name":"calc","arguments":%s}}]}}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, raw)
}

const providerToolError = `⚠ Could not execute tool(s): "a": expected number, got string`

func runWithFake(t *testing.T, srv *httptest.Server, tools []tool.BaseTool) (*Result, error) {
	t.Helper()
	r := &Runner{}
	return r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"you are helpful",
		[]*schema.Message{schema.UserMessage("算一下 a=3")},
		tools, 10)
}

// Provider rejects the tool call and returns the error as the
// assistant message (CTRB formal1 shape): the loop must feed the
// rejection back, let the model re-issue the call, and answer.
func TestProviderToolErrorTextRecovery(t *testing.T) {
	calc := &calcTool{}
	fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
		switch call {
		case 1:
			writeAssistantText(w, providerToolError)
		case 2:
			writeCalcCall(w, `{"a":3}`)
		default:
			writeAssistantText(w, "答案是 3")
		}
	}}
	res, err := runWithFake(t, fake.server(t), []tool.BaseTool{calc})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "答案是 3" {
		t.Fatalf("text=%q calls=%d", res.Text, fake.calls)
	}
	if fake.calls != 3 {
		t.Fatalf("expected 3 model calls (reject, corrected call, final), got %d", fake.calls)
	}
	if !strings.Contains(fake.bodies[1], "Re-issue the tool call") {
		t.Fatalf("correction instruction not fed back: %s", fake.bodies[1])
	}
	if len(calc.received) != 1 || !strings.Contains(calc.received[0], `"a":3`) {
		t.Fatalf("calc received %v", calc.received)
	}
}

// Provider keeps rejecting: bounded retries, and the final reply is
// the fallback text, never the provider error verbatim.
func TestProviderToolErrorRecoveryExhausted(t *testing.T) {
	fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
		writeAssistantText(w, providerToolError)
	}}
	res, err := runWithFake(t, fake.server(t), []tool.BaseTool{&calcTool{}})
	if err != nil {
		t.Fatal(err)
	}
	if fake.calls != 1+maxToolErrorRecoveries {
		t.Fatalf("calls=%d, want %d", fake.calls, 1+maxToolErrorRecoveries)
	}
	if strings.Contains(res.Text, "Could not execute") {
		t.Fatalf("provider error leaked as reply: %q", res.Text)
	}
	if res.Text != toolErrorFallbackText || res.StopReason != "tool_error_recovery_exhausted" {
		t.Fatalf("res=%+v", res)
	}
}

// Provider rejects with an HTTP error instead of message content:
// same recovery path.
func TestProviderToolRejectionHTTPErrorRecovery(t *testing.T) {
	fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
		if call == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"Could not execute tool(s): \"a\": expected number, got string","type":"invalid_request_error"}}`)
			return
		}
		writeAssistantText(w, "改好了，答案是 3")
	}}
	res, err := runWithFake(t, fake.server(t), []tool.BaseTool{&calcTool{}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "改好了，答案是 3" || fake.calls != 2 {
		t.Fatalf("text=%q calls=%d", res.Text, fake.calls)
	}
	if !strings.Contains(fake.bodies[1], "Re-issue the tool call") {
		t.Fatalf("correction instruction not fed back: %s", fake.bodies[1])
	}
}

// A tool returning a Go error must not abort the run: the error is
// fed back as a tool result and the model retries successfully.
func TestToolGoErrorFedBackToModel(t *testing.T) {
	calc := &calcTool{failOnce: true}
	fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
		switch call {
		case 1, 2:
			writeCalcCall(w, `{"a":"3"}`)
		default:
			writeAssistantText(w, "答案是 3")
		}
	}}
	res, err := runWithFake(t, fake.server(t), []tool.BaseTool{calc})
	if err != nil {
		t.Fatalf("run aborted on tool error: %v", err)
	}
	if res.Text != "答案是 3" || fake.calls != 3 {
		t.Fatalf("text=%q calls=%d", res.Text, fake.calls)
	}
	if !strings.Contains(fake.bodies[1], "[tool error class=param") {
		t.Fatalf("tool error not fed back: %s", fake.bodies[1])
	}
	if len(calc.received) != 2 {
		t.Fatalf("calc received %v", calc.received)
	}
}

// Tag-wrapped arguments are normalized before the tool executes:
// numeric string coerced per schema, string tag stripped.
func TestToolArgsNormalizedBeforeExecution(t *testing.T) {
	calc := &calcTool{}
	fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
		if call == 1 {
			writeCalcCall(w, `{"a":"<3#abcd1234>","key":"<P-106#873222df>"}`)
			return
		}
		writeAssistantText(w, "done")
	}}
	res, err := runWithFake(t, fake.server(t), []tool.BaseTool{calc})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "done" {
		t.Fatalf("text=%q", res.Text)
	}
	if len(calc.received) != 1 {
		t.Fatalf("calc received %v", calc.received)
	}
	got := calc.received[0]
	if !strings.Contains(got, `"a":3`) || !strings.Contains(got, `"key":"P-106"`) {
		t.Fatalf("args not normalized: %s", got)
	}
}

func TestProviderToolErrorDetection(t *testing.T) {
	yes := []string{
		providerToolError,
		"Could not execute tool(s): qty expected integer",
		"  ⚠ Unable to execute tool: bad args",
	}
	for _, s := range yes {
		if !isProviderToolErrorText(s) {
			t.Errorf("isProviderToolErrorText(%q) = false", s)
		}
	}
	no := []string{
		"答案是 3",
		"剛剛 could not execute tool 的錯誤是因為型別不對，我改好了",
		"",
	}
	for _, s := range no {
		if isProviderToolErrorText(s) {
			t.Errorf("isProviderToolErrorText(%q) = true", s)
		}
	}
	if !isToolCallRejectionErr(errors.New(`status code: 400, message: Could not execute tool(s): "a": expected number, got string`)) {
		t.Error("rejection err not detected")
	}
	if isToolCallRejectionErr(errors.New("status code: 401, invalid api key")) {
		t.Error("auth err misdetected as tool rejection")
	}
	if isToolCallRejectionErr(nil) {
		t.Error("nil err misdetected")
	}
}

func TestToolErrorRetryHistory(t *testing.T) {
	trace := []*Message{
		SystemMessage("instruction"),
		UserMessage("算一下"),
		AssistantMessage(providerToolError),
	}
	hist := toolErrorRetryHistory(trace, nil, providerToolError)
	if len(hist) != 2 {
		t.Fatalf("hist len=%d: %+v", len(hist), hist)
	}
	if hist[0].Content != "算一下" {
		t.Fatalf("hist[0]=%q", hist[0].Content)
	}
	if !strings.Contains(hist[1].Content, "Re-issue the tool call") {
		t.Fatalf("hist[1]=%q", hist[1].Content)
	}
	// Incomplete tool-call group at the tail is dropped.
	trace2 := []*Message{
		UserMessage("算一下"),
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "c1"}}},
	}
	hist2 := toolErrorRetryHistory(trace2, nil, "boom")
	if len(hist2) != 2 || hist2[0].Content != "算一下" {
		t.Fatalf("hist2=%+v", hist2)
	}
}
