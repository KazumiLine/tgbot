package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

type planReq struct {
	kind       string // first, step, replan, replan_retry, synth, synth_retry
	tools      string // canonical JSON of the tools array ("" if none)
	toolNames  []string
	toolChoice string
	msgs       []wireMsg
	body       string
}

func classifyPlanReq(body []byte) planReq {
	var b struct {
		Tools      json.RawMessage `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	_ = json.Unmarshal(body, &b)
	pr := planReq{msgs: decodeMsgs(body), body: string(body), toolChoice: string(b.ToolChoice)}
	if len(b.Tools) > 0 && string(b.Tools) != "null" {
		var canon any
		_ = json.Unmarshal(b.Tools, &canon)
		c, _ := json.Marshal(canon)
		pr.tools = string(c)
		var tl []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(b.Tools, &tl)
		for _, t := range tl {
			pr.toolNames = append(pr.toolNames, t.Function.Name)
		}
	}
	all := joinMsgs(pr.msgs)
	switch {
	case strings.Contains(all, "<plan-decision>"):
		pr.kind = "first"
	case strings.Contains(all, replanTextOnlyRetry):
		pr.kind = "replan_retry"
	case strings.Contains(all, synthTextOnlyRetry):
		pr.kind = "synth_retry"
	case strings.Contains(all, "<plan-step>"):
		pr.kind = "step"
	case strings.Contains(all, "<plan-results>"):
		pr.kind = "synth"
	case strings.Contains(all, "執行檢查與重規劃器"):
		pr.kind = "replan"
	default:
		pr.kind = "other"
	}
	return pr
}

// runPlanScenario drives a two-step plan where the first pass calls echo
// before submit_plan. respond decides the reply for each request.
func runPlanScenario(t *testing.T, respond func(n int, pr planReq) string) (*Result, []planReq, []string, error) {
	var mu sync.Mutex
	var reqs []planReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		pr := classifyPlanReq(b)
		mu.Lock()
		reqs = append(reqs, pr)
		n := len(reqs)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, respond(n, pr))
	}))
	defer srv.Close()

	var events []string
	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{Enabled: true, UserQuery: "幫我查原因",
			OnPlanEvent: func(_ context.Context, kind, detail string) {
				events = append(events, kind+":"+detail)
			}},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("幫我查原因")}, []tool.BaseTool{echoTool{}}, 10)
	return res, reqs, events, err
}

func kinds(reqs []planReq) string {
	var ks []string
	for _, r := range reqs {
		ks = append(ks, r.kind)
	}
	return strings.Join(ks, ",")
}

func baseRespond(pr planReq, firstEcho *bool) (string, bool) {
	switch pr.kind {
	case "first":
		if !*firstEcho {
			*firstEcho = true
			return respToolCall("1", "echo", `{"text":"FIRSTPASS_FINDING"}`), true
		}
		return respToolCall("2", "submit_plan", `{"ack":"我查一下","steps":["步驟甲","步驟乙"]}`), true
	case "step":
		return respText("3", "步驟完成：查到 X"), true
	}
	return "", false
}

func TestReplannerAndSynthesisSendStepTools(t *testing.T) {
	firstEcho := false
	res, reqs, _, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan":
			return respText("4", `{"action":"continue","reason":"ok","steps":[],"progress":""}`)
		case "synth":
			return respText("6", "都查好了。")
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "都查好了。" {
		t.Fatalf("text=%q kinds=%s", res.Text, kinds(reqs))
	}
	if got := kinds(reqs); got != "first,first,step,replan,step,synth" {
		t.Fatalf("request sequence %s", got)
	}
	var prefix string
	var stepTools, stepChoice string
	stepSeen := false
	for _, pr := range reqs {
		if pr.kind == "step" && !stepSeen {
			stepTools, stepChoice, stepSeen = pr.tools, pr.toolChoice, true
		}
	}
	t.Logf("step tool_choice=%q", stepChoice)
	for _, pr := range reqs {
		_ = pr
	}
	if stepTools == "" {
		t.Fatal("step request sent no tools")
	}
	for _, pr := range reqs {
		if pr.kind != "replan" && pr.kind != "synth" {
			continue
		}
		if pr.tools != stepTools {
			t.Fatalf("%s tools differ from step tools:\n%s\n---\n%s", pr.kind, pr.tools, stepTools)
		}
		if hasTool(pr.toolNames, submitPlanToolName) {
			t.Fatalf("%s offered submit_plan: %v", pr.kind, pr.toolNames)
		}
		if pr.toolChoice != stepChoice {
			t.Fatalf("%s tool_choice=%s, step tool_choice=%s", pr.kind, pr.toolChoice, stepChoice)
		}
		all := joinMsgs(pr.msgs)
		if !strings.Contains(all, "FIRSTPASS_FINDING") {
			t.Fatalf("%s lost carried first-pass result", pr.kind)
		}
		pre := joinMsgs(pr.msgs[:len(pr.msgs)-1])
		if prefix == "" {
			prefix = pre
		} else if pre != prefix {
			t.Fatalf("%s prefix differs from other plan calls", pr.kind)
		}
		checkToolPairs(t, pr.kind, pr.msgs)
	}
}

func TestReplannerToolCallReplyRetriesThenContinues(t *testing.T) {
	firstEcho := false
	replanCalls := 0
	res, reqs, events, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan":
			replanCalls++
			return respToolCall("4", "echo", `{"text":"REPLAN_SHOULD_NOT_RUN"}`)
		case "replan_retry":
			return respText("4r", `{"action":"continue","reason":"ok","steps":[],"progress":""}`)
		case "synth":
			return respText("6", "都查好了。")
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(reqs); got != "first,first,step,replan,replan_retry,step,synth" {
		t.Fatalf("request sequence %s", got)
	}
	if res.Text != "都查好了。" || replanCalls != 1 {
		t.Fatalf("text=%q replanCalls=%d", res.Text, replanCalls)
	}
	for _, pr := range reqs {
		if strings.Contains(pr.body, "echoed:") && strings.Contains(pr.body, "REPLAN_SHOULD_NOT_RUN") {
			t.Fatalf("replanner tool call was executed")
		}
		if pr.kind == "replan_retry" && (pr.tools == "" || hasTool(pr.toolNames, submitPlanToolName)) {
			t.Fatalf("replan retry tools=%v", pr.toolNames)
		}
	}
	if !strings.Contains(strings.Join(events, ","), "plan_replan_retry") {
		t.Fatalf("missing retry event: %v", events)
	}
}

func TestReplannerToolCallReplyTwiceFallsBackToContinue(t *testing.T) {
	firstEcho := false
	res, reqs, events, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan", "replan_retry":
			return respToolCall("4", "echo", `{"text":"REPLAN_SHOULD_NOT_RUN"}`)
		case "synth":
			return respText("6", "都查好了。")
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	// Plan is not broken: step 2 still runs and synthesis answers.
	if got := kinds(reqs); got != "first,first,step,replan,replan_retry,step,synth" {
		t.Fatalf("request sequence %s", got)
	}
	if res.Text != "都查好了。" {
		t.Fatalf("text=%q", res.Text)
	}
	ev := strings.Join(events, ",")
	if !strings.Contains(ev, "plan_replan_err:parse_err") {
		t.Fatalf("expected parse_err fallback to continue, events=%v", events)
	}
}

func TestSynthesisToolCallReplyRetries(t *testing.T) {
	firstEcho := false
	res, reqs, events, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan":
			return respText("4", `{"action":"continue","reason":"ok","steps":[],"progress":""}`)
		case "synth":
			return respToolCall("6", "echo", `{"text":"SYNTH_SHOULD_NOT_RUN"}`)
		case "synth_retry":
			return respText("6r", "整理好了，沒問題。")
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(reqs); got != "first,first,step,replan,step,synth,synth_retry" {
		t.Fatalf("request sequence %s", got)
	}
	if res.Text != "整理好了，沒問題。" {
		t.Fatalf("text=%q", res.Text)
	}
	last := reqs[len(reqs)-1]
	if last.tools == "" || hasTool(last.toolNames, submitPlanToolName) || last.toolChoice == `"none"` {
		t.Fatalf("synth retry tools=%v tool_choice=%q", last.toolNames, last.toolChoice)
	}
	for _, pr := range reqs {
		if strings.Contains(pr.body, "echoed:") && strings.Contains(pr.body, "SYNTH_SHOULD_NOT_RUN") {
			t.Fatalf("synthesis tool call was executed")
		}
	}
	if !strings.Contains(strings.Join(events, ","), "plan_synth_retry") {
		t.Fatalf("missing synth retry event: %v", events)
	}
}

func TestSynthesisToolCallReplyTwiceFallsBackToLastStep(t *testing.T) {
	firstEcho := false
	res, reqs, _, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan":
			return respText("4", `{"action":"continue","reason":"ok","steps":[],"progress":""}`)
		case "synth", "synth_retry":
			return respToolCall("6", "echo", `{"text":"SYNTH_SHOULD_NOT_RUN"}`)
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(reqs); got != "first,first,step,replan,step,synth,synth_retry" {
		t.Fatalf("request sequence %s", got)
	}
	if res.Text != "步驟完成：查到 X" {
		t.Fatalf("expected last step result fallback, got %q", res.Text)
	}
}

func TestReplannerToolCallWithValidJSONIsUsed(t *testing.T) {
	firstEcho := false
	res, reqs, _, err := runPlanScenario(t, func(n int, pr planReq) string {
		if s, ok := baseRespond(pr, &firstEcho); ok {
			return s
		}
		switch pr.kind {
		case "replan":
			// Text JSON plus a tool call: JSON is used, no retry.
			return `{"id":"4","object":"chat.completion","created":1,"model":"fake",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant",
				"content":"{\"action\":\"finish\",\"reason\":\"done\",\"steps\":[],\"progress\":\"\"}",
				"tool_calls":[{"id":"call_4","type":"function","function":{"name":"echo","arguments":"{}"}}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
		case "synth":
			return respText("6", "都查好了。")
		}
		t.Errorf("unexpected request kind %s", pr.kind)
		return respText("x", "?")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(reqs); got != "first,first,step,replan,synth" {
		t.Fatalf("request sequence %s", got)
	}
	if res.Text != "都查好了。" {
		t.Fatalf("text=%q", res.Text)
	}
}
