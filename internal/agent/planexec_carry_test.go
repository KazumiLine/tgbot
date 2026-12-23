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

type wireMsg struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (m wireMsg) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	return string(m.Content)
}

func (m wireMsg) key() string {
	var calls []string
	for _, c := range m.ToolCalls {
		calls = append(calls, c.ID+":"+c.Function.Name)
	}
	return m.Role + "|" + m.text() + "|" + m.ToolCallID + "|" + strings.Join(calls, ",")
}

func decodeMsgs(body []byte) []wireMsg {
	var b struct {
		Messages []wireMsg `json:"messages"`
	}
	_ = json.Unmarshal(body, &b)
	return b.Messages
}

func joinMsgs(ms []wireMsg) string {
	var ks []string
	for _, m := range ms {
		ks = append(ks, m.key())
	}
	return strings.Join(ks, "\n")
}

// checkToolPairs verifies every tool result follows an assistant tool call
// with the same id, and every assistant tool call is answered.
func checkToolPairs(t *testing.T, label string, ms []wireMsg) {
	t.Helper()
	pending := map[string]bool{}
	for _, m := range ms {
		switch m.Role {
		case "assistant":
			if len(pending) > 0 {
				t.Fatalf("%s: unanswered tool calls %v", label, pending)
			}
			for _, c := range m.ToolCalls {
				pending[c.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				t.Fatalf("%s: orphan tool result %q", label, m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
		default:
			if len(pending) > 0 {
				t.Fatalf("%s: unanswered tool calls %v before %s", label, pending, m.Role)
			}
		}
	}
	if len(pending) > 0 {
		t.Fatalf("%s: unanswered tool calls at end %v", label, pending)
	}
}

// First pass calls echo, then submit_plan. The echo call and its result
// must reach every plan step, the replanner and the synthesis, while the
// submit_plan call / "plan received" must not. The prefix [system,
// history, carried] must be identical across those requests.
func TestPlanExecuteCarriesFirstPassToolResults(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1: // first pass uses echo
			fmt.Fprint(w, respToolCall("1", "echo", `{"text":"FIRSTPASS_FINDING"}`))
		case 2: // then submits a plan
			fmt.Fprint(w, respToolCall("2", "submit_plan", `{"ack":"我查一下","steps":["步驟甲","步驟乙"]}`))
		case 3:
			fmt.Fprint(w, respText("3", "步驟甲完成"))
		case 4:
			fmt.Fprint(w, respText("4", `{"action":"continue","reason":"ok","steps":[],"progress":""}`))
		case 5:
			fmt.Fprint(w, respText("5", "步驟乙完成"))
		case 6:
			fmt.Fprint(w, respText("6", "都查好了。"))
		default:
			t.Errorf("unexpected model call %d", n)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	ctx := WithRunHooks(context.Background(), &RunHooks{
		PlanExec: &PlanExecConfig{Enabled: true, UserQuery: "幫我查原因"},
	})
	res, err := (&Runner{}).Run(ctx, "acct1",
		Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"sys", []*schema.Message{schema.UserMessage("幫我查原因")}, []tool.BaseTool{echoTool{}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "都查好了。" || len(bodies) != 6 {
		t.Fatalf("text=%q calls=%d", res.Text, len(bodies))
	}

	first := decodeMsgs(bodies[0])
	if first[0].Role != "system" || strings.Contains(first[0].text(), "plan-decision") {
		t.Fatalf("first pass system prompt must not carry the guide: %+v", first[0])
	}
	last := first[len(first)-1]
	if last.Role != "user" || !strings.Contains(last.text(), "<plan-decision>") {
		t.Fatalf("plan-decision guide should be the trailing user message, got %+v", last)
	}

	labels := map[int]string{2: "step1", 3: "replan", 4: "step2", 5: "synthesis"}
	var prefix string
	for i, label := range labels {
		ms := decodeMsgs(bodies[i])
		all := joinMsgs(ms)
		if !strings.Contains(all, "FIRSTPASS_FINDING") || !strings.Contains(all, "echoed:") {
			t.Fatalf("%s missing first-pass tool call/result:\n%s", label, all)
		}
		if strings.Contains(all, "submit_plan") || strings.Contains(all, "plan received") {
			t.Fatalf("%s leaked submit_plan / plan JSON:\n%s", label, all)
		}
		if strings.Contains(all, "plan-decision") {
			t.Fatalf("%s should not carry the plan-decision guide:\n%s", label, all)
		}
		checkToolPairs(t, label, ms)
		// Prefix ends right before the last (tail) message.
		p := joinMsgs(ms[:len(ms)-1])
		if prefix == "" {
			prefix = p
		} else if p != prefix {
			t.Fatalf("%s prefix differs:\n%s\n---\n%s", label, prefix, p)
		}
		if ms[len(ms)-1].Role != "user" {
			t.Fatalf("%s tail should be a user message", label)
		}
	}
	// The prefix shared by steps/replan/synthesis extends the first
	// pass's [system, history] prefix.
	fp := joinMsgs(first[:len(first)-1])
	if !strings.HasPrefix(prefix, fp) {
		t.Fatalf("plan prefix does not extend first-pass prefix:\n%s\n---\n%s", fp, prefix)
	}
	if !strings.Contains(prefix, "FIRSTPASS_FINDING") {
		t.Fatalf("shared prefix should include carried first-pass result:\n%s", prefix)
	}
}

func TestCarryFirstPassMessagesSanitizes(t *testing.T) {
	tc := func(id, name string) schema.ToolCall {
		return schema.ToolCall{ID: id, Function: schema.FunctionCall{Name: name}}
	}
	asst := func(calls ...schema.ToolCall) *schema.Message {
		return &schema.Message{Role: schema.Assistant, ToolCalls: calls}
	}
	toolMsg := func(id, content string) *schema.Message {
		return &schema.Message{Role: schema.Tool, ToolCallID: id, Content: content}
	}
	input := []*schema.Message{schema.UserMessage("q"), schema.UserMessage(planDecisionGuide)}
	trace := []*schema.Message{
		schema.SystemMessage("sys"),
		input[0], input[1],
		asst(tc("a", "echo")), toolMsg("a", "r1"),
		schema.AssistantMessage("中途說明", nil),
		schema.UserMessage("<system-reminder>stop</system-reminder>"),
		asst(tc("b", "echo"), tc("c", "submit_plan")), toolMsg("b", "r2"), toolMsg("c", "plan received"),
		asst(tc("d", "submit_plan")), toolMsg("d", "plan received"),
	}
	got := carryFirstPassMessages(trace, input)
	var keys []string
	for _, m := range got {
		var names []string
		for _, c := range m.ToolCalls {
			names = append(names, c.Function.Name)
		}
		keys = append(keys, string(m.Role)+":"+m.Content+":"+strings.Join(names, ","))
	}
	want := "assistant::echo\ntool:r1:\nassistant:中途說明:\nassistant::echo\ntool:r2:"
	if strings.Join(keys, "\n") != want {
		t.Fatalf("carried =\n%s\nwant\n%s", strings.Join(keys, "\n"), want)
	}

	// Textual plan reply is dropped, earlier findings kept.
	trace2 := []*schema.Message{schema.SystemMessage("sys"), input[0], input[1],
		asst(tc("a", "echo")), toolMsg("a", "r1"),
		schema.AssistantMessage(`{"mode":"plan","steps":["x","y"]}`, nil)}
	got2 := carryFirstPassMessages(trace2, input)
	if len(got2) != 2 || got2[1].Content != "r1" {
		t.Fatalf("textual plan carry = %+v", got2)
	}
}
