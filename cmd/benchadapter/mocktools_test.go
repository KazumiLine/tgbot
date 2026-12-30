package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"

	"tgagent/internal/agent"
)

// callTool invokes one named mock tool through the Eino interface,
// exactly as the agent runner would. Tools are rebuilt per call
// (as the pipeline holds one fixed list), but they share w's state.
func callTool(t *testing.T, tools []agent.Tool, name, argsJSON string) string {
	t.Helper()
	for _, tl := range tools {
		info, err := tl.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if info.Name != name {
			continue
		}
		inv, ok := tl.(tool.InvokableTool)
		if !ok {
			t.Fatalf("tool %s is not invokable", name)
		}
		out, err := inv.InvokableRun(context.Background(), argsJSON)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	t.Fatalf("tool %s not found", name)
	return ""
}

func TestMockWorldCalc(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()
	cases := []struct{ args, want string }{
		{`{"op":"add","a":2,"b":3}`, `{"result":5}`},
		{`{"op":"sub","a":2,"b":3}`, `{"result":-1}`},
		{`{"op":"mul","a":2.5,"b":4}`, `{"result":10}`},
		{`{"op":"div","a":7,"b":2}`, `{"result":3.5}`},
		{`{"op":"div","a":1,"b":0}`, `{"error":"division_by_zero"}`},
	}
	for _, c := range cases {
		if got := callTool(t, tools, "calc", c.args); got != c.want {
			t.Errorf("calc %s = %s, want %s", c.args, got, c.want)
		}
	}
}

func TestMockWorldDBLookup(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()
	cases := []struct{ args, want string }{
		{`{"table":"products","key":"P-103"}`,
			`{"key":"P-103","name":"monitor","price":5490,"stock":7}`},
		{`{"table":"employees","key":"E-01"}`,
			`{"key":"E-01","name":"Ann","dept":"eng","level":5}`},
		{`{"table":"cities","key":"Taipei"}`,
			`{"key":"Taipei","region":"north","population":2640000}`},
		{`{"table":"products","key":"P-999"}`,
			`{"error":"not_found","table":"products","key":"P-999"}`},
		{`{"table":"cities","key":"Nowhere"}`,
			`{"error":"not_found","table":"cities","key":"Nowhere"}`},
	}
	for _, c := range cases {
		if got := callTool(t, tools, "db_lookup", c.args); got != c.want {
			t.Errorf("db_lookup %s = %s, want %s", c.args, got, c.want)
		}
	}
}

func TestMockWorldKV(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()
	// Seeded initial values.
	if got := callTool(t, tools, "kv_get", `{"key":"config:region"}`); got != `{"key":"config:region","value":"north"}` {
		t.Errorf("initial kv_get = %s", got)
	}
	if got := callTool(t, tools, "kv_get", `{"key":"config:limit"}`); got != `{"key":"config:limit","value":"50"}` {
		t.Errorf("initial kv_get = %s", got)
	}
	if got := callTool(t, tools, "kv_get", `{"key":"missing"}`); got != `{"error":"not_found","key":"missing"}` {
		t.Errorf("kv_get missing = %s", got)
	}
	if got := callTool(t, tools, "kv_set", `{"key":"config:region","value":"south"}`); got != `{"ok":true,"key":"config:region","value":"south"}` {
		t.Errorf("kv_set = %s", got)
	}
	// A fresh tool list over the same world sees the write
	// (state persists across prompts within the process).
	if got := callTool(t, w.tools(), "kv_get", `{"key":"config:region"}`); got != `{"key":"config:region","value":"south"}` {
		t.Errorf("kv_get after set = %s", got)
	}
}

func TestMockWorldOrders(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()

	// Unknown item: no order, and no id consumed.
	if got := callTool(t, tools, "order_create", `{"item":"P-999","qty":1}`); got != `{"error":"not_found","item":"P-999"}` {
		t.Errorf("order_create unknown = %s", got)
	}
	want1 := `{"order_id":"ORD-001","item":"P-102","qty":3,"unit_price":590,"total":1770,"status":"created"}`
	if got := callTool(t, tools, "order_create", `{"item":"P-102","qty":3}`); got != want1 {
		t.Errorf("order_create = %s, want %s", got, want1)
	}
	// Repeating the identical call really creates a second order
	// (auditable side effect, no idempotency masking).
	want2 := `{"order_id":"ORD-002","item":"P-102","qty":3,"unit_price":590,"total":1770,"status":"created"}`
	if got := callTool(t, tools, "order_create", `{"item":"P-102","qty":3}`); got != want2 {
		t.Errorf("duplicate order_create = %s, want %s", got, want2)
	}
	if got := callTool(t, tools, "order_get", `{"order_id":"ORD-001"}`); got != want1 {
		t.Errorf("order_get = %s, want %s", got, want1)
	}
	if got := callTool(t, tools, "order_get", `{"order_id":"ORD-999"}`); got != `{"error":"not_found","order_id":"ORD-999"}` {
		t.Errorf("order_get missing = %s", got)
	}
	wantCancelled := `{"order_id":"ORD-001","item":"P-102","qty":3,"unit_price":590,"total":1770,"status":"cancelled"}`
	if got := callTool(t, tools, "order_cancel", `{"order_id":"ORD-001"}`); got != wantCancelled {
		t.Errorf("order_cancel = %s, want %s", got, wantCancelled)
	}
	if got := callTool(t, tools, "order_get", `{"order_id":"ORD-001"}`); got != wantCancelled {
		t.Errorf("order_get after cancel = %s", got)
	}
	if got := callTool(t, tools, "order_cancel", `{"order_id":"ORD-001"}`); got != `{"error":"already_cancelled","order_id":"ORD-001"}` {
		t.Errorf("re-cancel = %s", got)
	}
	if got := callTool(t, tools, "order_cancel", `{"order_id":"ORD-999"}`); got != `{"error":"not_found","order_id":"ORD-999"}` {
		t.Errorf("cancel missing = %s", got)
	}
	// The other order is untouched.
	if got := callTool(t, tools, "order_get", `{"order_id":"ORD-002"}`); got != want2 {
		t.Errorf("ORD-002 = %s, want %s", got, want2)
	}
}

func TestMockWorldToolLog(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()
	w.beginTurn()
	callTool(t, tools, "kv_set", `{"key":"k","value":"v"}`)
	callTool(t, tools, "calc", `{"op":"add","a":1,"b":2}`)
	log := w.turnLog()
	if len(log) != 2 {
		t.Fatalf("tool_log len = %d, want 2: %+v", len(log), log)
	}
	if log[0].Tool != "kv_set" || log[0].Args["key"] != "k" ||
		log[0].Result != `{"ok":true,"key":"k","value":"v"}` {
		t.Errorf("log[0] = %+v", log[0])
	}
	if log[1].Tool != "calc" || log[1].Args["a"] != float64(1) ||
		log[1].Result != `{"result":3}` {
		t.Errorf("log[1] = %+v", log[1])
	}
	// Next turn starts empty but non-nil.
	w.beginTurn()
	if log := w.turnLog(); log == nil || len(log) != 0 {
		t.Errorf("empty turn log = %+v, want []", log)
	}
}

// toolCallingRunner simulates a model that calls one mock tool per
// prompt: kv_set on the first, kv_get on the second.
type toolCallingRunner struct {
	calls     int
	toolNames [][]string
}

func (r *toolCallingRunner) Run(ctx context.Context, _ string, _ agent.Profile,
	_ string, _ []*agent.Message, toolList []agent.Tool, _ int) (*agent.Result, error) {
	r.calls++
	var names []string
	byName := map[string]agent.Tool{}
	for _, tl := range toolList {
		info, err := tl.Info(ctx)
		if err != nil {
			return nil, err
		}
		names = append(names, info.Name)
		byName[info.Name] = tl
	}
	r.toolNames = append(r.toolNames, names)
	call := func(name, args string) string {
		out, err := byName[name].(tool.InvokableTool).InvokableRun(ctx, args)
		if err != nil {
			return "err: " + err.Error()
		}
		return out
	}
	switch r.calls {
	case 1:
		return &agent.Result{Text: call("kv_set", `{"key":"greeting","value":"hello"}`),
			ToolCalls: 1}, nil
	case 2:
		return &agent.Result{Text: call("kv_get", `{"key":"greeting"}`),
			ToolCalls: 1}, nil
	default:
		return &agent.Result{Text: "done"}, nil
	}
}

func (r *toolCallingRunner) Generate(context.Context, string, agent.Profile, string, string) (string, error) {
	return "{}", nil
}

func TestBenchMockToolsTrack(t *testing.T) {
	runner := &toolCallingRunner{}
	b, err := newBench(benchConfig{
		BaseURL: "http://localhost.invalid/v1", APIKey: "test-key",
		Model: "test-model", MaxTokens: 1024, DataDir: t.TempDir(),
		MockTools: true,
	}, runner)
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()
	if b.world == nil || b.pipe.DisableTools || len(b.pipe.BenchTools) != 7 {
		t.Fatalf("mock mode not wired: world=%v disable=%v benchTools=%d",
			b.world != nil, b.pipe.DisableTools, len(b.pipe.BenchTools))
	}
	// BenchTools takes priority over DisableTools: even with
	// DisableTools flipped on, exactly the mock tools are offered
	// (never the real registry).
	b.pipe.DisableTools = true

	resp := b.handlePrompt(context.Background(), "set greeting")
	if resp.Error != "" {
		t.Fatalf("error: %s", resp.Error)
	}
	wantNames := "calc,db_lookup,kv_set,kv_get,order_create,order_get,order_cancel"
	if got := strings.Join(runner.toolNames[0], ","); got != wantNames {
		t.Fatalf("offered tools = %s, want %s", got, wantNames)
	}
	if len(resp.ToolLog) != 1 || resp.ToolLog[0].Tool != "kv_set" ||
		resp.ToolLog[0].Args["value"] != "hello" ||
		resp.ToolLog[0].Result != `{"ok":true,"key":"greeting","value":"hello"}` {
		t.Fatalf("tool_log = %+v", resp.ToolLog)
	}

	// Second prompt: kv state persisted across prompts, and the
	// tool_log contains only this prompt's call.
	resp2 := b.handlePrompt(context.Background(), "get greeting")
	if resp2.Error != "" {
		t.Fatalf("error: %s", resp2.Error)
	}
	if len(resp2.ToolLog) != 1 || resp2.ToolLog[0].Tool != "kv_get" ||
		resp2.ToolLog[0].Result != `{"key":"greeting","value":"hello"}` {
		t.Fatalf("tool_log turn2 = %+v", resp2.ToolLog)
	}

	// Third prompt makes no tool call: tool_log is an empty array
	// in JSON, not null.
	resp3 := b.handlePrompt(context.Background(), "nothing")
	raw, err := json.Marshal(resp3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"tool_log":[]`) {
		t.Fatalf("tool_log must marshal as []: %s", raw)
	}
}

func TestBenchTextTrackHasNoToolsOrLog(t *testing.T) {
	fake := &fakeRunner{}
	b, err := newBench(benchConfig{
		BaseURL: "http://localhost.invalid/v1", APIKey: "test-key",
		Model: "test-model", MaxTokens: 1024, DataDir: t.TempDir(),
	}, fake)
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()
	if b.world != nil || !b.pipe.DisableTools || b.pipe.BenchTools != nil {
		t.Fatalf("text track must stay tool-free: world=%v disable=%v benchTools=%v",
			b.world != nil, b.pipe.DisableTools, b.pipe.BenchTools)
	}
	resp := b.handlePrompt(context.Background(), "你好")
	if len(fake.toolCounts) != 1 || fake.toolCounts[0] != 0 {
		t.Fatalf("tools must be disabled, got %v", fake.toolCounts)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"tool_log":[]`) {
		t.Fatalf("tool_log must marshal as []: %s", raw)
	}
}

func TestConfigFromEnvMockTools(t *testing.T) {
	t.Setenv("BENCH_BASE_URL", "http://localhost.invalid/v1")
	t.Setenv("BENCH_API_KEY", "test-key")
	t.Setenv("BENCH_MODEL", "test-model")
	t.Setenv("BENCH_MOCK_TOOLS", "1")
	cfg, err := configFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MockTools {
		t.Fatal("BENCH_MOCK_TOOLS=1 must enable MockTools")
	}
	t.Setenv("BENCH_MOCK_TOOLS", "")
	cfg, err = configFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MockTools {
		t.Fatal("unset BENCH_MOCK_TOOLS must keep text track")
	}
}

// Tag-wrapped arguments (xKiro artifact) must resolve to the values
// the model meant, including numeric parameters arriving as tagged
// strings.
func TestMockWorldTaggedArgs(t *testing.T) {
	w := newMockWorld()
	tools := w.tools()
	if got := callTool(t, tools, "db_lookup",
		`{"table":"<products#873222df>","key":"<P-106#873222df>"}`); got != `{"key":"P-106","name":"headset","price":1790,"stock":21}` {
		t.Errorf("tagged db_lookup = %s", got)
	}
	if got := callTool(t, tools, "calc",
		`{"op":"<value#abcd1234>add</value#abcd1234>","a":"<3#abcd1234>","b":4}`); got != `{"result":7}` {
		t.Errorf("tagged calc = %s", got)
	}
	if got := callTool(t, tools, "kv_set",
		`{"key":"<project:owner#3a1d13bd>","value":"<team-beta#3a1d13bd>"}`); got != `{"ok":true,"key":"project:owner","value":"team-beta"}` {
		t.Errorf("tagged kv_set = %s", got)
	}
	if got := callTool(t, tools, "kv_get", `{"key":"project:owner"}`); got != `{"key":"project:owner","value":"team-beta"}` {
		t.Errorf("kv_get after tagged set = %s", got)
	}
	if got := callTool(t, tools, "order_create",
		`{"item":"<P-102>","qty":"<2#abcd1234>"}`); got != `{"order_id":"ORD-001","item":"P-102","qty":2,"unit_price":590,"total":1180,"status":"created"}` {
		t.Errorf("tagged order_create = %s", got)
	}
}
