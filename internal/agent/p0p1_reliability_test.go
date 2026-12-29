package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func respMultiToolCalls(calls string) string {
	return fmt.Sprintf(`{"id":"1","object":"chat.completion","created":1,"model":"fake","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[%s]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, calls)
}

type recordingTool struct {
	name string
	ro   bool
	mu   sync.Mutex
	args []string
}

func (r *recordingTool) IsReadOnly() bool { return r.ro }
func (r *recordingTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: r.name, Desc: r.name}, nil
}
func (r *recordingTool) InvokableRun(_ context.Context, args string, _ ...tool.Option) (string, error) {
	r.mu.Lock()
	r.args = append(r.args, args)
	r.mu.Unlock()
	return r.name + "-ok", nil
}

// An unknown tool call in the same step as a known tool must never deadlock
// the step coordinator.
func TestUnknownToolPairedWithKnownToolDoesNotDeadlock(t *testing.T) {
	cases := []struct {
		name  string
		calls string
	}{
		{"unknown_then_ro", `{"id":"u1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}},{"id":"k1","type":"function","function":{"name":"ro_tool","arguments":"{}"}}`},
		{"unknown_then_mut", `{"id":"u1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}},{"id":"k1","type":"function","function":{"name":"mut_tool","arguments":"{}"}}`},
		{"ro_then_unknown", `{"id":"k1","type":"function","function":{"name":"ro_tool","arguments":"{}"}},{"id":"u1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}}`},
		{"mut_then_unknown_then_mut", `{"id":"k1","type":"function","function":{"name":"mut_tool","arguments":"{}"}},{"id":"u1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}},{"id":"k2","type":"function","function":{"name":"mut_tool","arguments":"{}"}}`},
		{"two_unknown", `{"id":"u1","type":"function","function":{"name":"no_such_tool","arguments":"{}"}},{"id":"u2","type":"function","function":{"name":"no_such_tool","arguments":"{}"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if n.Add(1) == 1 {
					fmt.Fprint(w, respMultiToolCalls(c.calls))
					return
				}
				fmt.Fprint(w, respText("2", "done"))
			}))
			defer srv.Close()
			ro := &recordingTool{name: "ro_tool", ro: true}
			mu := &recordingTool{name: "mut_tool"}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			res, err := (&Runner{}).Run(ctx, "acct", Profile{Provider: "openai", BaseURL: srv.URL, Model: "fake", APIKey: "x"}, "test", []*Message{UserMessage("hi")}, []Tool{ro, mu}, 10)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("run error: %v (elapsed %s)", err, elapsed)
			}
			if res == nil || res.Text != "done" {
				t.Fatalf("unexpected result %+v", res)
			}
			if elapsed > 3*time.Second {
				t.Fatalf("step took %s; suspected deadlock", elapsed)
			}
			if strings.Contains(c.calls, "ro_tool") && len(ro.args) == 0 {
				t.Fatalf("read-only tool was not executed")
			}
			if strings.Contains(c.calls, "mut_tool") && len(mu.args) == 0 {
				t.Fatalf("mutating tool was not executed")
			}
		})
	}
}

func TestUnknownAliasReadExecutesFileRead(t *testing.T) {
	for _, alias := range []string{"read", "cat", "open"} {
		t.Run(alias, func(t *testing.T) {
			var n atomic.Int32
			var toolResult atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				if n.Add(1) == 1 {
					call := map[string]any{"id": "u1", "type": "function", "function": map[string]any{"name": alias, "arguments": `{"path":"/tmp/x"}`}}
					kc := map[string]any{"id": "k1", "type": "function", "function": map[string]any{"name": "mut_tool", "arguments": "{}"}}
					enc, _ := json.Marshal([]any{call, kc})
					fmt.Fprint(w, respMultiToolCalls(string(enc[1:len(enc)-1])))
					return
				}
				toolResult.Store(string(body))
				fmt.Fprint(w, respText("2", "done"))
			}))
			defer srv.Close()
			fr := &recordingTool{name: "file_read", ro: true}
			mu := &recordingTool{name: "mut_tool"}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			res, err := (&Runner{}).Run(ctx, "acct", Profile{Provider: "openai", BaseURL: srv.URL, Model: "fake", APIKey: "x"}, "test", []*Message{UserMessage("hi")}, []Tool{fr, mu}, 10)
			if err != nil || res == nil || res.Text != "done" {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			if time.Since(start) > 3*time.Second {
				t.Fatalf("alias step too slow")
			}
			if len(fr.args) != 1 || !strings.Contains(fr.args[0], "/tmp/x") {
				t.Fatalf("file_read not executed via alias %q: %v", alias, fr.args)
			}
			if len(mu.args) != 1 {
				t.Fatalf("mut tool not executed: %v", mu.args)
			}
			if body, _ := toolResult.Load().(string); !strings.Contains(body, "file_read-ok") {
				t.Fatalf("alias result not returned to model: %s", body)
			}
		})
	}
}

func TestClassifyModelErrorEmptyChoicesRetryable(t *testing.T) {
	for _, msg := range []string{
		"received empty choices from OpenAI API response",
		"[NodeRunError] received empty choices from OpenAI API response",
		"provider returned empty response",
	} {
		if class, _ := ClassifyModelError(errors.New(msg)); class == ErrorNonRetryable {
			t.Fatalf("%q classified non-retryable", msg)
		}
	}
	if class, _ := ClassifyModelError(errors.New("status code: 401 unauthorized")); class != ErrorNonRetryable {
		t.Fatalf("auth error should stay non-retryable")
	}
}

type scriptedModel struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, call int) (*schema.Message, error)
}

func (s *scriptedModel) Generate(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	return s.fn(ctx, n)
}
func (s *scriptedModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("unused")
}
func (s *scriptedModel) WithTools([]*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return s, nil
}

func fastRetry() RetryConfig {
	return RetryConfig{Sleep: func(context.Context, time.Duration) error { return nil }}
}

func TestRetryingModelRetriesEmptyChoicesBounded(t *testing.T) {
	m := &scriptedModel{fn: func(_ context.Context, n int) (*schema.Message, error) {
		if n == 1 {
			return nil, errors.New("received empty choices from OpenAI API response")
		}
		return schema.AssistantMessage("ok", nil), nil
	}}
	rm := newRetryingChatModel(m, nil, fastRetry())
	out, err := rm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil || out.Content != "ok" || m.calls != 2 {
		t.Fatalf("out=%v err=%v calls=%d", out, err, m.calls)
	}

	always := &scriptedModel{fn: func(context.Context, int) (*schema.Message, error) {
		return nil, errors.New("received empty choices from OpenAI API response")
	}}
	rm = newRetryingChatModel(always, nil, fastRetry())
	if _, err := rm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err == nil {
		t.Fatal("expected error")
	}
	if always.calls != 1+emptyResponseMaxRetries {
		t.Fatalf("empty choices attempts = %d, want %d", always.calls, 1+emptyResponseMaxRetries)
	}
}

func TestPerModelCallTimeoutAbortsHungCallAndRetries(t *testing.T) {
	old := modelCallTimeout
	modelCallTimeout = 150 * time.Millisecond
	defer func() { modelCallTimeout = old }()
	m := &scriptedModel{fn: func(ctx context.Context, n int) (*schema.Message, error) {
		if n == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return schema.AssistantMessage("ok", nil), nil
	}}
	rm := newRetryingChatModel(m, nil, fastRetry())
	start := time.Now()
	out, err := rm.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil || out == nil || out.Content != "ok" {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if time.Since(start) > 3*time.Second || m.calls != 2 {
		t.Fatalf("elapsed=%s calls=%d", time.Since(start), m.calls)
	}
}

func TestPlanExecReturnsPartialResultsOnDeadline(t *testing.T) {
	firstEcho := false
	var mu sync.Mutex
	var reqs []planReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pr := classifyPlanReq(b)
		mu.Lock()
		reqs = append(reqs, pr)
		mu.Unlock()
		if pr.kind == "replan" {
			// Hang until the job deadline expires.
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if s, ok := baseRespond(pr, &firstEcho); ok {
			fmt.Fprint(w, s)
			return
		}
		fmt.Fprint(w, respText("9", `{"action":"continue","reason":"ok","steps":[],"progress":""}`))
	}))
	defer srv.Close()
	var events []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx = WithRunHooks(ctx, &RunHooks{PlanExec: &PlanExecConfig{Enabled: true, UserQuery: "幫我查原因",
		OnPlanEvent: func(_ context.Context, kind, detail string) { events = append(events, kind) }}})
	res, err := (&Runner{}).Run(ctx, "acct1", Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("幫我查原因")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatalf("expected partial result, got error %v; events=%v", err, events)
	}
	if res == nil || !strings.Contains(res.Text, "步驟完成：查到 X") {
		t.Fatalf("partial result missing completed step output: %+v", res)
	}
}
