package pipeline

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

// profileRunner records which profile each Generate call used and
// answers per profile id.
type profileRunner struct {
	mu      sync.Mutex
	calls   []string
	answers map[string]func(ctx context.Context) (string, error)
}

func (r *profileRunner) Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
	history []*agent.Message, toolList []agent.Tool, maxIterations int) (*agent.Result, error) {
	return &agent.Result{Text: "done"}, nil
}

func (r *profileRunner) Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, p.ID)
	r.mu.Unlock()
	if f, ok := r.answers[p.ID]; ok {
		return f(ctx)
	}
	return "[]", nil
}

func okAnswer(out string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return out, nil }
}

func errAnswer(context.Context) (string, error) { return "", errors.New("connection refused") }

var selectorCatalog = []tools.Spec{
	{Name: "bash", Desc: "run shell command"},
	{Name: "file_read", Desc: "read a file"},
	{Name: "cursor_task", Desc: "dispatch cursor"},
	{Name: "search_tools", Desc: "discover tools"},
	{Name: "call_tool", Desc: "call unloaded tool"},
	{Name: "skill_read", Desc: "read skill"},
}

func selectorEnv(t *testing.T) (*testEnv, *profileRunner) {
	t.Helper()
	env := newTestEnv(t)
	now := store.Now()
	_, err := env.st.DB().Exec(`INSERT INTO model_profiles(id,name,provider,model,created_at)
		VALUES('psel','primary','openai','qwen',?),('pfb','fallback','openai','qwen-fb',?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	r := &profileRunner{answers: map[string]func(context.Context) (string, error){}}
	env.svc.Runner = r
	return env, r
}

func setSelector(t *testing.T, env *testEnv, primary, fallback string) *Account {
	t.Helper()
	_, err := env.st.DB().Exec(`UPDATE accounts SET tool_selector_profile_id=?, tool_selector_fallback_profile_id=? WHERE id='a1'`, primary, fallback)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := env.svc.LoadAccount("a1")
	if err != nil {
		t.Fatal(err)
	}
	return acct
}

func pick(env *testEnv, acct *Account, query string) []string {
	return env.svc.makeToolSelector(context.Background(), acct)(query, selectorCatalog)
}

func has(names []string, n string) bool {
	for _, x := range names {
		if x == n {
			return true
		}
	}
	return false
}

func logs(t *testing.T, env *testEnv) string {
	t.Helper()
	rows, err := env.st.DB().Query(`SELECT message FROM app_logs WHERE message LIKE 'tool selector:%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var m string
		_ = rows.Scan(&m)
		b.WriteString(m + "\n")
	}
	return b.String()
}

func TestToolSelectorPrimarySuccess(t *testing.T) {
	env, r := selectorEnv(t)
	r.answers["psel"] = okAnswer("[\"cursor_task\"]")
	acct := setSelector(t, env, "psel", "pfb")
	got := pick(env, acct, "改一下")
	if !has(got, "cursor_task") || !has(got, "search_tools") || !has(got, "call_tool") || !has(got, "skill_read") {
		t.Fatalf("got %v", got)
	}
	if len(r.calls) != 1 || r.calls[0] != "psel" {
		t.Fatalf("calls=%v", r.calls)
	}
	if !strings.Contains(logs(t, env), "used primary model primary (qwen)") {
		t.Fatalf("logs: %s", logs(t, env))
	}
}

func TestToolSelectorPrimaryFailureUsesFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		ans  func(context.Context) (string, error)
	}{
		{"error", errAnswer},
		{"unparseable", okAnswer("<tool_call>bash</tool_call>")},
		{"no valid names", okAnswer("[\"not_a_tool\"]")},
		{"empty", okAnswer("[]")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, r := selectorEnv(t)
			r.answers["psel"] = tc.ans
			r.answers["pfb"] = okAnswer("[\"file_read\"]")
			acct := setSelector(t, env, "psel", "pfb")
			got := pick(env, acct, "讀檔")
			if !has(got, "file_read") {
				t.Fatalf("got %v", got)
			}
			if strings.Join(r.calls, ",") != "psel,pfb" {
				t.Fatalf("calls=%v", r.calls)
			}
			l := logs(t, env)
			if !strings.Contains(l, "primary model primary (qwen) failed") || !strings.Contains(l, "used fallback model fallback") {
				t.Fatalf("logs: %s", l)
			}
		})
	}
}

func TestToolSelectorPrimaryMissingProfileUsesFallback(t *testing.T) {
	env, r := selectorEnv(t)
	r.answers["pfb"] = okAnswer("[\"bash\"]")
	acct := setSelector(t, env, "deleted-profile", "pfb")
	if got := pick(env, acct, "x"); !has(got, "bash") {
		t.Fatalf("got %v", got)
	}
	if strings.Join(r.calls, ",") != "pfb" {
		t.Fatalf("calls=%v", r.calls)
	}
}

func TestToolSelectorTimeoutFallsBack(t *testing.T) {
	env, r := selectorEnv(t)
	old := toolSelectorTimeout
	toolSelectorTimeout = 50 * time.Millisecond
	defer func() { toolSelectorTimeout = old }()
	r.answers["psel"] = func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	r.answers["pfb"] = okAnswer("[\"bash\"]")
	acct := setSelector(t, env, "psel", "pfb")
	start := time.Now()
	if got := pick(env, acct, "x"); !has(got, "bash") {
		t.Fatalf("got %v", got)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout did not cut the hung primary")
	}
	if !strings.Contains(logs(t, env), "failed: timeout") {
		t.Fatalf("logs: %s", logs(t, env))
	}
}

func TestToolSelectorBothFailThenUtilityThenKeyword(t *testing.T) {
	env, r := selectorEnv(t)
	r.answers["psel"] = errAnswer
	r.answers["pfb"] = okAnswer("garbage")
	r.answers["p2"] = errAnswer // utility
	acct := setSelector(t, env, "psel", "pfb")
	got := pick(env, acct, "run a bash command")
	if !has(got, "bash") || !has(got, "search_tools") {
		t.Fatalf("keyword fallback expected bash, got %v", got)
	}
	if strings.Join(r.calls, ",") != "psel,pfb,p2" {
		t.Fatalf("calls=%v", r.calls)
	}
	if !strings.Contains(logs(t, env), "using keyword selection") {
		t.Fatalf("logs: %s", logs(t, env))
	}
}

func TestToolSelectorPrimaryFailsFallbackUnsetUsesUtility(t *testing.T) {
	env, r := selectorEnv(t)
	r.answers["psel"] = errAnswer
	r.answers["p2"] = okAnswer("[\"cursor_task\"]")
	acct := setSelector(t, env, "psel", "")
	if got := pick(env, acct, "x"); !has(got, "cursor_task") {
		t.Fatalf("got %v", got)
	}
	if strings.Join(r.calls, ",") != "psel,p2" {
		t.Fatalf("calls=%v", r.calls)
	}
}

func TestToolSelectorEmptySettingsUnchanged(t *testing.T) {
	env, r := selectorEnv(t)
	r.answers["p2"] = okAnswer("[\"file_read\"]")
	acct := setSelector(t, env, "", "")
	if acct.ToolSelectorProfileID != "" || acct.ToolSelectorFallbackProfileID != "" {
		t.Fatal("defaults should be empty")
	}
	got := pick(env, acct, "x")
	if !has(got, "file_read") || strings.Join(r.calls, ",") != "p2" {
		t.Fatalf("got %v calls %v", got, r.calls)
	}
	if logs(t, env) != "" {
		t.Fatalf("legacy path should not log: %s", logs(t, env))
	}

	// Utility failure still goes straight to keyword, no extra calls.
	r.calls = nil
	r.answers["p2"] = errAnswer
	got = pick(env, acct, "run a bash command")
	if !has(got, "bash") || strings.Join(r.calls, ",") != "p2" {
		t.Fatalf("got %v calls %v", got, r.calls)
	}
}

func TestProfileThinkingLoaded(t *testing.T) {
	env, _ := selectorEnv(t)
	p, err := env.svc.LoadProfile("psel")
	if err != nil || p.DisableThinking {
		t.Fatalf("default thinking should be on: %+v %v", p, err)
	}
	_, _ = env.st.DB().Exec(`UPDATE model_profiles SET thinking=0 WHERE id='psel'`)
	p, err = env.svc.LoadProfile("psel")
	if err != nil || !p.DisableThinking {
		t.Fatalf("thinking off not loaded: %+v %v", p, err)
	}
}
