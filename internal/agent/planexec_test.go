package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

func respText(id, text string) string {
	b, _ := json.Marshal(text)
	return fmt.Sprintf(`{"id":%q,"object":"chat.completion","created":1,"model":"fake",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":%s}}],
		"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`, id, b)
}

func respToolCall(id, name, args string) string {
	b, _ := json.Marshal(args)
	return fmt.Sprintf(`{"id":%q,"object":"chat.completion","created":1,"model":"fake",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
		"tool_calls":[{"id":"call_%s","type":"function","function":{"name":%q,"arguments":%s}}]}}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, id, id, name, b)
}

// reqInfo returns the tool names offered in a chat completion request and
// whether the system prompt carries the plan-decision guide.
func reqInfo(r *http.Request) (tools []string, hasGuide bool) {
	var body struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	for _, t := range body.Tools {
		tools = append(tools, t.Function.Name)
	}
	for _, m := range body.Messages {
		if strings.Contains(string(m.Content), "plan-decision") {
			hasGuide = true
		}
	}
	return tools, hasGuide
}

func hasTool(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func TestPlanExecuteShortSkipsPlanning(t *testing.T) {
	var calls int
	var mu sync.Mutex
	var offered []string
	var guide bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		offered, guide = reqInfo(r)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, respText("1", "早安！"))
	}))
	defer srv.Close()

	var events []string
	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{
			Enabled:   true,
			UserQuery: "早安",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind+":"+detail)
			},
		},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("早安")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "早安！" {
		t.Fatalf("got %q", res.Text)
	}
	if calls != 1 {
		t.Fatalf("direct reply should be a single ReAct pass with no planner call, got %d calls", calls)
	}
	if !hasTool(offered, "submit_plan") || !hasTool(offered, "echo") || !guide {
		t.Fatalf("initial pass should offer submit_plan alongside normal tools with the decision guide; tools=%v guide=%v", offered, guide)
	}
	if len(events) == 0 || events[0] != "plan_skip:reason=direct_reply" {
		t.Fatalf("expected direct reply event, got %v", events)
	}
}

func TestPlanExecuteCursorHandoffBypassesPlanning(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, respToolCall("1", "echo", `{"text":"sql_done"}`))
			return
		}
		fmt.Fprint(w, respText("2", "已交給 Cursor 跑完。"))
	}))
	defer srv.Close()

	var events []string
	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{
			Enabled:   true,
			UserQuery: "你幫我跑SQL指令把 NP13 改成傳統桌",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind+":"+detail)
			},
		},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("你幫我跑SQL指令把 NP13 改成傳統桌")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || res.ToolCalls != 1 || res.Text != "已交給 Cursor 跑完。" {
		t.Fatalf("expected one ReAct pass with the handoff tool (2 calls, 1 tool call), got calls=%d toolCalls=%d text=%q", calls, res.ToolCalls, res.Text)
	}
	if len(events) == 0 || events[0] != "plan_skip:reason=direct_reply" {
		t.Fatalf("expected direct reply for Cursor handoff, got %v", events)
	}
}

// Malformed submit_plan arguments fall back to a plain ReAct reply.
func TestPlanExecuteMalformedPlanFallsBack(t *testing.T) {
	var calls int
	var mu sync.Mutex
	var secondTools []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		if n == 2 {
			secondTools, _ = reqInfo(r)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, respToolCall("1", "submit_plan", `{"steps": "not json", "ack":`))
			return
		}
		fmt.Fprint(w, respText("2", "服務正常。"))
	}))
	defer srv.Close()

	var events []string
	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{
			Enabled:   true,
			UserQuery: "服務還好嗎",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind+":"+detail)
			},
		},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("服務還好嗎")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "服務正常。" || calls != 2 {
		t.Fatalf("malformed plan should fall back to direct reply, calls=%d text=%q", calls, res.Text)
	}
	if hasTool(secondTools, "submit_plan") {
		t.Fatalf("fallback pass must not offer submit_plan, got %v", secondTools)
	}
	if len(events) == 0 || events[0] != "plan_fallback:reason=malformed_submit_plan" {
		t.Fatalf("expected malformed fallback event, got %v", events)
	}
}

// A plan written as reply text is treated as a plan signal; plan JSON is
// never returned to the user. Here it has a single step, so it falls back.
func TestPlanExecuteTextualPlanNotLeaked(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			fmt.Fprint(w, respText("1", "```json\n{\"mode\":\"plan\",\"steps\":[\"只有一步\"]}\n```"))
			return
		}
		fmt.Fprint(w, respText("2", "查好了，沒問題。"))
	}))
	defer srv.Close()

	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{Enabled: true, UserQuery: "查一下"},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("查一下")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "查好了，沒問題。" || calls != 2 {
		t.Fatalf("plan JSON text must not leak; calls=%d text=%q", calls, res.Text)
	}
}

func TestPlanExecutePlansExecutesAndReplansOnFailure(t *testing.T) {
	var calls int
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
		case 1: // Initial ReAct pass: model decides to submit a plan
			fmt.Fprint(w, respToolCall("1", "submit_plan", `{"ack":"我幫你查一下 log 跟服務狀態","steps":["查應用程式 log","查資料庫狀態"]}`))
		case 2: // Step 1 ReAct: calls echo tool
			fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"log_empty\"}"}}]}}],
				"usage":{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50}}`)
		case 3: // Step 1 ReAct finish: unexpected result (log empty)
			fmt.Fprint(w, `{"id":"3","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"應用程式 log 沒有紀錄，疑似進程被外部重啟。"}}],
				"usage":{"prompt_tokens":50,"completion_tokens":15,"total_tokens":65}}`)
		case 4: // Replanner: revises remaining steps
			fmt.Fprint(w, `{"id":"4","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant",
				"content":"{\"action\":\"replan\",\"reason\":\"log 無紀錄，改查 watchdog\",\"steps\":[\"查 watchdog 與 systemd 狀態\"],\"progress\":\"log 沒看到異常，改查一下 watchdog\"}"}}],
				"usage":{"prompt_tokens":60,"completion_tokens":25,"total_tokens":85}}`)
		case 5: // Revised Step 2 ReAct: calls echo tool
			fmt.Fprint(w, `{"id":"5","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c2","type":"function","function":{"name":"echo","arguments":"{\"text\":\"watchdog_restarted\"}"}}]}}],
				"usage":{"prompt_tokens":45,"completion_tokens":10,"total_tokens":55}}`)
		case 6: // Revised Step 2 ReAct finish
			fmt.Fprint(w, `{"id":"6","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"確認是 watchdog 兩分鐘檢查失敗觸發重啟，目前服務已恢復。"}}],
				"usage":{"prompt_tokens":55,"completion_tokens":18,"total_tokens":73}}`)
		case 7: // Final synthesis
			fmt.Fprint(w, `{"id":"7","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"剛才是 watchdog 檢查異常觸發重啟，現在已經恢復正常了。"}}],
				"usage":{"prompt_tokens":70,"completion_tokens":20,"total_tokens":90}}`)
		default:
			t.Errorf("unexpected extra model call %d", n)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	var events []string
	var progress []string
	var usageSum Usage
	runner := &Runner{
		OnUsage: func(_ string, _ Profile, u Usage) {
			usageSum.Prompt += u.Prompt
			usageSum.Completion += u.Completion
		},
	}
	ctx := WithRunHooks(context.Background(), &RunHooks{
		OnProgressText: func(_ context.Context, text string) {
			progress = append(progress, text)
		},
		PlanExec: &PlanExecConfig{
			Enabled:   true,
			UserQuery: "為什麼剛剛服務斷線了？幫我查 log 跟資料庫狀態",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind)
			},
		},
	})
	res, err := runner.Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("為什麼剛剛服務斷線了？幫我查 log 跟資料庫狀態")},
		[]tool.BaseTool{echoTool{}}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "剛才是 watchdog 檢查異常觸發重啟，現在已經恢復正常了。" {
		t.Fatalf("unexpected final text: %q", res.Text)
	}
	if res.ToolCalls != 2 {
		t.Fatalf("expected 2 tool calls across steps, got %d", res.ToolCalls)
	}
	if calls != 7 {
		t.Fatalf("expected 7 model calls (plan+step1(2)+replan+step2(2)+synth), got %d", calls)
	}
	if usageSum.Prompt != res.Usage.Prompt || usageSum.Completion != res.Usage.Completion {
		t.Fatalf("usage accounting mismatch: OnUsage=%+v Result.Usage=%+v", usageSum, res.Usage)
	}
	wantEvents := []string{"plan_created", "plan_step_start", "plan_step_end", "plan_replan", "plan_step_start", "plan_step_end", "plan_finish"}
	if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if len(progress) < 2 || progress[0] != "我幫你查一下 log 跟服務狀態" {
		t.Fatalf("unexpected progress sequence: %v", progress)
	}
}

func TestPlanExecuteEarlyExitOnCursorOutcome(t *testing.T) {
	var calls int
	var mu sync.Mutex
	cursorRan := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1: // Initial ReAct pass: model submits a plan
			fmt.Fprint(w, respToolCall("1", "submit_plan", `{"ack":"我看一下","steps":["步驟1","步驟2"]}`))
		case 2: // Step 1 hands off to cursor_task
			cursorRan = true
			fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已交給 Cursor"}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
		default:
			t.Errorf("should have exited after step 1 cursor handoff, got call %d", n)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{
			Enabled:          true,
			UserQuery:        "為什麼桌台設定不同步？幫我查一下原因並比對狀態",
			HasCursorOutcome: func() bool { return cursorRan },
		},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("為什麼桌台設定不同步？幫我查一下原因並比對狀態")},
		[]tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || res.Text != "已交給 Cursor" {
		t.Fatalf("expected early exit after step 1, calls=%d text=%q", calls, res.Text)
	}
}

// A plan written as reply text (instead of a submit_plan call) with 2+
// steps enters plan execution; the JSON is never returned.
func TestPlanExecuteTextualPlanEntersPlanExecution(t *testing.T) {
	var calls int
	var mu sync.Mutex
	var stepTools [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		if n >= 2 {
			tl, _ := reqInfo(r)
			stepTools = append(stepTools, tl)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			fmt.Fprint(w, respText("1", "{\"mode\":\"plan\",\"ack\":\"我查一下\",\"steps\":[\"查 log\",\"查服務狀態\"]}"))
		case 2:
			fmt.Fprint(w, respText("2", "log 正常"))
		case 3:
			fmt.Fprint(w, respText("3", "{\"action\":\"continue\",\"reason\":\"ok\",\"steps\":[],\"progress\":\"\"}"))
		case 4:
			fmt.Fprint(w, respText("4", "服務正常"))
		case 5:
			fmt.Fprint(w, respText("5", "查過了，都正常。"))
		default:
			t.Errorf("unexpected extra model call %d", n)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	var events []string
	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{
			Enabled:   true,
			UserQuery: "幫我查為什麼服務怪怪的",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind)
			},
		},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("幫我查為什麼服務怪怪的")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "查過了，都正常。" {
		t.Fatalf("unexpected final text %q (calls=%d events=%v)", res.Text, calls, events)
	}
	if !strings.Contains(strings.Join(events, ","), "plan_created") {
		t.Fatalf("textual plan should enter plan execution, events=%v", events)
	}
	for i, tl := range stepTools {
		if hasTool(tl, "submit_plan") {
			t.Fatalf("request %d after the initial pass offered submit_plan: %v", i+2, tl)
		}
	}
}
