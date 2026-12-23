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

func TestShouldPlanGate(t *testing.T) {
	tools := []Tool{echoTool{}}
	cases := []struct {
		name       string
		query      string
		tools      []Tool
		wantPlan   bool
		wantReason string
	}{
		{"no_tools", "為什麼服務壞了？幫我排查 log 跟 DB", nil, false, "no_tools"},
		{"short_chat_ok", "好", tools, false, "short_chat"},
		{"short_chat_greeting", "早安，今天還好嗎", tools, false, "short_chat"},
		{"simple_lookup", "幫我查一下 NP13 現在的桌台狀態", tools, false, "simple_request"},
		{"cursor_sql", "你幫我跑SQL指令", tools, false, "cursor_handoff"},
		{"cursor_db_write", "幫我寫入資料庫把 NP13 改成傳統桌", tools, false, "cursor_handoff"},
		{"cursor_code_fix", "幫我修一下登入頁面的 bug", tools, false, "cursor_handoff"},
		{"cursor_file_edit", "幫我修改檔案把 timeout 改大一點", tools, false, "cursor_handoff"},
		{"cursor_explicit", "呼叫 cursor 處理這個問題", tools, false, "cursor_handoff"},
		{"multi_step_diag", "為什麼剛剛那局沒結算？幫我查一下 log、資料庫跟服務狀態", tools, true, "diagnostic_or_analysis"},
		{"multi_step_connectors", "先幫我查近 24 小時的錯誤 log，再比對資料庫裡的桌台狀態", tools, true, "diagnostic_or_analysis"},
		{"multi_step_seq", "先看服務狀態，然後確認今天的連線數", tools, true, "multi_step_connectors"},
		{"multi_item_list", "請幫我確認下面三件事：\n1. 服務是否健康\n2. 近一小時錯誤數", tools, true, "multi_item_list"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := ShouldPlan(tc.query, tc.tools)
			if got != tc.wantPlan {
				t.Fatalf("ShouldPlan(%q) = (%v, %q), want (%v, %q)", tc.query, got, reason, tc.wantPlan, tc.wantReason)
			}
			if tc.wantReason != "" && reason != tc.wantReason {
				t.Fatalf("ShouldPlan(%q) reason = %q, want %q", tc.query, reason, tc.wantReason)
			}
		})
	}
}

func TestPlanExecuteShortSkipsPlanning(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"早安！"}}],
			"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`)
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
		t.Fatalf("short chat should make 1 model call (no planner), got %d", calls)
	}
	if len(events) == 0 || !strings.HasPrefix(events[0], "plan_skip:") {
		t.Fatalf("expected plan_skip event, got %v", events)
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
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"",
				"tool_calls":[{"id":"c1","type":"function","function":{"name":"echo","arguments":"{\"text\":\"sql_done\"}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		fmt.Fprint(w, `{"id":"2","object":"chat.completion","created":1,"model":"fake",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已交給 Cursor 跑完。"}}],
			"usage":{"prompt_tokens":15,"completion_tokens":5,"total_tokens":20}}`)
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
	if calls != 2 || res.ToolCalls != 1 {
		t.Fatalf("expected direct ReAct (2 calls, 1 tool call, 0 planner calls), got calls=%d toolCalls=%d", calls, res.ToolCalls)
	}
	if len(events) == 0 || events[0] != "plan_skip:reason=cursor_handoff" {
		t.Fatalf("expected plan_skip:reason=cursor_handoff, got %v", events)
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
		case 1: // Planner
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant",
				"content":"{\"mode\":\"plan\",\"ack\":\"我幫你查一下 log 跟服務狀態\",\"steps\":[\"查應用程式 log\",\"查資料庫狀態\"]}"}}],
				"usage":{"prompt_tokens":30,"completion_tokens":20,"total_tokens":50}}`)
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
		case 1: // Planner
			fmt.Fprint(w, `{"id":"1","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant",
				"content":"{\"mode\":\"plan\",\"ack\":\"我看一下\",\"steps\":[\"步驟1\",\"步驟2\"]}"}}],
				"usage":{"prompt_tokens":10,"completion_tokens":10,"total_tokens":20}}`)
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
