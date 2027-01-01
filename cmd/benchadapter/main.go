// Command benchadapter is a headless benchmark driver for the
// tgbot pipeline (CTRB scheme A): it wires the full pipeline
// (accepted-chat gate, memory/history, compaction, instruction
// assembly, multi-bubble sending) to a fake Telegram bridge and a
// throwaway SQLite store, then serves one prompt per stdin line.
//
// Protocol (JSON lines):
//
//	stdout first line: {"ready":true,"model":...,"tools_disabled":true,...}
//	stdin  per line:   {"prompt":"..."}
//	stdout per line:   {"text":...,"bubbles":[...],"prompt_tokens":N,
//	                    "completion_tokens":N,"calls":N,
//	                    "generate_calls":N,"tool_calls":N,
//	                    "tool_log":[{"tool":...,"args":{...},
//	                    "result":"..."}],"latency_ms":N,"error":""}
//
// "text" is every bubble the pipeline sent for that prompt, joined
// with "\n" (SplitBubbles split the reply on newlines, so this
// reconstructs the reply modulo blank lines). Latency includes the
// pipeline's multi-bubble pacing delays.
//
// Configuration comes from the environment only (nothing secret is
// compiled in): BENCH_BASE_URL, BENCH_API_KEY, BENCH_MODEL are
// required; BENCH_TEMPERATURE (default 0), BENCH_MAX_TOKENS
// (default 1024) and BENCH_DATA_DIR (default: temp dir, removed on
// exit) are optional. BENCH_MOCK_TOOLS=1 enables the deterministic
// mock tool world (mocktools.go) instead of the text-only track:
// the model is offered exactly the seven mock tools via
// pipeline.BenchTools, state persists across prompts in-process,
// and each response's tool_log lists that prompt's mock calls.
//
// BENCH_DISPATCH=1 enables the dispatch track (dispatch.go):
// mock world plus dispatch_task/task_* wired to the real pipeline
// dispatch path, registry drained after each prompt so scoring
// measures task completion + handoff, not the ack. BENCH_MEASURE=1
// adds path_measures (per-path token magnitudes, measure.go) to
// each response; dispatch mode always includes them.
//
// Safety/fairness choices for benchmark sessions:
//   - tools are disabled entirely (pipeline.DisableTools), or, with
//     BENCH_MOCK_TOOLS=1, replaced by the mock tool world
//     (pipeline.BenchTools): either way the model is offered no
//     real bash/payment/messaging tools;
//   - auto-learning is off (learning_enabled=0): proposals are
//     pending-review and never affect replies, but their operator
//     notifications would pollute bubble capture and the async
//     utility call would race the next prompt;
//   - the account uses the default persona and the pipeline's own
//     instruction assembly: system prompt, history window
//     (recent-40 + summary compaction) and reply style are the
//     treatment under test, kept as-is;
//   - no MTProto login, no scheduler start, no real data: the
//     store is seeded fresh in the data dir.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/pipeline"
	"tgagent/internal/scheduler"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

const (
	accountID  = "bench-account"
	profileID  = "bench-profile"
	operatorID = int64(1001)
	chatID     = operatorID // operator private chat
)

type benchConfig struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64
	MaxTokens   int
	DataDir     string // empty = temp dir
	MockTools   bool   // BENCH_MOCK_TOOLS=1: mock tool world track
	Dispatch    bool   // BENCH_DISPATCH=1: dispatch track (implies mock world)
	Measure     bool   // BENCH_MEASURE=1: path_measures in responses
}

type bench struct {
	pipe     *pipeline.Service
	dispatch bool
	measure  bool
	// formatRepairs collects G2 format-guard events for the
	// current prompt (reset per prompt, like counter/bridge).
	formatMu      sync.Mutex
	formatRepairs []pipeline.FormatRepairEvent
	bridge        *fakeBridge
	counter       *countingRunner
	store         *store.Store
	world         *mockWorld // non-nil only in mock-tools mode
	cleanup       func()
}

// newBench builds the seeded store + pipeline around inner (the
// real *agent.Runner in production, a fake in tests).
func newBench(cfg benchConfig, inner pipeline.RunnerIface) (*bench, error) {
	dataDir := cfg.DataDir
	cleanup := func() {}
	if dataDir == "" {
		dir, err := os.MkdirTemp("", "tgagent-bench-*")
		if err != nil {
			return nil, err
		}
		dataDir = dir
		cleanup = func() { _ = os.RemoveAll(dir) }
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "workspace"), 0o700); err != nil {
		cleanup()
		return nil, err
	}
	st, err := store.Open(filepath.Join(dataDir, "bench.db"))
	if err != nil {
		cleanup()
		return nil, err
	}
	// Ephemeral box: the API key is encrypted at rest in the
	// throwaway DB exactly like production profiles, under a
	// bench-only master key that never leaves this process.
	sec, err := secrets.NewBox([]byte("benchadapter-ephemeral-master"))
	if err != nil {
		_ = st.Close()
		cleanup()
		return nil, err
	}
	keyEnc, err := sec.EncryptString(cfg.APIKey)
	if err != nil {
		_ = st.Close()
		cleanup()
		return nil, err
	}
	now := store.Now()
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO model_profiles(id,name,provider,base_url,model,api_key_enc,temperature,max_tokens,created_at)
		  VALUES(?,?,?,?,?,?,?,?,?)`,
			[]any{profileID, "bench", "openai-compatible", cfg.BaseURL, cfg.Model,
				keyEnc, cfg.Temperature, cfg.MaxTokens, now}},
		{`INSERT INTO accounts(id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,daily_token_budget,created_at,updated_at)
		  VALUES(?,?,?,?,?,?,1,0,?,?)`,
			[]any{accountID, "bench", "", operatorID, profileID, profileID, now, now}},
		{`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,created_at)
		  VALUES(?,?,?,?,?,1,0,0,'',?)`,
			[]any{"bench-policy", accountID, chatID, "private", "bench", now}},
	}
	for _, s := range seed {
		if _, err := st.DB().Exec(s.query, s.args...); err != nil {
			_ = st.Close()
			cleanup()
			return nil, fmt.Errorf("seed: %w", err)
		}
	}
	if err := st.SetSetting("learning_enabled", "0"); err != nil {
		_ = st.Close()
		cleanup()
		return nil, err
	}

	mem := memory.New(st)
	bridge := &fakeBridge{}
	counter := &countingRunner{inner: inner}
	pipe := &pipeline.Service{
		Store: st, Secrets: sec, Memory: mem, Runner: counter,
		Scheduler:    scheduler.New(st), // never Started: no routines fire
		DisableTools: true,
	}
	var world *mockWorld
	if cfg.MockTools || cfg.Dispatch {
		world = newMockWorld()
		pipe.DisableTools = false
		pipe.BenchTools = world.tools()
	}
	b := &bench{pipe: pipe, dispatch: cfg.Dispatch, measure: cfg.Measure,
		bridge: bridge, counter: counter, store: st, world: world,
		cleanup: func() { _ = st.Close(); cleanup() }}
	if cfg.Dispatch {
		// Dispatch track: real dispatch tools alongside the mock
		// world; zero pacing/debounce and no merge window or
		// quiet hours, so handoff delivery lands inside the
		// drain instead of being taxed by human-like delays
		// (latency in this mode excludes pacing by design).
		pipe.BenchTools = append(pipe.BenchTools, b.dispatchTools()...)
		pipe.Pacing = &pipeline.PacingConfig{}
		pipe.Debounce = &pipeline.DebounceConfig{Min: 10 * time.Millisecond, Max: 20 * time.Millisecond}
		_ = st.SetSetting("dispatch_merge_window_seconds", "0")
		_ = st.SetSetting("dispatch_quiet_start", "23")
		_ = st.SetSetting("dispatch_quiet_end", "23")
		pipe.StartDispatcher()
	}
	pipe.OnFormatRepair = func(ev pipeline.FormatRepairEvent) {
		b.formatMu.Lock()
		b.formatRepairs = append(b.formatRepairs, ev)
		b.formatMu.Unlock()
		// Optional JSON-lines side log for CTRB analysis (the
		// harness response schema has no field for this).
		if path := os.Getenv("BENCH_FORMAT_REPAIR_LOG"); path != "" {
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_ = json.NewEncoder(f).Encode(ev)
				_ = f.Close()
			}
		}
	}
	// G4 elision/recite events -> optional JSON-lines side log
	// (counts/sizes only; harness schema has no field for this).
	pipe.OnHistoryElision = func(ev pipeline.HistoryElisionEvent) {
		if path := os.Getenv("BENCH_HISTORY_ELISION_LOG"); path != "" {
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_ = json.NewEncoder(f).Encode(ev)
				_ = f.Close()
			}
		}
	}
	// G5 dynamic-injection events -> optional JSON-lines side log
	// (classification + omitted counts/runes; harness schema has
	// no field for this).
	pipe.OnDynamicInjection = func(ev pipeline.DynamicInjectionEvent) {
		if path := os.Getenv("BENCH_DYNAMIC_INJECTION_LOG"); path != "" {
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_ = json.NewEncoder(f).Encode(ev)
				_ = f.Close()
			}
		}
	}
	pipe.BridgeFor = func(id string) (core.Bridge, bool) {
		if id != accountID {
			return nil, false
		}
		return bridge, true
	}
	// Defense in depth: even if tools were re-enabled, deps point
	// at the bench data dir/workspace with no wallet/browser/cursor.
	pipe.ToolsDeps = func(string) *tools.Deps {
		return &tools.Deps{
			Store: st, Memory: mem, DataDir: dataDir,
			Workspace: filepath.Join(dataDir, "workspace"),
		}
	}
	return b, nil
}

type promptRequest struct {
	Prompt string `json:"prompt"`
}

type promptResponse struct {
	Text             string                       `json:"text"`
	Bubbles          []string                     `json:"bubbles"`
	PromptTokens     int                          `json:"prompt_tokens"`
	CompletionTokens int                          `json:"completion_tokens"`
	Calls            int                          `json:"calls"`
	GenerateCalls    int                          `json:"generate_calls"`
	ToolCalls        int                          `json:"tool_calls"`
	ToolLog          []toolLogEntry               `json:"tool_log"`
	FormatRepairs    []pipeline.FormatRepairEvent `json:"format_repairs,omitempty"`
	DispatchTasks    []dispatchTaskSummary        `json:"dispatch_tasks,omitempty"`
	DispatchDrained  *bool                        `json:"dispatch_drained,omitempty"`
	PathMeasures     map[string]*pathMeasure      `json:"path_measures,omitempty"`
	LatencyMS        int64                        `json:"latency_ms"`
	Error            string                       `json:"error"`
}

// handlePrompt runs one prompt through the full pipeline in the
// single bench session (history persists across calls).
func (b *bench) handlePrompt(ctx context.Context, prompt string) promptResponse {
	b.bridge.reset()
	b.counter.reset()
	b.formatMu.Lock()
	b.formatRepairs = nil
	b.formatMu.Unlock()
	if b.world != nil {
		b.world.beginTurn()
	}
	start := time.Now()
	text, err := b.pipe.ProcessMessageSync(ctx, core.IncomingMessage{
		AccountID: accountID, ChatID: chatID, ChatType: "private",
		SenderID: operatorID, SenderName: "bench", Text: prompt,
		At: time.Now(),
	})
	var dispatchTasks []dispatchTaskSummary
	var dispatchDrained *bool
	if b.dispatch {
		// Drain the registry: score task completion + handoff
		// delivery, not the foreground ack (design §11).
		tasks, drained := b.drainDispatch(ctx)
		dispatchTasks = tasks
		dispatchDrained = &drained
	}
	bubbles := b.bridge.snapshot()
	joined := strings.Join(bubbles, "\n")
	if joined == "" {
		joined = text
	}
	stats := b.counter.snapshot()
	b.formatMu.Lock()
	formatRepairs := append([]pipeline.FormatRepairEvent(nil), b.formatRepairs...)
	b.formatMu.Unlock()
	resp := promptResponse{
		Text: joined, Bubbles: bubbles,
		PromptTokens: stats.promptTokens, CompletionTokens: stats.completionTokens,
		Calls: stats.calls, GenerateCalls: stats.generateCalls,
		ToolCalls: stats.toolCalls,
		ToolLog:   []toolLogEntry{}, FormatRepairs: formatRepairs,
		DispatchTasks: dispatchTasks, DispatchDrained: dispatchDrained,
		LatencyMS: time.Since(start).Milliseconds(),
	}
	if b.measure || b.dispatch {
		resp.PathMeasures = b.counter.measuresSnapshot(b.dispatch)
	}
	if b.world != nil {
		resp.ToolLog = b.world.turnLog()
	}
	if resp.Bubbles == nil {
		resp.Bubbles = []string{}
	}
	if err != nil {
		resp.Error = err.Error()
	}
	return resp
}

// serve is the JSON-lines loop. One session for the whole process.
func (b *bench) serve(stdin io.Reader, stdout io.Writer, model string) error {
	enc := json.NewEncoder(stdout)
	if err := enc.Encode(map[string]any{
		"ready": true, "model": model, "tools_disabled": b.world == nil,
		"mock_tools": b.world != nil, "dispatch": b.dispatch,
		"account_id": accountID, "chat_id": chatID,
	}); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req promptRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			if err := enc.Encode(promptResponse{Bubbles: []string{},
				ToolLog: []toolLogEntry{},
				Error:   "bad request json: " + err.Error()}); err != nil {
				return err
			}
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		resp := b.handlePrompt(ctx, req.Prompt)
		cancel()
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// countingRunner wraps the pipeline's RunnerIface to attribute
// model calls and token usage to the current prompt. Token usage
// arrives via the real runner's OnUsage callback (wired in main);
// Run results also carry usage, used as a cross-check source when
// OnUsage is not wired (tests).
type countingRunner struct {
	inner pipeline.RunnerIface

	mu                sync.Mutex
	calls             int
	generateCalls     int
	toolCalls         int
	promptTokens      int
	completionTokens  int
	usageFromCallback bool
	measures          map[string]*pathMeasure
}

type runnerStats struct {
	calls, generateCalls, toolCalls, promptTokens, completionTokens int
}

func (c *countingRunner) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls, c.generateCalls, c.toolCalls = 0, 0, 0
	c.promptTokens, c.completionTokens = 0, 0
	c.measures = nil
}

func (c *countingRunner) snapshot() runnerStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return runnerStats{c.calls, c.generateCalls, c.toolCalls,
		c.promptTokens, c.completionTokens}
}

// addUsage is the *agent.Runner OnUsage sink: one call per agent
// run or utility generate, with aggregated usage.
func (c *countingRunner) addUsage(u agent.Usage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usageFromCallback = true
	c.promptTokens += u.Prompt
	c.completionTokens += u.Completion
}

func (c *countingRunner) Run(ctx context.Context, accountID string, p agent.Profile,
	instruction string, history []*agent.Message, toolList []agent.Tool,
	maxIterations int) (*agent.Result, error) {
	res, err := c.inner.Run(ctx, accountID, p, instruction, history, toolList, maxIterations)
	c.mu.Lock()
	actual := 0
	if res != nil {
		actual = res.Usage.Prompt
	}
	c.recordRunMeasure(instruction, history, toolList, actual)
	c.calls++
	if res != nil {
		c.toolCalls += res.ToolCalls
		if !c.usageFromCallback {
			c.promptTokens += res.Usage.Prompt
			c.completionTokens += res.Usage.Completion
		}
	}
	c.mu.Unlock()
	return res, err
}

func (c *countingRunner) Generate(ctx context.Context, accountID string,
	p agent.Profile, system, user string) (string, error) {
	out, err := c.inner.Generate(ctx, accountID, p, system, user)
	c.mu.Lock()
	c.recordGenerateMeasure(system, user)
	c.generateCalls++
	c.mu.Unlock()
	return out, err
}

// fakeBridge captures every bubble the pipeline sends; all other
// transport operations are no-ops. It never touches Telegram.
type fakeBridge struct {
	mu      sync.Mutex
	bubbles []string
	nextID  int
}

func (f *fakeBridge) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bubbles = nil
}

func (f *fakeBridge) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bubbles...)
}

func (f *fakeBridge) AccountID() string { return accountID }
func (f *fakeBridge) Connected() bool   { return true }
func (f *fakeBridge) SendText(_ context.Context, _ int64, text string, _ int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.bubbles = append(f.bubbles, text)
	return f.nextID, nil
}
func (f *fakeBridge) EditText(context.Context, int64, int, string) error { return nil }
func (f *fakeBridge) DeleteMessages(context.Context, int64, []int) error { return nil }
func (f *fakeBridge) React(context.Context, int64, int, string) error    { return nil }
func (f *fakeBridge) SendTyping(context.Context, int64) error            { return nil }
func (f *fakeBridge) SendPhoto(context.Context, int64, string, string) error {
	return nil
}
func (f *fakeBridge) SendDocument(context.Context, int64, string, string) error {
	return nil
}
func (f *fakeBridge) Dialogs(context.Context, int) ([]core.Dialog, error) {
	return nil, nil
}
func (f *fakeBridge) History(context.Context, int64, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) Search(context.Context, int64, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) GlobalSearch(context.Context, string, int) ([]core.HistoryMessage, error) {
	return nil, nil
}
func (f *fakeBridge) DownloadMedia(context.Context, int64, int) (*core.DownloadedMedia, error) {
	return nil, fmt.Errorf("bench bridge: media download unavailable")
}
func (f *fakeBridge) JoinChat(context.Context, string) error { return nil }
func (f *fakeBridge) LeaveChat(context.Context, int64) error { return nil }
func (f *fakeBridge) KickUser(context.Context, int64, int64, bool) error {
	return nil
}
func (f *fakeBridge) PinMessage(context.Context, int64, int) error { return nil }
func (f *fakeBridge) SendPoll(context.Context, int64, string, []string) error {
	return nil
}
func (f *fakeBridge) UpdateProfile(context.Context, string, string, string) error {
	return nil
}
func (f *fakeBridge) Stop() {}

func configFromEnv() (benchConfig, error) {
	cfg := benchConfig{
		BaseURL:   os.Getenv("BENCH_BASE_URL"),
		APIKey:    os.Getenv("BENCH_API_KEY"),
		Model:     os.Getenv("BENCH_MODEL"),
		DataDir:   os.Getenv("BENCH_DATA_DIR"),
		MockTools: os.Getenv("BENCH_MOCK_TOOLS") == "1",
		Dispatch:  os.Getenv("BENCH_DISPATCH") == "1",
		Measure:   os.Getenv("BENCH_MEASURE") == "1",
	}
	if cfg.BaseURL == "" || cfg.APIKey == "" || cfg.Model == "" {
		return cfg, fmt.Errorf("BENCH_BASE_URL, BENCH_API_KEY and BENCH_MODEL are required")
	}
	if v := os.Getenv("BENCH_TEMPERATURE"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cfg, fmt.Errorf("BENCH_TEMPERATURE: %w", err)
		}
		cfg.Temperature = f
	}
	cfg.MaxTokens = 1024
	if v := os.Getenv("BENCH_MAX_TOKENS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("BENCH_MAX_TOKENS: %w", err)
		}
		cfg.MaxTokens = n
	}
	return cfg, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "benchadapter:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := configFromEnv()
	if err != nil {
		return err
	}
	runner := &agent.Runner{}
	b, err := newBench(cfg, runner)
	if err != nil {
		return err
	}
	defer b.cleanup()
	// Usage attribution + usage_logs rows, same as cmd/server.
	// G3 tool-degradation events -> optional JSON-lines side log
	// for CTRB analysis (classification/retry/block counts; the
	// harness response schema has no field for this).
	if path := os.Getenv("BENCH_TOOL_DEGRADE_LOG"); path != "" {
		runner.Sink = toolDegradeSink{path: path}
	}
	runner.OnUsage = func(accountID string, p agent.Profile, u agent.Usage) {
		b.counter.addUsage(u)
		b.store.Usage(accountID, p.ID, p.Model, u.Prompt, u.Completion)
	}
	return b.serve(os.Stdin, os.Stdout, cfg.Model)
}

// toolDegradeSink appends tool_degrade / tool_error_recovery events
// to a JSON-lines side log; all other run events are dropped.
type toolDegradeSink struct{ path string }

func (s toolDegradeSink) OnEvent(accountID, kind, detail string) {
	if kind != "tool_degrade" && kind != "tool_error_recovery" &&
		kind != "tool_error_recovery_exhausted" {
		return
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(map[string]string{
		"account": accountID, "kind": kind, "detail": detail,
		"at": time.Now().UTC().Format(time.RFC3339),
	})
}
