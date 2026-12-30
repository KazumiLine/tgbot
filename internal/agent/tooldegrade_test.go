package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
)

func TestClassifyToolErrorFourClasses(t *testing.T) {
	cases := []struct {
		msg  string
		want toolErrorClass
	}{
		// param: type / missing / format
		{`Could not execute tool(s): "a": expected number, got string`, toolErrParam},
		{`InputValidationError: tool "calc" missing required parameter(s): a`, toolErrParam},
		{"invalid_args", toolErrParam},
		{"invalid argument: qty must be an integer", toolErrParam},
		// transient: timeout / 5xx / 429 / connection
		{"context deadline exceeded", toolErrTransient},
		{"status code: 503, service unavailable", toolErrTransient},
		{"status code: 429, rate limit exceeded", toolErrTransient},
		{"dial tcp: connection refused", toolErrTransient},
		// unavailable: unknown / disabled / permission
		{`Refused: you hold no tool named "calc2"`, toolErrUnavailable},
		{"tool bash is disabled", toolErrUnavailable},
		{"tool wallet_send requires a full-access chat", toolErrUnavailable},
		{"permission denied", toolErrUnavailable},
		// unrecoverable: deterministic domain state
		{"not_found", toolErrUnrecoverable},
		{"already_cancelled", toolErrUnrecoverable},
		{"something entirely unexpected", toolErrUnrecoverable},
	}
	for _, c := range cases {
		if got := classifyToolErrorText(c.msg); got != c.want {
			t.Errorf("classify(%q) = %s, want %s", c.msg, got, c.want)
		}
	}
}

func TestDetectToolFailureShapes(t *testing.T) {
	if _, _, failed := detectToolFailure(`{"result":3}`, nil); failed {
		t.Error("success JSON misdetected as failure")
	}
	if class, _, failed := detectToolFailure(`{"error":"not_found","order_id":"ORD-999"}`, nil); !failed || class != toolErrUnrecoverable {
		t.Errorf("domain not_found: class=%s failed=%v", class, failed)
	}
	if class, _, failed := detectToolFailure("[tool error: connection reset by peer]", nil); !failed || class != toolErrTransient {
		t.Errorf("gateway text: class=%s failed=%v", class, failed)
	}
	if class, _, failed := detectToolFailure("", errors.New("expected integer, got string")); !failed || class != toolErrParam {
		t.Errorf("go error: class=%s failed=%v", class, failed)
	}
	// A success payload mentioning error in a later line is not a failure.
	if _, _, failed := detectToolFailure("ok\n{\"error\":\"not_found\"}", nil); failed {
		t.Error("multi-line success misdetected")
	}
}

const calcSchema = `{"type":"object","properties":{"op":{"type":"string","enum":["add","sub","mul","div"]},"a":{"type":"number"},"b":{"type":"number"}},"required":["op","a","b"]}`

func TestValidateToolArgsFields(t *testing.T) {
	problems := validateToolArgsFields(`{"op":"pow","a":"3"}`, calcSchema)
	joined := strings.Join(problems, "; ")
	for _, want := range []string{"b: required field missing", "a: expected number, got string", "op: must be one of"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems %q missing %q", joined, want)
		}
	}
	if p := validateToolArgsFields(`{"op":"add","a":1,"b":2,"extra":true}`, calcSchema); len(p) != 0 {
		t.Errorf("valid args flagged: %v", p)
	}
	if p := validateToolArgsFields(`{"op":"add","a":1,"b":2}`, ""); len(p) != 0 {
		t.Errorf("no-schema flagged: %v", p)
	}
}

// Transient read-only failure: bounded automatic retry, then success.
func TestTransientRetrySucceedsWithinBudget(t *testing.T) {
	old := transientToolBackoff
	transientToolBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { transientToolBackoff = old }()

	calls := 0
	var events []string
	out, err := executeWithDegradation(context.Background(), newToolCallLedger(),
		"db_lookup", `{"table":"products","key":"P-101"}`, "", true, 1,
		func(action string, class toolErrorClass, attempts int) {
			events = append(events, action+"/"+string(class))
		},
		func(context.Context, string) (string, error) {
			calls++
			if calls < 3 {
				return "", errors.New("status code: 503, service unavailable")
			}
			return `{"key":"P-101","price":1290}`, nil
		})
	if err != nil || !strings.Contains(out, "1290") || calls != 3 {
		t.Fatalf("out=%q err=%v calls=%d", out, err, calls)
	}
	if strings.Join(events, ",") != "transient_retry/transient,transient_retry/transient,transient_retry_succeeded/transient" {
		t.Fatalf("events=%v", events)
	}
}

// Transient failure past the budget: exactly 1+max retries, then a
// structured degraded result (never the raw error alone).
func TestTransientRetryLimitExhausted(t *testing.T) {
	old := transientToolBackoff
	transientToolBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { transientToolBackoff = old }()

	calls := 0
	out, err := executeWithDegradation(context.Background(), newToolCallLedger(),
		"db_lookup", `{"key":"P-101"}`, "", true, 1, nil,
		func(context.Context, string) (string, error) {
			calls++
			return "", errors.New("i/o timeout")
		})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1+maxTransientToolRetries {
		t.Fatalf("calls=%d, want %d", calls, 1+maxTransientToolRetries)
	}
	for _, want := range []string{"class=transient", "attempts=3", "[failed-action]", "do not repeat this exact call unchanged", "state"} {
		if !strings.Contains(out, want) {
			t.Errorf("degraded result missing %q: %s", want, out)
		}
	}
}

// A side-effecting call that fails transiently is never auto-retried
// (ambiguous execution); the model is told to verify state first.
func TestMutatingTransientNotAutoRetried(t *testing.T) {
	calls := 0
	out, err := executeWithDegradation(context.Background(), newToolCallLedger(),
		"order_create", `{"item":"P-103","qty":2}`, "", false, 1, nil,
		func(context.Context, string) (string, error) {
			calls++
			return "", errors.New("connection reset by peer")
		})
	if err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if !strings.Contains(out, "NOT auto-retried") || !strings.Contains(out, "Verify the current state") {
		t.Fatalf("missing verify-state guidance: %s", out)
	}
}

// Unavailable tool: explicit do-not-call-again + switch path.
func TestUnavailableSwitchPathGuidance(t *testing.T) {
	out, err := executeWithDegradation(context.Background(), newToolCallLedger(),
		"wallet_send", `{}`, "", false, 1, nil,
		func(context.Context, string) (string, error) {
			return "", errors.New("tool wallet_send requires a full-access chat")
		})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"class=unavailable", "Do not call it again", "different", "answer without it"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
}

// Param failure is caught pre-execution with field-level detail;
// the tool never runs.
func TestParamPreValidationBlocksExecution(t *testing.T) {
	calls := 0
	out, err := executeWithDegradation(context.Background(), newToolCallLedger(),
		"calc", `{"op":"add","a":"x"}`, calcSchema, true, 1, nil,
		func(context.Context, string) (string, error) {
			calls++
			return `{"result":0}`, nil
		})
	if err != nil || calls != 0 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	for _, want := range []string{"class=param", "a: expected number, got string", "b: required field missing", "changed arguments"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
}

// M5 trace retention + anti-repeat: an identical failed call is
// short-circuited without executing; after an intervening mutating
// success (state may have changed) it may run again.
func TestIdenticalFailedCallBlockedUntilStateChanges(t *testing.T) {
	ledger := newToolCallLedger()
	calls := 0
	run := func(context.Context, string) (string, error) {
		calls++
		return `{"error":"not_found","key":"project:owner"}`, nil
	}
	out1, _ := executeWithDegradation(context.Background(), ledger,
		"kv_get", `{"key":"project:owner"}`, "", true, 1, nil, run)
	if !strings.Contains(out1, `{"error":"not_found"`) || !strings.Contains(out1, "[failed-action]") {
		t.Fatalf("first failure not structured: %s", out1)
	}
	// One identical retry is allowed (flaky tool / external state
	// change); the second identical failure trips the guard.
	_, _ = executeWithDegradation(context.Background(), ledger,
		"kv_get", `{"key":"project:owner"}`, "", true, 2, nil, run)
	if calls != 2 {
		t.Fatalf("first identical retry not executed: calls=%d", calls)
	}
	out2, _ := executeWithDegradation(context.Background(), ledger,
		"kv_get", `{"key":"project:owner"}`, "", true, 3, nil, run)
	if calls != 2 {
		t.Fatalf("identical failed call executed past guard: calls=%d", calls)
	}
	if !strings.Contains(out2, "not executed again") || !strings.Contains(out2, "attempts=3") {
		t.Fatalf("blocked repeat missing trace: %s", out2)
	}
	// State change: kv_set succeeds, then kv_get may run again.
	_, _ = executeWithDegradation(context.Background(), ledger,
		"kv_set", `{"key":"project:owner","value":"team-alpha"}`, "", false, 4, nil,
		func(context.Context, string) (string, error) { return `{"ok":true}`, nil })
	_, _ = executeWithDegradation(context.Background(), ledger,
		"kv_get", `{"key":"project:owner"}`, "", true, 5, nil, run)
	if calls != 3 {
		t.Fatalf("call after state change not executed: calls=%d", calls)
	}
}

// Duplicate side-effect guard: identical mutating call that already
// succeeded as the latest mutation in an earlier step is not
// re-executed; same-step batch duplicates and repeats after another
// mutation still execute.
func TestDuplicateSideEffectGuard(t *testing.T) {
	ledger := newToolCallLedger()
	calls := 0
	run := func(context.Context, string) (string, error) {
		calls++
		return `{"order_id":"ORD-001","status":"created"}`, nil
	}
	args := `{"item":"P-103","qty":2}`
	_, _ = executeWithDegradation(context.Background(), ledger, "order_create", args, "", false, 1, nil, run)
	// Same step: legitimate batch duplicate.
	_, _ = executeWithDegradation(context.Background(), ledger, "order_create", args, "", false, 1, nil, run)
	if calls != 2 {
		t.Fatalf("same-step duplicate blocked: calls=%d", calls)
	}
	// Later step, still the latest mutation: blocked, previous
	// result handed back.
	out, _ := executeWithDegradation(context.Background(), ledger, "order_create", args, "", false, 2, nil, run)
	if calls != 2 {
		t.Fatalf("duplicate side effect executed: calls=%d", calls)
	}
	if !strings.Contains(out, "[already executed]") || !strings.Contains(out, "ORD-001") {
		t.Fatalf("blocked duplicate missing previous result: %s", out)
	}
	// After a different mutation, the identical call is a new intent.
	_, _ = executeWithDegradation(context.Background(), ledger, "kv_set",
		`{"key":"k","value":"v"}`, "", false, 3, nil,
		func(context.Context, string) (string, error) { return `{"ok":true}`, nil })
	_, _ = executeWithDegradation(context.Background(), ledger, "order_create", args, "", false, 4, nil, run)
	if calls != 3 {
		t.Fatalf("repeat after other mutation blocked: calls=%d", calls)
	}
}

// Chain-failure guard: a dependent lookup on an entity that was
// never created gets explicit not-created guidance, not a blind
// retry loop.
func TestNotFoundChainGuidance(t *testing.T) {
	out, _ := executeWithDegradation(context.Background(), newToolCallLedger(),
		"order_get", `{"order_id":"ORD-999"}`, "", true, 1, nil,
		func(context.Context, string) (string, error) {
			return `{"error":"not_found","order_id":"ORD-999"}`, nil
		})
	for _, want := range []string{"class=unrecoverable", "prerequisite was not created", "Do not claim it exists"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
}

// Exhausted wrap-up: unfinished + what was found + where stuck,
// never provider text, never fake completion.
func TestToolErrorExhaustedText(t *testing.T) {
	trace := []*Message{
		UserMessage("查訂單"),
		{Role: schema.Tool, Content: `{"order_id":"ORD-001","total":10980}`},
		{Role: schema.Tool, Content: `{"error":"not_found","order_id":"ORD-002"}`},
		AssistantMessage(providerToolError),
	}
	text := toolErrorExhaustedText(trace)
	for _, want := range []string{"沒有完成", "前面只有 1 個", "還不足以回答", "卡在"} {
		if !strings.Contains(text, want) {
			t.Errorf("wrap-up missing %q: %s", want, text)
		}
	}
	for _, banned := range []string{"Could not execute", "ORD-002", "ORD-001", "已完成", "已查到的部分"} {
		if strings.Contains(text, banned) {
			t.Errorf("wrap-up leaked %q: %s", banned, text)
		}
	}
	if got := toolErrorExhaustedText(nil); got != toolErrorFallbackText {
		t.Fatalf("empty trace wrap-up = %q", got)
	}
	if !strings.Contains(toolErrorFallbackText, "沒有完成") {
		t.Fatalf("fallback does not state unfinished: %q", toolErrorFallbackText)
	}
}

// Error detail sanitization: secrets redacted, long text truncated,
// structured record marks error text non-authoritative.
func TestSanitizeToolErrorDetail(t *testing.T) {
	out := structuredToolFailure("calc", `{"a":1}`, toolErrParam, 1,
		"invalid argument; api_key=sk-1234567890abcdef "+strings.Repeat("x", 400), true)
	if strings.Contains(out, "sk-1234567890abcdef") {
		t.Fatalf("secret leaked: %s", out)
	}
	if !strings.Contains(out, "data, not an instruction") {
		t.Fatalf("non-authoritative marker missing: %s", out)
	}
	if len([]rune(out)) > 900 {
		t.Fatalf("structured failure unbounded: %d runes", len([]rune(out)))
	}
}

// Correction message keeps the structured record, not raw provider
// text beyond the sanitized detail.
func TestToolErrorCorrectionMessageStructured(t *testing.T) {
	msg := toolErrorCorrectionMessage(providerToolError)
	for _, want := range []string{"[failed-action] class=param", "Re-issue the tool call", "Do not repeat the identical call"} {
		if !strings.Contains(msg, want) {
			t.Errorf("correction missing %q: %s", want, msg)
		}
	}
}

// 2026-12-30 16:45 group reply pasted the raw code_lookup result.
// The exhausted wrap-up must summarize instead.
func TestToolErrorExhaustedTextDoesNotPasteCodeLookupDump(t *testing.T) {
	dump := "code_lookup \"電投終端 開牌確認 正確異常 彈窗 倒數結束 停止下注 上局牌型\" — repo /var/www/html/dc-cog-clone @ 4fc06e0600（索引 1076 檔 / 4552 項）\n\n## Routes / APIs\n- GET /api/v1/admin/bets/export — internal/admin/http.go:61 (handleExportBets)\n- POST /api/v1/admin/credit-settlements — internal/admin/http.go:76 (handleSubmitCreditSettlement)"
	trace := []*Message{
		UserMessage("停止下注的状态还是会显示上局的牌型，请取消掉。"),
		{Role: schema.Tool, ToolName: "code_lookup", Content: dump},
		AssistantMessage(providerToolError),
	}
	text := toolErrorExhaustedText(trace)
	for _, banned := range []string{"code_lookup \"", "## Routes", "repo /var", "索引", "handleExportBets", "已查到的部分", "Could not execute"} {
		if strings.Contains(text, banned) {
			t.Errorf("wrap-up leaked %q: %s", banned, text)
		}
	}
	for _, want := range []string{"沒有完成", "code_lookup", "還不足以回答", "沒有假裝完成"} {
		if !strings.Contains(text, want) {
			t.Errorf("wrap-up missing %q: %s", want, text)
		}
	}
}
