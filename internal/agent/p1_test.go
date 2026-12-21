package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func TestGracefulFinishOnMaxIterations(t *testing.T) {
	var calls atomic.Int32
	var toollessCallSeen atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body struct {
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if len(body.Tools) == 0 {
			toollessCallSeen.Store(true)
			fmt.Fprint(w, `{"id":"final","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"summary from gathered data"}}],
				"usage":{"prompt_tokens":30,"completion_tokens":10,"total_tokens":40}}`)
			return
		}
		fmt.Fprintf(w, `{"id":"c%d","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
			"tool_calls":[{"id":"tc%d","type":"function","function":{"name":"echo","arguments":"{\"step\":%d}"}}]}}],
			"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`, n, n, n)
	}))
	defer srv.Close()

	var events []string
	r := &Runner{Sink: sinkFunc(func(accountID, kind, detail string) {
		events = append(events, kind+":"+detail)
	})}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("investigate")},
		[]tool.BaseTool{echoTool{}}, 3)
	if err != nil {
		t.Fatalf("expected graceful finish instead of ErrExceedMaxIterations, got err=%v", err)
	}
	if !toollessCallSeen.Load() {
		t.Fatal("expected final model call to have no tools")
	}
	if res.Text != "summary from gathered data" {
		t.Fatalf("unexpected text=%q", res.Text)
	}
	if res.StopReason != "step_limit" {
		t.Fatalf("expected StopReason=step_limit, got %q", res.StopReason)
	}
	if !strings.Contains(strings.Join(events, ","), "graceful_wrapup") {
		t.Fatalf("expected graceful_wrapup event, got %v", events)
	}
}

func TestOutputTruncationTextContinuation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"Part 1. "}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		case 2:
			fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"Part 2. "}}],
				"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`)
		default:
			fmt.Fprint(w, `{"id":"3","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Part 3."}}],
				"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`)
		}
	}))
	defer srv.Close()

	r := &Runner{}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("write long")},
		nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Part 1. Part 2. Part 3." {
		t.Fatalf("expected stitched text, got %q", res.Text)
	}
	if res.Usage.Completion != 15 {
		t.Fatalf("expected summed completion tokens=15, got %+v", res.Usage)
	}
}

func TestOutputTruncationToolCallNotExecuted(t *testing.T) {
	var calls atomic.Int32
	var toolExecuted atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"cut"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answered safely"}}],
			"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`)
	}))
	defer srv.Close()

	spy := &steeringTriggerTool{onRun: func() { toolExecuted.Add(1) }}
	r := &Runner{}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("go")},
		[]tool.BaseTool{spy}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if toolExecuted.Load() != 0 {
		t.Fatalf("truncated tool call must NOT execute, executed=%d", toolExecuted.Load())
	}
	if res.Text != "answered safely" {
		t.Fatalf("text=%q", res.Text)
	}
}

func TestLoopGuardForcedWrapUp(t *testing.T) {
	var calls atomic.Int32
	var stopTriggered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body struct {
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		if len(body.Tools) != 0 {
			t.Errorf("expected tool-less call on forced wrap-up, got %d tools", len(body.Tools))
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"wrapped up"}}],
			"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`)
	}))
	defer srv.Close()

	spy := &steeringTriggerTool{onRun: func() { stopTriggered.Store(true) }}
	ctx := WithRunHooks(context.Background(), &RunHooks{
		CheckLoopStop: func() string {
			if stopTriggered.Load() {
				return "no_progress"
			}
			return ""
		},
	})
	r := &Runner{}
	res, err := r.Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("go")},
		[]tool.BaseTool{spy}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.StopReason != "no_progress" || res.Text != "wrapped up" {
		t.Fatalf("res=%+v", res)
	}
}

func TestTieredContextManagementAndDeepSeekThreshold(t *testing.T) {
	if got := contextBudgetThreshold(100000, "deepseek-chat"); got != 92000 {
		t.Fatalf("deepseek threshold=%d want 92000", got)
	}
	if got := contextBudgetThreshold(100000, "gpt-4o"); got != 80000 {
		t.Fatalf("gpt-4o threshold=%d want 80000", got)
	}

	longBody := strings.Repeat("A", 500) + " result_id=res_12345"
	msgs := []*schema.Message{schema.SystemMessage("sys"), schema.UserMessage("hi")}
	for i := 0; i < 6; i++ {
		msgs = append(msgs, schema.ToolMessage(fmt.Sprintf("tool-%d: %s", i, longBody), fmt.Sprintf("id%d", i)))
	}
	evicted, saved := evictOlderToolResults(msgs, 4)
	if evicted != 2 || saved <= 0 {
		t.Fatalf("expected 2 older tool results evicted, got evicted=%d saved=%d", evicted, saved)
	}
	if !strings.Contains(msgs[2].Content, evictedMarker) || !strings.Contains(msgs[2].Content, "result_id=res_12345") {
		t.Fatalf("older tool result not evicted with result_id: %q", msgs[2].Content)
	}
	if strings.Contains(msgs[4].Content, evictedMarker) {
		t.Fatalf("recent tool result should remain intact: %q", msgs[4].Content)
	}

	var sumCalls int
	cache := &tier2SummaryCache{}
	longMsgs := []*schema.Message{schema.SystemMessage("sys")}
	for i := 0; i < 12; i++ {
		longMsgs = append(longMsgs, schema.UserMessage(fmt.Sprintf("turn %d content", i)))
	}
	sumFn := func(ctx context.Context, text string) (string, error) {
		sumCalls++
		return "CACHED_SUMMARY_V1", nil
	}
	out1, ok1 := summarizeOlderDialogue(context.Background(), longMsgs, cache, sumFn)
	out2, ok2 := summarizeOlderDialogue(context.Background(), longMsgs, cache, sumFn)
	if !ok1 || !ok2 || sumCalls != 1 {
		t.Fatalf("expected cached summary reuse (sumCalls=1), got ok1=%v ok2=%v sumCalls=%d", ok1, ok2, sumCalls)
	}
	if out1[1].Content != out2[1].Content || !strings.Contains(out1[1].Content, "CACHED_SUMMARY_V1") {
		t.Fatalf("summary mismatch: %q vs %q", out1[1].Content, out2[1].Content)
	}
}
