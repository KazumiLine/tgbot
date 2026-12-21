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

type roBarrierTool struct {
	name    string
	started atomic.Int32
	target  int32
	ready   chan struct{}
	once    sync.Once
}

func (b *roBarrierTool) IsReadOnly() bool { return true }
func (b *roBarrierTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: b.name, Desc: "read-only barrier"}, nil
}
func (b *roBarrierTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	if b.started.Add(1) >= b.target {
		b.once.Do(func() { close(b.ready) })
	}
	select {
	case <-b.ready:
		return "ok:" + args, nil
	case <-time.After(2 * time.Second):
		return "", fmt.Errorf("read-only tools did not execute concurrently")
	}
}

type mutatingOrderTool struct {
	name     string
	mu       sync.Mutex
	inFlight int
	overlap  bool
	order    []string
}

func (m *mutatingOrderTool) IsReadOnly() bool { return false }
func (m *mutatingOrderTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: m.name, Desc: "mutating"}, nil
}
func (m *mutatingOrderTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	m.mu.Lock()
	m.inFlight++
	if m.inFlight > 1 {
		m.overlap = true
	}
	m.order = append(m.order, args)
	m.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	m.mu.Lock()
	m.inFlight--
	m.mu.Unlock()
	return "mut:" + args, nil
}

func TestParallelReadOnlyAndSequentialMutatingTools(t *testing.T) {
	// Part 1: 3 read-only calls in one step MUST overlap concurrently.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[
					{"id":"r1","type":"function","function":{"name":"ro_read","arguments":"{\"id\":1}"}},
					{"id":"r2","type":"function","function":{"name":"ro_read","arguments":"{\"id\":2}"}},
					{"id":"r3","type":"function","function":{"name":"ro_read","arguments":"{\"id\":3}"}}
				]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"parallel ok"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer srv.Close()

	ro := &roBarrierTool{name: "ro_read", target: 3, ready: make(chan struct{})}
	r := &Runner{}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("read 3")},
		[]tool.BaseTool{ro}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "parallel ok" {
		t.Fatalf("text=%q", res.Text)
	}

	// Part 2: Mutating calls in one step MUST run strictly sequentially in order.
	var calls2 atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls2.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[
					{"id":"m1","type":"function","function":{"name":"mut_write","arguments":"{\"seq\":1}"}},
					{"id":"m2","type":"function","function":{"name":"mut_write","arguments":"{\"seq\":2}"}},
					{"id":"m3","type":"function","function":{"name":"mut_write","arguments":"{\"seq\":3}"}}
				]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"seq ok"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer srv2.Close()

	mut := &mutatingOrderTool{name: "mut_write"}
	res2, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv2.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("write 3")},
		[]tool.BaseTool{mut}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Text != "seq ok" {
		t.Fatalf("text=%q", res2.Text)
	}
	if mut.overlap {
		t.Fatal("mutating tools overlapped; expected strict sequential execution")
	}
	wantOrder := []string{`{"seq":1}`, `{"seq":2}`, `{"seq":3}`}
	if strings.Join(mut.order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("order=%v want %v", mut.order, wantOrder)
	}
}

type fakeBashTool struct {
	executed atomic.Int32
}

func (f *fakeBashTool) IsReadOnly() bool { return false }
func (f *fakeBashTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "bash", Desc: "fake bash"}, nil
}
func (f *fakeBashTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	n := f.executed.Add(1)
	if n == 1 {
		return "[tool error: exit status 1]", nil
	}
	return "should not run", nil
}

func TestBashShortCircuitInSameStep(t *testing.T) {
	var calls atomic.Int32
	var secondReqBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		if n == 2 {
			secondReqBody = string(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[
					{"id":"b1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"false\"}"}},
					{"id":"b2","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo danger\"}"}}
				]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"saw short circuit"}}],
			"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer srv.Close()

	fb := &fakeBashTool{}
	r := &Runner{}
	res, err := r.Run(context.Background(), "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "k"},
		"sys",
		[]*schema.Message{schema.UserMessage("run 2 cmds")},
		[]tool.BaseTool{fb}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "saw short circuit" {
		t.Fatalf("text=%q", res.Text)
	}
	if fb.executed.Load() != 1 {
		t.Fatalf("expected 2nd bash call to be skipped, executed=%d", fb.executed.Load())
	}
	if !strings.Contains(secondReqBody, bashShortCircuitMsg) {
		t.Fatalf("expected short-circuit notice in 2nd request, got: %s", secondReqBody)
	}
}
