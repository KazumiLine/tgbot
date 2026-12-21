package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestRetryTransientAndRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`)
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"message":"service overloaded"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"ok","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"recovered"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
	}))
	defer srv.Close()

	var sleeps []time.Duration
	r := &Runner{
		RetryConfig: &RetryConfig{
			MaxRetries:     5,
			InitialBackoff: 100 * time.Millisecond,
			MaxBackoff:     5 * time.Second,
			Sleep: func(ctx context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			},
		},
	}
	out, err := r.Generate(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys", "hi")
	if err != nil {
		t.Fatalf("expected recovery after retries, got err=%v", err)
	}
	if out != "recovered" {
		t.Fatalf("out=%q", out)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 calls, got %d", calls.Load())
	}
	if len(sleeps) != 2 {
		t.Fatalf("expected 2 sleeps, got %v", sleeps)
	}
	if sleeps[0] < 2*time.Second {
		t.Fatalf("expected Retry-After >= 2s on first sleep, got %v", sleeps[0])
	}
}

func TestRetryNonRetryableFailsFast(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"payment_402", http.StatusPaymentRequired, `{"error":{"message":"Insufficient Balance"}}`},
		{"auth_401", http.StatusUnauthorized, `{"error":{"message":"invalid_api_key"}}`},
		{"quota_429", http.StatusTooManyRequests, `{"error":{"message":"insufficient_quota: check billing"}}`},
		{"context_400", http.StatusBadRequest, `{"error":{"message":"maximum context length exceeded"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()

			r := &Runner{
				RetryConfig: &RetryConfig{
					MaxRetries: 6,
					Sleep:      func(ctx context.Context, d time.Duration) error { return nil },
				},
			}
			_, err := r.Generate(context.Background(), "acct1",
				Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
				"sys", "hi")
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected fail-fast (1 call) for %s, got %d", tc.name, calls.Load())
			}
		})
	}
}

func TestOverloadFailoverNotOn429(t *testing.T) {
	// Part 1: 3 consecutive 503 overloads switch to fallback.
	var primaryCalls, fallbackCalls atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"message":"overloaded"}}`)
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"fb","object":"chat.completion","created":1,"model":"fb",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"from-fallback"}}],
			"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	defer fallbackSrv.Close()

	r := &Runner{
		RetryConfig: &RetryConfig{
			MaxRetries:                6,
			OverloadFailoverThreshold: 3,
			Sleep:                     func(ctx context.Context, d time.Duration) error { return nil },
		},
	}
	fb := Profile{Provider: "openai", BaseURL: fallbackSrv.URL + "/v1", Model: "fb", APIKey: "k"}
	out, err := r.Generate(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: primarySrv.URL + "/v1", Model: "pri", APIKey: "k", FallbackProfile: &fb},
		"sys", "hi")
	if err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if out != "from-fallback" {
		t.Fatalf("out=%q", out)
	}
	if primaryCalls.Load() != 3 || fallbackCalls.Load() != 1 {
		t.Fatalf("primary=%d fallback=%d", primaryCalls.Load(), fallbackCalls.Load())
	}

	// Part 2: 429 rate-limits must NOT trigger overload failover.
	var rlPrimary, rlFallback atomic.Int32
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := rlPrimary.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n <= 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limit"}}`)
			return
		}
		fmt.Fprint(w, `{"id":"p","object":"chat.completion","created":1,"model":"pri",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"primary-after-429"}}],
			"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	defer rlSrv.Close()

	rlFbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rlFallback.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer rlFbSrv.Close()

	fb2 := Profile{Provider: "openai", BaseURL: rlFbSrv.URL + "/v1", Model: "fb", APIKey: "k"}
	out2, err := r.Generate(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: rlSrv.URL + "/v1", Model: "pri", APIKey: "k", FallbackProfile: &fb2},
		"sys", "hi")
	if err != nil || out2 != "primary-after-429" {
		t.Fatalf("out2=%q err=%v", out2, err)
	}
	if rlFallback.Load() != 0 {
		t.Fatalf("429 should not failover to fallback, got fallback calls=%d", rlFallback.Load())
	}
}

func TestMidTurnSteeringInjection(t *testing.T) {
	var mu sync.Mutex
	var secondReqBody string
	var calls atomic.Int32
	var steered []SteeringMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if n == 2 {
			mu.Lock()
			secondReqBody = string(raw)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"step1\"}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"handled steering"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer srv.Close()

	// Tool pushes a mid-turn steering message while executing.
	steerTool := &steeringTriggerTool{onRun: func() {
		mu.Lock()
		steered = append(steered, SteeringMessage{Sender: "Alice", Text: "also check B"})
		mu.Unlock()
	}}

	ctx := WithRunHooks(context.Background(), &RunHooks{
		DrainSteering: func() []SteeringMessage {
			mu.Lock()
			defer mu.Unlock()
			out := steered
			steered = nil
			return out
		},
	})
	r := &Runner{}
	res, err := r.Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("check A")},
		[]tool.BaseTool{steerTool}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "handled steering" {
		t.Fatalf("text=%q", res.Text)
	}
	mu.Lock()
	body := secondReqBody
	mu.Unlock()
	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal 2nd req: %v", err)
	}
	last := parsed.Messages[len(parsed.Messages)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "<system-reminder>") || !strings.Contains(last.Content, "Alice: also check B") {
		t.Fatalf("expected steering reminder as last user message, got: %+v", last)
	}
}

type steeringTriggerTool struct{ onRun func() }

func (s *steeringTriggerTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "echo", Desc: "echo"}, nil
}
func (s *steeringTriggerTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	if s.onRun != nil {
		s.onRun()
	}
	return "ok", nil
}

func TestUnknownToolHandlerRefusesWithoutAborting(t *testing.T) {
	var calls atomic.Int32
	var secondBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if n == 2 {
			secondBody = string(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"ghost_tool","arguments":"{}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok I will use search_tools"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`)
	}))
	defer srv.Close()

	r := &Runner{}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("do something")},
		[]tool.BaseTool{echoTool{}}, 5)
	if err != nil {
		t.Fatalf("expected unknown tool to be refused without aborting, got err=%v", err)
	}
	if !strings.Contains(res.Text, "search_tools") {
		t.Fatalf("unexpected text=%q", res.Text)
	}
	if !strings.Contains(secondBody, "Refused: you hold no tool named") || !strings.Contains(secondBody, "ghost_tool") {
		t.Fatalf("expected refusal message in 2nd request, got: %s", secondBody)
	}
}
