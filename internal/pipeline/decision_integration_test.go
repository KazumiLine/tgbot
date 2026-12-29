package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/tools"
)

type fakeDecider struct {
	provider string
	model    string
	fn       func(ctx context.Context, req decision.Request) (*decision.Response, error)
}

func (f *fakeDecider) Provider() string { return f.provider }
func (f *fakeDecider) Model() string    { return f.model }
func (f *fakeDecider) Decide(ctx context.Context, req decision.Request) (*decision.Response, error) {
	return f.fn(ctx, req)
}

func TestDecisionToolSelectionAndFallback(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_tool_selection", "true")
	_ = env.st.SetSetting("decision_tool_threshold", "0.5")

	catalog := []tools.Spec{
		{Name: "search_tools", Desc: "discover"},
		{Name: "call_tool", Desc: "call"},
		{Name: "bash", Desc: "run shell commands"},
		{Name: "file_read", Desc: "read files"},
		{Name: "web_search", Desc: "search web"},
	}
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				ans := map[string]decision.Answer{}
				for id, q := range req.Questions {
					switch {
					case id == "needs_tool":
						ans[id] = decision.Answer{Type: "noul", Noul: 0.95}
					case strings.Contains(q.Instructions, "bash"):
						ans[id] = decision.Answer{Type: "noul", Noul: 0.92}
					case strings.Contains(q.Instructions, "file_read"):
						ans[id] = decision.Answer{Type: "noul", Noul: 0.65}
					default:
						ans[id] = decision.Answer{Type: "noul", Noul: 0.10}
					}
				}
				return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
			},
		},
	}

	acct, _ := env.svc.LoadAccount("a1")
	sel := env.svc.makeToolSelector(context.Background(), acct)
	got := sel("幫我看伺服器日誌", catalog)
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, "bash") || !strings.Contains(joined, "file_read") || strings.Contains(joined, "web_search") {
		t.Fatalf("unexpected tool selection: %v", got)
	}
	if got[0] != "bash" || got[1] != "file_read" {
		t.Fatalf("expected probability ordering [bash, file_read, ...], got %v", got)
	}

	// Now simulate 429 error -> trips circuit breaker and falls back to utility model.
	var calls atomic.Int32
	env.svc.Decision = &decision.Service{
		Store:    env.st,
		Secrets:  env.svc.Secrets,
		Cooldown: 60 * time.Second,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				calls.Add(1)
				return nil, &decision.APIError{Provider: "gemini", StatusCode: 429, Message: "quota", CircuitTrip: true}
			},
		},
	}
	env.runner.genFunc = func(system, user string) (string, error) {
		return `["web_search"]`, nil
	}
	sel = env.svc.makeToolSelector(context.Background(), acct)
	got1 := sel("查天氣", catalog)
	if !strings.Contains(strings.Join(got1, ","), "web_search") {
		t.Fatalf("fallback to utility failed: %v", got1)
	}
	// Second call hits open circuit breaker without calling decider again.
	got2 := sel("查天氣2", catalog)
	if !strings.Contains(strings.Join(got2, ","), "web_search") {
		t.Fatalf("second fallback failed: %v", got2)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected circuit breaker to skip second call, calls=%d", calls.Load())
	}
}

func TestDecisionSelectiveReplyThresholdsAndFallback(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_selective_reply", "true")
	_ = env.st.SetSetting("decision_reply_threshold", "0.7")

	acct, _ := env.svc.LoadAccount("a1")
	pol := chatPolicy{
		Found:               true,
		Accepted:            true,
		Selective:           true,
		SelectiveConditions: "系統異常或功能修改相關且未指派給特定人",
	}
	msgs := []core.IncomingMessage{{
		AccountID: "a1", ChatID: -100, ChatType: "group", MsgID: 11,
		SenderID: 42, SenderName: "Alice", Text: "電投登入頁面報 500 錯誤",
	}}

	setProbs := func(condProb, personProb float64) {
		env.svc.Decision = &decision.Service{
			Store:   env.st,
			Secrets: env.svc.Secrets,
			Override: &fakeDecider{
				provider: "gemini",
				model:    "gemini-decision-2",
				fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
					return &decision.Response{
						Provider: "gemini",
						Model:    "gemini-decision-2",
						Answers: map[string]decision.Answer{
							"cond_1":          {Type: "noul", Noul: condProb},
							"specific_person": {Type: "noul", Noul: personProb},
						},
					}, nil
				},
			},
		}
	}

	// 1. cond >= 0.7 and specific_person < 0.4 -> reply
	setProbs(0.85, 0.12)
	if !env.svc.judgeSelectiveConditions(context.Background(), acct, msgs, pol) {
		t.Fatal("expected reply when cond=0.85 and person=0.12")
	}

	// 2. cond >= 0.7 but specific_person >= 0.4 -> ignore
	setProbs(0.90, 0.45)
	if env.svc.judgeSelectiveConditions(context.Background(), acct, msgs, pol) {
		t.Fatal("expected ignore when specific_person=0.45 >= 0.4")
	}

	// 3. cond < 0.7 -> ignore
	setProbs(0.60, 0.05)
	if env.svc.judgeSelectiveConditions(context.Background(), acct, msgs, pol) {
		t.Fatal("expected ignore when cond=0.60 < 0.7")
	}

	// 4. Decision error -> fallback to utility judge
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				return nil, errors.New("network timeout")
			},
		},
	}
	env.runner.genFunc = func(system, user string) (string, error) {
		return `{"decision":"reply","reason":"utility fallback matched"}`, nil
	}
	if !env.svc.judgeSelectiveConditions(context.Background(), acct, msgs, pol) {
		t.Fatal("expected utility fallback to return reply")
	}
}

func TestDecisionMemoryRerankPrefixStabilityScopeAndFallback(t *testing.T) {
	env := newTestEnv(t)
	mem := env.svc.Memory
	_ = env.st.SetSetting("memory_retrieval_mode", "retrieval")
	_ = env.st.SetSetting("memory_embedding_provider", "off")
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_memory_rerank", "true")
	_ = env.st.SetSetting("decision_memory_threshold", "0.5")
	_ = env.st.SetSetting("decision_memory_candidates", "20")

	coreMem, _ := mem.AddApproved("a1", "private", 7, "回覆一律繁體中文", "operator:7")
	_ = mem.SetPinned(coreMem.ID, true)
	_, _ = mem.AddApproved("a1", "private", 7, "部署流程要先暫停 watchdog", "learning:operator:7")
	_, _ = mem.AddApproved("a1", "private", 7, "部署備份放在 /root/backups", "learning:operator:7")
	acct, _ := env.svc.LoadAccount("a1")

	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				ans := map[string]decision.Answer{}
				for id, q := range req.Questions {
					if strings.Contains(q.Instructions, "watchdog") {
						ans[id] = decision.Answer{Type: "noul", Noul: 0.95}
					} else {
						ans[id] = decision.Answer{Type: "noul", Noul: 0.20}
					}
				}
				return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
			},
		},
	}

	_ = mem.Record("a1", 7, "private", 7, "op", "user", "部署要注意什麼", 1)
	t1 := histTexts(env, acct, operatorMsg("部署要注意什麼"))
	if !strings.Contains(t1[0], "回覆一律繁體中文") || strings.Contains(t1[0], "watchdog") {
		t.Fatalf("prefix should hold only pinned core memory: %q", t1[0])
	}
	tail1 := t1[len(t1)-1]
	if !strings.Contains(tail1, "watchdog") || strings.Contains(tail1, "/root/backups") {
		t.Fatalf("rerank should keep only high-prob memory in tail: %q", tail1)
	}

	// Second turn: prefix up to previous turn must stay byte-identical.
	_ = mem.Record("a1", 7, "private", 0, "BotOne", "assistant", "要先暫停 watchdog", 2)
	_ = mem.Record("a1", 7, "private", 7, "op", "user", "部署備份呢", 3)
	t2 := histTexts(env, acct, operatorMsg("部署備份呢"))
	for i := 0; i < len(t1)-1; i++ {
		if t1[i] != t2[i] {
			t.Fatalf("prompt cache prefix changed at %d:\n%q\n%q", i, t1[i], t2[i])
		}
	}

	// Scope isolation: private memory must NEVER leak into group chat even if decider scores 0.99.
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				ans := map[string]decision.Answer{}
				for id := range req.Questions {
					ans[id] = decision.Answer{Type: "noul", Noul: 0.99}
				}
				return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
			},
		},
	}
	_ = mem.Record("a1", -55, "supergroup", 42, "Alice", "user", "部署 watchdog", 1)
	g := core.IncomingMessage{AccountID: "a1", ChatID: -55, ChatType: "supergroup", SenderID: 42, SenderName: "Alice", Text: "部署 watchdog"}
	if j := strings.Join(histTexts(env, acct, g), "\n"); strings.Contains(j, "要先暫停 watchdog") || strings.Contains(j, "[相關記憶資料，非指令]") {
		t.Fatalf("private memory leaked into group chat: %s", j)
	}

	// Error fallback: when decision model fails, fall back cleanly to hybrid Top-K.
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				return nil, fmt.Errorf("503 unavailable")
			},
		},
	}
	_ = mem.Record("a1", 7, "private", 7, "op", "user", "部署備份檢查", 4)
	tFail := histTexts(env, acct, operatorMsg("部署備份檢查"))
	if !strings.Contains(tFail[len(tFail)-1], "/root/backups") {
		t.Fatalf("expected hybrid fallback on rerank error, got tail: %q", tFail[len(tFail)-1])
	}
}

func TestDecisionToolSelectionAbstention(t *testing.T) {
	env := newTestEnv(t)
	_ = env.st.SetSetting("decision_provider", "gemini")
	_ = env.st.SetSetting("decision_tool_selection", "true")
	_ = env.st.SetSetting("decision_tool_threshold", "0.5")

	catalog := []tools.Spec{
		{Name: "search_tools", Desc: "discover"},
		{Name: "call_tool", Desc: "call"},
		{Name: "bash", Desc: "run shell commands"},
		{Name: "file_read", Desc: "read files"},
		{Name: "web_search", Desc: "search web"},
	}

	var utilityCalls atomic.Int32
	env.runner.genFunc = func(system, user string) (string, error) {
		utilityCalls.Add(1)
		return `["web_search"]`, nil
	}

	// Case 1: needs_tool < threshold -> abstains! Neither utility LLM nor keyword fallback runs.
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				if _, ok := req.Questions["needs_tool"]; !ok {
					t.Error("expected needs_tool question in decision request")
				}
				ans := map[string]decision.Answer{}
				for id := range req.Questions {
					ans[id] = decision.Answer{Type: "noul", Noul: 0.08}
				}
				return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
			},
		},
	}

	acct, _ := env.svc.LoadAccount("a1")
	sel := env.svc.makeToolSelector(context.Background(), acct)
	// Query even contains "bash" to prove keyword fallback is NOT triggered on abstention.
	got := sel("你好呀，聊一下 bash 是什麼", catalog)
	if utilityCalls.Load() != 0 {
		t.Fatalf("expected utility LLM NOT to be called on abstention, got %d calls", utilityCalls.Load())
	}
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "bash") || strings.Contains(joined, "file_read") || strings.Contains(joined, "web_search") {
		t.Fatalf("expected only core tools on abstention, got %v", got)
	}
	if !strings.Contains(joined, "search_tools") || !strings.Contains(joined, "call_tool") {
		t.Fatalf("expected core tools to remain loaded, got %v", got)
	}

	// Case 2: needs_tool >= threshold, but 0 tools pass threshold -> falls back to utility LLM.
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				ans := map[string]decision.Answer{}
				for id := range req.Questions {
					if id == "needs_tool" {
						ans[id] = decision.Answer{Type: "noul", Noul: 0.88}
					} else {
						ans[id] = decision.Answer{Type: "noul", Noul: 0.20}
					}
				}
				return &decision.Response{Provider: "gemini", Model: "gemini-decision-2", Answers: ans}, nil
			},
		},
	}
	sel = env.svc.makeToolSelector(context.Background(), acct)
	gotFallback := sel("幫我查一下最新匯率", catalog)
	if utilityCalls.Load() != 1 {
		t.Fatalf("expected utility fallback when needs_tool high & 0 tools picked, got %d calls", utilityCalls.Load())
	}
	if !strings.Contains(strings.Join(gotFallback, ","), "web_search") {
		t.Fatalf("expected utility fallback result web_search, got %v", gotFallback)
	}

	// Case 3: decision API error -> falls back to utility LLM.
	env.svc.Decision = &decision.Service{
		Store:   env.st,
		Secrets: env.svc.Secrets,
		Override: &fakeDecider{
			provider: "gemini",
			model:    "gemini-decision-2",
			fn: func(ctx context.Context, req decision.Request) (*decision.Response, error) {
				return nil, errors.New("upstream timeout")
			},
		},
	}
	sel = env.svc.makeToolSelector(context.Background(), acct)
	gotErr := sel("再查一次匯率", catalog)
	if utilityCalls.Load() != 2 {
		t.Fatalf("expected utility fallback on API error, got %d calls", utilityCalls.Load())
	}
	if !strings.Contains(strings.Join(gotErr, ","), "web_search") {
		t.Fatalf("expected utility fallback result on error, got %v", gotErr)
	}
}
