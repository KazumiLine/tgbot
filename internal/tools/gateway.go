// Package tools is the tool gateway: audit-intent -> permission
// check -> execute -> audit-finish (OpenBot governance, ADR-0004).
// Every call, including rejected ones, leaves an intent row first
// (audit-first), so a crash mid-execution is still traceable.
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
	"tgagent/internal/store"
	"tgagent/internal/vault"
)

// Categories gate tool access by chat full-access policy.
const (
	CatChat     = "chat"     // conversation-level, always allowed in accepted chats
	CatTelegram = "telegram" // TG actions beyond replying
	CatHost     = "host"     // bash/files/process
	CatBrowser  = "browser"
	CatCursor   = "cursor"
	CatWallet   = "wallet"
	CatMCP      = "mcp"
)

type WalletIface interface {
	ListWalletsJSON() (string, error)
	BalancesJSON(ctx context.Context, walletID string) (string, error)
	ProposeJSON(ctx context.Context, walletID, asset, to, amount, initiator string, chatID int64, taskID string) (string, error)
}

type ScheduleIface interface {
	CreateRoutineJSON(accountID, name, kind, prompt string, chatID int64, intervalMinutes int) (string, error)
	ListRoutinesJSON(accountID string) (string, error)
	DeleteRoutineJSON(accountID, id string) (string, error)
}

type ScheduleExtIface interface {
	CreateRoutineFullJSON(accountID, inputJSON string) (string, error)
	UpdateRoutineJSON(accountID, id, inputJSON string) (string, error)
	SetEnabledJSON(accountID, id string, enabled bool) (string, error)
	TriggerRoutineJSON(ctx context.Context, accountID, id string) (string, error)
}

type WalletConnectIface interface {
	WCRequestPaymentJSON(ctx context.Context, accountID string, chatID int64, inputJSON string) (string, error)
	WCStatusJSON(id string) (string, error)
	WCListJSON(limit int) (string, error)
	WCCancelJSON(id string) (string, error)
}

type Deps struct {
	Store               *store.Store
	Bridge              core.Bridge // may be nil when account offline
	BridgeFor           func(accountID string) (core.Bridge, bool)
	Workspace           string
	BrowserDir          string
	CursorKey           string
	CursorAPIBaseURL    string
	CursorHTTPClient    *http.Client
	CursorPollInterval  time.Duration
	CursorAttachmentDir string
	// OnCursorAgentLaunched is called right after a Cursor Cloud Agent is created via API.
	OnCursorAgentLaunched func(jobID, agentID, runID, agentURL string)
	// OnCursorNotice posts a short user-visible notice (e.g. Cursor agent link or CLI fallback)
	// into the chat's progress message and returns the Telegram message ID (if sent/edited).
	OnCursorNotice func(ctx context.Context, runID, text string) int
	Memory         *memory.Service
	LettaBlocks    *letta.BlockStore
	LettaSources   *letta.SourceStore
	LettaToolRules *letta.ToolRuleStore
	OnMemoryEdit   func(runID string)
	Vault          *vault.Service
	Wallet         WalletIface
	Schedule       ScheduleIface
	WebSearchURL   string // template containing {query}; empty = DuckDuckGo HTML
	// DataDir is the platform data directory (master.key, DB,
	// admin-credentials). File-ish tools block everything under
	// it for every initiator, operator included. Filled by main.
	DataDir string
	// ToolThreshold: when the visible catalog exceeds this many
	// tools, BuildToolsForQuery narrows the loaded set (core
	// tools + selected subset; the rest via search_tools +
	// call_tool). 0 = default 40.
	ToolThreshold int
	// ToolSelector optionally picks tool names for a query from
	// the visible catalog (pipeline injects a utility-model
	// picker). Nil = keyword matching on name/description.
	ToolSelector func(query string, catalog []Spec) []string
	// Handoff executes a message_bot delegation to another
	// account (pipeline injects). Nil = handoff unavailable.
	Handoff func(ctx context.Context, tc core.ToolContext, toAccountID, task, bounds, expected string) (string, error)
	// HandoffDepth is the current delegation depth (0 = top-level
	// run). message_bot is refused at depth >= 3; the pipeline
	// sets depth+1 for the delegated run.
	// OnToolStart / OnToolEnd are optional per-run lifecycle hooks for live job observability.
	OnToolStart  func(runID, toolName, argsJSON string)
	OnToolEnd    func(runID, toolName, argsJSON, result string, err error, durationMS int64)
	HandoffDepth int
	// SpawnSubagent launches a non-blocking background subagent for this
	// account/chat (pipeline injects). Nil = unavailable.
	SpawnSubagent func(ctx context.Context, tc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string) (string, error)
	// DispatchTask / TaskStatus / TaskCancel / TaskSteer are the
	// foreground dispatcher tools (pipeline injects; nil = unavailable).
	DispatchTask func(ctx context.Context, tc core.ToolContext, brief dispatch.Brief, kind string) (string, error)
	TaskStatus   func(ctx context.Context, tc core.ToolContext, taskID string) (string, error)
	TaskCancel   func(ctx context.Context, tc core.ToolContext, taskID, reason string) (string, error)
	TaskSteer    func(ctx context.Context, tc core.ToolContext, taskID, text string) (string, error)
	// TaskResume requeues a paused/failed-transient task (pipeline
	// injects; ownership checked there like task_cancel/task_steer).
	TaskResume func(ctx context.Context, tc core.ToolContext, taskID string, extraTokenBudget int64, extraAttempts int, force bool) (string, error)
	// TaskQuestion parks a background task in waiting_input (approval=false)
	// or waiting_approval (approval=true) instead of blocking a goroutine.
	TaskQuestion func(ctx context.Context, tc core.ToolContext, question string, options []string, approval bool) (string, error)
	// DispatchCursor persists a cursor_task as a background dispatch task
	// and returns immediately. Nil (or tc.BackgroundCursor) = synchronous
	// execution, the pre-dispatcher behavior / feature-flag fallback.
	DispatchCursor func(ctx context.Context, tc core.ToolContext, req CursorTaskRequest) (string, error)
	// TaskCheckpointLookup/Record implement step checkpointing for
	// background tasks: completed write-tool steps are recorded, and on a
	// resumed attempt served from cache once instead of re-executing.
	TaskCheckpointLookup func(taskID, stepName string) (string, bool)
	TaskCheckpointRecord func(taskID, stepName, output string)
	// NotifyOperator sends a message to the operator's private chat.
	NotifyOperator func(ctx context.Context, accountID, text string) error
	// NotifyOperatorMessage is NotifyOperator that also returns the
	// operator DM chat id and the sent Telegram message id.
	NotifyOperatorMessage func(ctx context.Context, accountID, text string) (int64, int, error)
	// SendOperatorQuestion delivers an ask_person question (optionally
	// with inline option buttons tagged by approvalID) to the operator DM
	// and returns (chatID, sent message id).
	SendOperatorQuestion func(ctx context.Context, accountID, approvalID, text string, options []string) (int64, int, error)
	// RequestApproval records a pending approval (sudo/memory) and notifies operator.
	// The payload must contain a comparable pattern (for sudo: the
	// command verbatim) so approval grants can match future calls.
	RequestApproval func(ctx context.Context, tc core.ToolContext, kind, payload string) (string, error)
	// MemoryGrant reports whether an approval grant auto-approves a
	// memory proposal of this scope (pipeline.CheckGrant wiring).
	MemoryGrant func(accountID string, chatID int64, scope string) bool
	// TaintGrant reports whether a scoped grant (kind='taint')
	// covers this exact external-send pattern (taint.go).
	TaintGrant func(accountID string, chatID int64, pattern string) bool
	// TaintOnceConsume consumes a one-time taint approval token for
	// the pattern if present and unexpired. The token is bound to the
	// originating chat (and task, when the approval came from a
	// background task): another chat/task cannot spend it.
	TaintOnceConsume func(accountID string, chatID int64, taskID, pattern string) bool
	// ParkTaskForApproval parks the background task owning this run
	// in waiting_approval linked to the approval id, so the
	// operator's approve/deny signals it (taint gate).
	ParkTaskForApproval func(tc core.ToolContext, approvalID, question string) error
	// WatchManage manages the proactive watchlist (watch_manage
	// tool; pipeline enforces operator-only).
	WatchManage func(ctx context.Context, tc core.ToolContext, action, id, title, prompt string, intervalHours int, enabled bool) (string, error)
	// NotifyMemoryReview sends the 記憶待審 notice (with approve/deny
	// buttons when the helper bot is available) to the operator DM.
	// Nil = fall back to the plain-text NotifyOperator notice.
	NotifyMemoryReview func(ctx context.Context, accountID, id, scope, content string) error

	checkpointMu     sync.Mutex
	checkpointUsed   map[string]bool
	cursorOutMu      sync.Mutex
	cursorOut        map[string]CursorOutcome // per RunID, see cursor_handoff.go
	cursorMismatchMu sync.Mutex
	cursorMismatch   map[string]string // per RunID: last no-matching-worker error

	mu      sync.Mutex
	runs    map[string]*runState // per-RunID loop/handoff state
	catalog []Spec               // visible catalog from BuildToolsForQuery (incl. MCP)
	loaded  map[string]bool      // tool names loaded into the model
	askPoll time.Duration        // ask_person poll interval (tests shrink it)
	// InlineButtons sends Telegram inline keyboards via the helper bot
	// (send_buttons tool). Nil = not available.
	InlineButtons InlineButtonsIface
}

type callRecord struct {
	toolName   string
	callSig    string
	resultHash string
	isError    bool
}

// runState is per-RunID gateway state: advanced loop/no-progress/cycle
// detection and handoff quota. Different RunIDs never affect each other.
type runState struct {
	counts           map[string]int  // tool+normArgs+resultHash -> occurrences
	byCall           map[string]int  // tool+normArgs -> max identical-result count seen
	seenResults      map[string]bool // distinct resultHashes seen in this run
	recentCalls      []callRecord
	noProgressStreak int
	warnings         int
	stopReason       string // "", "repeating", "no_progress", "cycle"
	handoffCount     int
	// taint sources read this run (taint.go).
	taint map[string]bool

	// Browser retry early-stop guardrail (browser_retry_guard.go).
	bURL           string // last observed page URL
	bShots         int    // browser_screenshot calls on this page
	bActs          int    // browser_eval/click/type/fill calls on this page
	bActsSinceShot int    // interaction calls since the last screenshot
	bShotSeen      bool   // a screenshot happened on this page
	bRounds        int    // screenshot rounds preceded by >= 2 interactions
	failTool       string // tool of the current consecutive failure streak
	failStreak     int

	// Human-only browser step tracking (browser_captcha_hint.go).
	captchaSeen          string
	captchaHinted        bool
	browserHandoffCalled bool
	browserUsed          bool

	// Letta declarative ToolRuleSolver for this run.
	ruleSolver *letta.ToolRuleSolver
}

func (d *Deps) toolRuleSolverFor(rs *runState, accountID string) *letta.ToolRuleSolver {
	d.mu.Lock()
	if rs.ruleSolver != nil {
		s := rs.ruleSolver
		d.mu.Unlock()
		return s
	}
	d.mu.Unlock()
	var rules []letta.ToolRule
	if d.LettaToolRules != nil {
		rules, _ = d.LettaToolRules.Get(accountID)
	} else {
		rules = letta.DefaultToolRules()
	}
	solver := letta.NewToolRuleSolver(rules)
	d.mu.Lock()
	if rs.ruleSolver == nil {
		rs.ruleSolver = solver
	}
	s := rs.ruleSolver
	d.mu.Unlock()
	return s
}

func (d *Deps) runStateFor(runID string) *runState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.runs == nil {
		d.runs = map[string]*runState{}
	}
	rs, ok := d.runs[runID]
	if !ok {
		rs = &runState{
			counts:      map[string]int{},
			byCall:      map[string]int{},
			seenResults: map[string]bool{},
		}
		d.runs[runID] = rs
	}
	return rs
}

// LoopStopReason returns the loop-guard stop reason for runID
// ("repeating", "no_progress", "cycle", "browser_retry_limit", "same_tool_failures"), or "" if the run may continue.
func (d *Deps) LoopStopReason(runID string) string {
	if d == nil || runID == "" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rs, ok := d.runs[runID]; ok {
		return rs.stopReason
	}
	return ""
}

// canonicalJSON normalizes a JSON object so key ordering and whitespace
// do not defeat loop-detection fingerprinting.
func canonicalJSON(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return trimmed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(b)
}

// recordToolCallOutcome updates exact-repeat, A->B->A->B cycle, and
// no_progress streak trackers, returning any warning to append to tool output.
func (d *Deps) recordToolCallOutcome(rs *runState, toolName, callKey, out string, err error) string {
	errText := ""
	isErr := err != nil
	if isErr {
		errText = err.Error()
	}
	sum := sha256.Sum256([]byte(out + "\x00" + errText))
	resHash := hex.EncodeToString(sum[:])
	key := callKey + "\x00" + resHash

	d.mu.Lock()
	defer d.mu.Unlock()

	rs.counts[key]++
	repeat := rs.counts[key]
	if repeat > rs.byCall[callKey] {
		rs.byCall[callKey] = repeat
	}

	var warns []string
	if repeat == 2 {
		rs.warnings++
		warns = append(warns, fmt.Sprintf("⚠ 重複呼叫警告：此工具（%s）以相同參數已得到相同結果兩次，請換做法或用現有資料作答，不要再重複呼叫。", toolName))
	} else if repeat >= 3 {
		rs.stopReason = "repeating"
	}

	// Track no_progress: consecutive calls that either errored or produced an already-seen result.
	if isErr || rs.seenResults[resHash] {
		rs.noProgressStreak++
	} else {
		rs.seenResults[resHash] = true
		rs.noProgressStreak = 0
	}
	if rs.noProgressStreak == 5 {
		rs.warnings++
		warns = append(warns, "⚠ 無進展警告（no_progress）：已連續 5 次工具呼叫未獲得新進展或持續失敗，請立即切換做法，或整理現有資料直接回覆。")
	} else if rs.noProgressStreak >= 7 {
		rs.stopReason = "no_progress"
	}

	// Track A -> B -> A -> B call cycles.
	rs.recentCalls = append(rs.recentCalls, callRecord{
		toolName:   toolName,
		callSig:    callKey,
		resultHash: resHash,
		isError:    isErr,
	})
	if len(rs.recentCalls) > 12 {
		rs.recentCalls = rs.recentCalls[len(rs.recentCalls)-12:]
	}
	if n := len(rs.recentCalls); n >= 4 {
		a1, b1, a2, b2 := rs.recentCalls[n-4], rs.recentCalls[n-3], rs.recentCalls[n-2], rs.recentCalls[n-1]
		if a1.callSig == a2.callSig && b1.callSig == b2.callSig && a1.callSig != b1.callSig {
			rs.warnings++
			warns = append(warns, fmt.Sprintf("⚠ 循環呼叫警告（cycle）：偵測到 %s → %s → %s → %s 交替循環，請立即換做法或直接作答。",
				a1.toolName, b1.toolName, a2.toolName, b2.toolName))
			if rs.warnings >= 3 && rs.stopReason == "" {
				rs.stopReason = "cycle"
			}
		}
	}

	if rs.warnings >= 3 && rs.stopReason == "" {
		if rs.noProgressStreak >= 5 {
			rs.stopReason = "no_progress"
		} else {
			rs.stopReason = "repeating"
		}
	}

	if len(warns) == 0 {
		return ""
	}
	return "\n" + strings.Join(warns, "\n")
}

type Spec struct {
	Name     string
	Desc     string
	Category string
	Schema   string // JSON schema for parameters
	// ReadOnly marks tools with no side effects. A ReadOnly run
	// (proactive) only gets these; Execute rejects the rest.
	// Everything not explicitly marked is treated as a write.
	ReadOnly bool
	// ConcurrentSafe marks non-mutating tools (such as file_read/file_list)
	// that are safe to run in parallel within a single model step even when
	// not exposed to proactive ReadOnly runs.
	ConcurrentSafe bool
	Run            func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error)
	// RunMulti optionally returns a multimodal ToolResult (e.g. text + image)
	// via Eino's EnhancedInvokableTool interface.
	RunMulti func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (*schema.ToolResult, error)
}

// Catalog returns all built-in tool specs (for admin permission page).
func Catalog() []Spec {
	var all []Spec
	all = append(all, telegramSpecs()...)
	all = append(all, hostSpecs()...)
	all = append(all, codeLookupSpecs()...)
	all = append(all, browserSpecs()...)
	all = append(all, cursorSpecs()...)
	all = append(all, webSpecs()...)
	all = append(all, memorySpecs()...)
	all = append(all, lettaSpecs()...)
	all = append(all, peopleSpecs()...)
	all = append(all, vaultSpecs()...)
	all = append(all, secretInputSpecs()...)
	all = append(all, scheduleSpecs()...)
	all = append(all, walletSpecs()...)
	all = append(all, metaSpecs()...)
	all = append(all, subagentSpecs()...)
	all = append(all, dispatchSpecs()...)
	all = append(all, inlineButtonSpecs()...)
	return all
}

type einoTool struct {
	spec Spec
	d    *Deps
	tc   core.ToolContext
}

func (t *einoTool) IsReadOnly() bool { return t.spec.ReadOnly || t.spec.ConcurrentSafe }

func (t *einoTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{Name: t.spec.Name, Desc: t.spec.Desc}
	if t.spec.Schema != "" {
		var js jsonschema.Schema
		if err := json.Unmarshal([]byte(lenientAdvertisedSchema(t.spec.Schema)), &js); err == nil {
			info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
		}
	}
	return info, nil
}

func (t *einoTool) InvokableRun(ctx context.Context, argsJSON string, opts ...tool.Option) (string, error) {
	out, err := Execute(ctx, t.d, t.tc, t.spec, json.RawMessage(argsJSON))
	return toolResultForModel(ctx, out, err)
}

// toolResultForModel converts a recoverable tool failure into a tool
// result string handed back to the LLM, so Eino's ToolNode does not
// abort the whole agent run (e.g. bash exit status 1 from a bad SQL
// column). Execute/ExecuteMulti themselves keep returning the Go error,
// so audit_logs still records status='error' with the original output
// and error text, and direct callers keep their behaviour.
//
// Only run cancellation/deadline (ctx.Err() != nil, or the error itself
// is context.Canceled / context.DeadlineExceeded) still propagates as a
// Go error so the run stops. There is no explicit halt sentinel: sudo /
// approval requests already return a normal result string.
func toolResultForModel(ctx context.Context, out string, err error) (string, error) {
	if err == nil || toolErrorAbortsRun(ctx, err) {
		return out, err
	}
	errStr := err.Error()
	msg := "[tool error: " + errStr + "]"
	if strings.HasPrefix(errStr, "InputValidationError:") {
		msg = errStr
	}
	if strings.TrimSpace(out) != "" {
		return strings.TrimRight(out, "\n") + "\n" + msg, nil
	}
	return msg, nil
}

// validateToolArgs ensures tool arguments are a valid JSON object and
// satisfy any required parameters declared in spec.Schema.
func validateToolArgs(spec Spec, raw json.RawMessage) error {
	var parsedSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	hasSchema := false
	if strings.TrimSpace(spec.Schema) != "" {
		if err := json.Unmarshal([]byte(spec.Schema), &parsedSchema); err == nil {
			hasSchema = true
		}
	}
	acceptedHint := func() string {
		if !hasSchema || len(parsedSchema.Properties) == 0 {
			return ""
		}
		names := make([]string, 0, len(parsedSchema.Properties))
		for k := range parsedSchema.Properties {
			names = append(names, k)
		}
		sort.Strings(names)
		return " Accepted parameters: " + strings.Join(names, ", ") + "."
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		if hasSchema && len(parsedSchema.Required) > 0 {
			return fmt.Errorf("InputValidationError: tool %q missing required parameter(s): %s.%s",
				spec.Name, strings.Join(parsedSchema.Required, ", "), acceptedHint())
		}
		return nil
	}
	if !strings.HasPrefix(trimmed, "{") {
		return fmt.Errorf("InputValidationError: tool %q arguments must be a valid JSON object (got %q).%s",
			spec.Name, truncatePreview(trimmed, 80), acceptedHint())
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return fmt.Errorf("InputValidationError: tool %q arguments are not valid JSON object (%v).%s",
			spec.Name, err, acceptedHint())
	}
	if obj == nil {
		return fmt.Errorf("InputValidationError: tool %q arguments must be a non-null JSON object.%s",
			spec.Name, acceptedHint())
	}
	if hasSchema && len(parsedSchema.Required) > 0 {
		var missing []string
		for _, req := range parsedSchema.Required {
			v, ok := obj[req]
			if !ok || v == nil {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("InputValidationError: tool %q missing required parameter(s): %s.%s",
				spec.Name, strings.Join(missing, ", "), acceptedHint())
		}
	}
	return nil
}

func truncatePreview(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

func toolErrorAbortsRun(ctx context.Context, err error) bool {
	// Only abort the whole agent run when the parent run context itself
	// was canceled or hit its deadline. A single tool's internal timeout
	// (context.DeadlineExceeded / context.Canceled while ctx.Err() == nil)
	// must be returned to the model as a normal tool error so it can adapt.
	return ctx != nil && ctx.Err() != nil
}

func toolMultiResultForModel(ctx context.Context, res *schema.ToolResult, err error) (*schema.ToolResult, error) {
	if err == nil || toolErrorAbortsRun(ctx, err) {
		return res, err
	}
	text, _ := toolResultForModel(ctx, summarizeToolResult(res), err)
	parts := []schema.ToolOutputPart{}
	if res != nil {
		parts = append(parts, res.Parts...)
	}
	parts = append(parts, schema.ToolOutputPart{Type: schema.ToolPartTypeText, Text: text})
	return &schema.ToolResult{Parts: parts}, nil
}

// enhancedEinoTool implements tool.EnhancedInvokableTool for specs with RunMulti.
type enhancedEinoTool struct {
	spec Spec
	d    *Deps
	tc   core.ToolContext
}

func (t *enhancedEinoTool) IsReadOnly() bool { return t.spec.ReadOnly || t.spec.ConcurrentSafe }

func (t *enhancedEinoTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return (&einoTool{spec: t.spec, d: t.d, tc: t.tc}).Info(ctx)
}

func (t *enhancedEinoTool) InvokableRun(ctx context.Context, arg *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
	raw := ""
	if arg != nil {
		raw = arg.Text
	}
	res, err := ExecuteMulti(ctx, t.d, t.tc, t.spec, json.RawMessage(raw))
	return toolMultiResultForModel(ctx, res, err)
}

func summarizeToolResult(tr *schema.ToolResult) string {
	if tr == nil {
		return ""
	}
	var parts []string
	for _, p := range tr.Parts {
		switch p.Type {
		case schema.ToolPartTypeText:
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		case schema.ToolPartTypeImage:
			mime := "image"
			if p.Image != nil && p.Image.MIMEType != "" {
				mime = p.Image.MIMEType
			}
			parts = append(parts, "["+mime+"]")
		}
	}
	return strings.Join(parts, " ")
}

// ExecuteMulti runs a multimodal tool through the same audit-first and permission gateway as Execute.
func ExecuteMulti(ctx context.Context, d *Deps, tc core.ToolContext, spec Spec, args json.RawMessage) (*schema.ToolResult, error) {
	args = normalizeGatewayArgs(spec, args)
	if spec.RunMulti == nil {
		out, err := Execute(ctx, d, tc, spec, args)
		if err != nil {
			return nil, err
		}
		return &schema.ToolResult{Parts: []schema.ToolOutputPart{{Type: schema.ToolPartTypeText, Text: out}}}, nil
	}
	initiator := auditInitiator(tc, spec.Name)
	var intentID int64
	if d.Store != nil {
		intentID = d.Store.AuditIntentTask(tc.AccountID, initiator, spec.Name, string(args), tc.TaskID)
	}
	if d.OnToolStart != nil {
		d.OnToolStart(tc.RunID, spec.Name, string(args))
	}
	startedAt := time.Now()
	res, err := executeMultiInner(ctx, d, tc, spec, args)
	if d.OnToolEnd != nil {
		d.OnToolEnd(tc.RunID, spec.Name, string(args), summarizeToolResult(res), err, time.Since(startedAt).Milliseconds())
	}
	if d.Store != nil {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		d.Store.AuditFinish(intentID, summarizeToolResult(res), errText)
	}
	return res, err
}

func executeMultiInner(ctx context.Context, d *Deps, tc core.ToolContext, spec Spec, args json.RawMessage) (*schema.ToolResult, error) {
	if subagentDirectSendBlocked(tc, spec.Name) {
		return nil, fmt.Errorf("tool %s blocked: %s", spec.Name, subagentDirectSendErr)
	}
	if !toolAllowedByAllowlist(tc, spec.Name) {
		return nil, fmt.Errorf("tool %s is not in this run's tool allowlist", spec.Name)
	}
	if tc.ReadOnly && !spec.ReadOnly {
		return nil, fmt.Errorf("tool %s is not read-only; proactive/read-only runs cannot use it", spec.Name)
	}
	if d.Store != nil {
		var enabled int
		err := d.Store.DB().QueryRow(`SELECT enabled FROM tool_permissions WHERE account_id=? AND tool_name=?`,
			tc.AccountID, spec.Name).Scan(&enabled)
		if err == nil && enabled == 0 {
			return nil, fmt.Errorf("tool %s is disabled", spec.Name)
		}
	}
	if !categoryAllowed(tc, spec) {
		return nil, fmt.Errorf("tool %s requires a full-access chat", spec.Name)
	}
	if err := validateToolArgs(spec, args); err != nil {
		return nil, err
	}
	if err := d.taintGate(ctx, tc, spec, args); err != nil {
		return nil, err
	}
	rs := d.runStateFor(tc.RunID)
	callKey := spec.Name + "\x00" + canonicalJSON(args)
	d.mu.Lock()
	seen := rs.byCall[callKey]
	d.mu.Unlock()
	if seen >= 2 {
		return nil, fmt.Errorf("重複呼叫已封鎖：%s 以相同參數已得到相同結果兩次，請用現有資料作答，不要再呼叫此工具", spec.Name)
	}
	res, err := spec.RunMulti(ctx, d, tc, args)
	if err == nil {
		d.afterToolSuccess(tc, spec)
	}
	summary := summarizeToolResult(res)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	sum := sha256.Sum256([]byte(summary + "\x00" + errText))
	key := callKey + "\x00" + hex.EncodeToString(sum[:])
	d.mu.Lock()
	rs.counts[key]++
	if rs.counts[key] > rs.byCall[callKey] {
		rs.byCall[callKey] = rs.counts[key]
	}
	d.mu.Unlock()
	// Multimodal tools (browser_screenshot) bypass recordToolCallOutcome;
	// still feed the browser retry early-stop guardrail.
	d.probeBrowserURLAfter(tc.RunID, spec.Name)
	if bw := d.recordBrowserRetryGuard(rs, spec.Name, args, summary, err); bw != "" && res != nil {
		res.Parts = append(res.Parts, schema.ToolOutputPart{Type: schema.ToolPartTypeText, Text: strings.TrimPrefix(bw, "\n")})
	}
	if hint := d.browserHandoffHintFor(rs, tc, spec.Name, string(args), summary); hint != "" && res != nil {
		res.Parts = append(res.Parts, schema.ToolOutputPart{Type: schema.ToolPartTypeText, Text: strings.TrimPrefix(hint, "\n")})
	}
	return res, err
}

// normalizeInitiator maps tc.Initiator to the audit initiator_kind:
// operator/member are a person; routine/proactive/heartbeat/
// handoff/memory/deployment/subagent/dispatch keep their kind; empty or unrecognized
// values become "unknown".
func normalizeInitiator(initiator string) string {
	switch strings.ToLower(strings.TrimSpace(initiator)) {
	case "operator", "member", "person":
		return "person"
	case "routine", "proactive", "heartbeat", "handoff", "memory", "deployment", "subagent", "dispatch", "foreground":
		return strings.ToLower(strings.TrimSpace(initiator))
	default:
		return "unknown"
	}
}

// auditInitiator maps a run to its audit initiator_kind. Foreground
// dispatcher runs and the dispatch tools themselves are recorded as
// initiator=dispatch (design §9), never as the person whose message
// triggered the foreground turn.
func auditInitiator(tc core.ToolContext, toolName string) string {
	if tc.Foreground {
		return "dispatch"
	}
	switch toolName {
	case "dispatch_task", "task_status", "task_cancel", "task_steer", "task_resume":
		return "dispatch"
	}
	return normalizeInitiator(tc.Initiator)
}

// subagentDirectSendBlocked reports whether a background subagent run
// must not use this tool: subagents never message chats directly
// (agents-as-tools, design §0.2) — results return via handoff and the
// foreground decides what to send. Applies even with full_access and
// even when the tool was allowlisted explicitly.
func subagentDirectSendBlocked(tc core.ToolContext, name string) bool {
	if !isSubagentRun(tc) {
		return false
	}
	switch name {
	case "tg_send_message", "tg_send_photo", "tg_send_document", "tg_send_poll", "send_buttons":
		return true
	}
	return false
}

const subagentDirectSendErr = "background subagents cannot send Telegram messages directly; return the result via handoff and let the foreground send it"

// categoryAllowed is the full-access gate. Non-chat categories need
// a full-access chat or an operator/routine initiator. Heartbeat
// has NO gateway privilege: the pipeline decides via FullAccess.
// A read-only run may use read-only tools of any category
// (proactive checks read tg_history/wallet balances etc.).
func categoryAllowed(tc core.ToolContext, spec Spec) bool {
	if spec.Category == CatChat || tc.FullAccess {
		return true
	}
	if tc.Initiator == "operator" || tc.Initiator == "routine" {
		return true
	}
	if tc.ReadOnly && spec.ReadOnly {
		return true
	}
	return false
}

// normalizeGatewayArgs strips provider value-tag artifacts from
// tool arguments and coerces string values to the spec schema's
// declared numeric/boolean types (see core.NormalizeToolArgsJSON),
// so a tagged argument ("<P-106#873222df>", "<3#abcd1234>") reaches
// the tool as the value the model meant. Well-formed arguments pass
// through byte-for-byte; audit rows record the normalized form,
// which is what actually executes.
func normalizeGatewayArgs(spec Spec, args json.RawMessage) json.RawMessage {
	if len(args) == 0 {
		return args
	}
	return json.RawMessage(core.NormalizeToolArgsJSON(string(args), spec.Schema))
}

// Execute runs one tool through the gateway, audit-first: an
// intent row is written before permission checks and execution,
// then finished with the result/error. Rejections are audited the
// same way.
func Execute(ctx context.Context, d *Deps, tc core.ToolContext, spec Spec, args json.RawMessage) (string, error) {
	args = normalizeGatewayArgs(spec, args)
	initiator := auditInitiator(tc, spec.Name)
	var intentID int64
	if d.Store != nil {
		intentID = d.Store.AuditIntentTask(tc.AccountID, initiator, spec.Name, string(args), tc.TaskID)
	}
	if d.OnToolStart != nil {
		d.OnToolStart(tc.RunID, spec.Name, string(args))
	}
	startedAt := time.Now()
	// Step checkpointing for background dispatch tasks: a completed
	// write-tool step is recorded under a stable semantic name; on a
	// resumed attempt the same call is served from the checkpoint once
	// instead of re-executing its side effect (kill-9 recovery).
	stepName := ""
	if tc.TaskID != "" && !spec.ReadOnly && spec.Name != "call_tool" {
		sum := sha256.Sum256([]byte(canonicalJSON(args)))
		stepName = "tool:" + spec.Name + ":" + hex.EncodeToString(sum[:])[:16]
	}
	var out string
	var err error
	servedFromCheckpoint := false
	if stepName != "" && tc.TaskResumed && d.TaskCheckpointLookup != nil {
		if cached, ok := d.TaskCheckpointLookup(tc.TaskID, stepName); ok && d.consumeCheckpoint(tc.TaskID+"|"+stepName) {
			out = cached + "\n[checkpoint: step already completed before restart; not re-executed]"
			servedFromCheckpoint = true
		}
	}
	if !servedFromCheckpoint {
		out, err = executeInner(ctx, d, tc, spec, args)
		if err == nil && stepName != "" && d.TaskCheckpointRecord != nil {
			d.TaskCheckpointRecord(tc.TaskID, stepName, out)
		}
	}
	if d.OnToolEnd != nil {
		d.OnToolEnd(tc.RunID, spec.Name, string(args), out, err, time.Since(startedAt).Milliseconds())
	}
	if d.Store != nil {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		d.Store.AuditFinish(intentID, out, errText)
	}
	return out, err
}

func executeInner(ctx context.Context, d *Deps, tc core.ToolContext, spec Spec, args json.RawMessage) (string, error) {
	if subagentDirectSendBlocked(tc, spec.Name) {
		return "", fmt.Errorf("tool %s blocked: %s", spec.Name, subagentDirectSendErr)
	}
	// Read-only (proactive) runs: strictly read-only tools, even
	// with FullAccess.
	if !toolAllowedByAllowlist(tc, spec.Name) {
		return "", fmt.Errorf("tool %s is not in this run's tool allowlist", spec.Name)
	}
	if tc.ReadOnly && !spec.ReadOnly {
		return "", fmt.Errorf("tool %s is not read-only; proactive/read-only runs cannot use it", spec.Name)
	}
	// Permission: tool_permissions table (default enabled).
	if d.Store != nil {
		var enabled int
		err := d.Store.DB().QueryRow(`SELECT enabled FROM tool_permissions WHERE account_id=? AND tool_name=?`,
			tc.AccountID, spec.Name).Scan(&enabled)
		if err == nil && enabled == 0 {
			return "", fmt.Errorf("tool %s is disabled", spec.Name)
		}
	}
	if !categoryAllowed(tc, spec) {
		return "", fmt.Errorf("tool %s requires a full-access chat", spec.Name)
	}
	if spec.Run == nil {
		return "", fmt.Errorf("tool %s has no implementation", spec.Name)
	}
	if err := validateToolArgs(spec, args); err != nil {
		return "", err
	}
	if spec.Name != "call_tool" {
		if err := d.taintGate(ctx, tc, spec, args); err != nil {
			return "", err
		}
	}
	rs := d.runStateFor(tc.RunID)
	var solver *letta.ToolRuleSolver
	if spec.Name != "call_tool" && tc.RunID != "" {
		solver = d.toolRuleSolverFor(rs, tc.AccountID)
		if err := solver.ValidateCall(spec.Name); err != nil {
			return "", err
		}
	}
	// Loop detection: the same tool+args already produced the same
	// result twice in this run -> refuse a third execution, flag repeating,
	// and tell the model to answer from what it has. call_tool is a
	// dispatcher; the inner call is tracked instead.
	callKey := spec.Name + "\x00" + canonicalJSON(args)
	if spec.Name != "call_tool" {
		d.mu.Lock()
		seen := rs.byCall[callKey]
		if seen >= 2 && rs.stopReason == "" {
			rs.stopReason = "repeating"
		}
		d.mu.Unlock()
		if seen >= 2 {
			return "", fmt.Errorf("重複呼叫已封鎖：%s 以相同參數已得到相同結果兩次，請用現有資料作答，不要再呼叫此工具", spec.Name)
		}
	}
	out, err := runWithToolTimeout(ctx, spec.Name, func(tctx context.Context) (string, error) {
		return spec.Run(tctx, d, tc, args)
	})
	if err == nil && spec.Name != "call_tool" {
		d.afterToolSuccess(tc, spec)
	}
	warn := ""
	if spec.Name != "call_tool" {
		if err == nil && solver != nil {
			solver.RecordCall(spec.Name)
			if solver.IsTerminal(spec.Name) {
				d.mu.Lock()
				if rs.stopReason == "" {
					rs.stopReason = "terminal_tool"
				}
				d.mu.Unlock()
			}
		}
		warn = d.recordToolCallOutcome(rs, spec.Name, callKey, out, err)
		d.probeBrowserURLAfter(tc.RunID, spec.Name)
		if bw := d.recordBrowserRetryGuard(rs, spec.Name, args, out, err); bw != "" {
			warn += bw
		}
		if hint := d.browserHandoffHintFor(rs, tc, spec.Name, string(args), out); hint != "" {
			warn += hint
		}
	}
	// Observation masking: long results are stored in tool_results
	// and truncated with a result_id the model can read back via
	// tool_result_read. Exempt: tool_result_read (would re-mask
	// itself), skill_read (must return the full skill), call_tool
	// (the inner call already masked).
	if err == nil && utf8.RuneCountInString(out) > maskThreshold &&
		spec.Name != "tool_result_read" && spec.Name != "skill_read" && spec.Name != "call_tool" {
		out = d.maskResult(tc, spec.Name, args, out)
	}
	if warn != "" {
		out += warn
	}
	return out, err
}

// maskThreshold is the result length (in UTF-8 runes) above which
// observation masking stores the full text and returns a compact preview.
const (
	maskThreshold    = 4000
	maskPreviewRunes = 1200
)

// truncateRunes returns at most maxRunes valid UTF-8 runes from s without
// ever splitting a multi-byte character.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// summarizeToolOutput builds a compact structural summary (rune count,
// line count, and JSON top-level shape when valid JSON).
func summarizeToolOutput(out string, totalRunes int) string {
	lines := strings.Count(out, "\n") + 1
	summary := fmt.Sprintf("共 %d 字元 / %d 行", totalRunes, lines)
	trimmed := strings.TrimSpace(out)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return summary
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return summary
	}
	switch v := parsed.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 10 {
			keys = append(keys[:10], fmt.Sprintf("...+%d", len(keys)-10))
		}
		return fmt.Sprintf("%s | JSON object(%d keys: %s)", summary, len(v), strings.Join(keys, ", "))
	case []any:
		return fmt.Sprintf("%s | JSON array(%d items)", summary, len(v))
	default:
		return summary
	}
}

func (d *Deps) maskResult(tc core.ToolContext, toolName string, args json.RawMessage, out string) string {
	totalRunes := utf8.RuneCountInString(out)
	head := truncateRunes(out, maskPreviewRunes)
	summary := summarizeToolOutput(out, totalRunes)
	if d.Store == nil {
		return fmt.Sprintf("%s\n...[結果過長已截斷 | %s]", head, summary)
	}
	res, err := d.Store.DB().Exec(`INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at)
		VALUES(?,?,?,?,?,?)`, tc.AccountID, tc.RunID, toolName,
		truncateRunes(string(args), 4000), out, store.Now())
	if err != nil {
		return fmt.Sprintf("%s\n...[結果過長已截斷 | %s]", head, summary)
	}
	id, _ := res.LastInsertId()
	return fmt.Sprintf("%s\n...[結果過長已截斷 result_id=%d | %s；請優先用 tool_result_read(result_id=%d, pattern=\"關鍵字\") 搜尋相關行，或用 offset/limit 分段讀取，不要一次讀回全文]", head, id, summary, id)
}

// fullCatalog is builtins + this account's MCP tools (MCP tools
// are never ReadOnly: unknown side effects).
func fullCatalog(d *Deps, tc core.ToolContext) []Spec {
	specs := Catalog()
	specs = append(specs, mcpSpecs(d, tc)...)
	return specs
}

// toolAllowedByAllowlist enforces a per-run tool allowlist (foreground
// dispatcher / subagent brief). Empty allowlist = no restriction for
// direct/foreground runs; subagent dispatch always fills a non-empty
// default minimal set (pipeline.dispatchToolAllowlist), so an empty
// list never means "all tools" for a background task.
func toolAllowedByAllowlist(tc core.ToolContext, name string) bool {
	if len(tc.ToolAllowlist) == 0 {
		return true
	}
	for _, n := range tc.ToolAllowlist {
		if n == name {
			return true
		}
	}
	return false
}

// visibleSpecs applies the read-only, category and allowlist gates.
func visibleSpecs(tc core.ToolContext, specs []Spec) []Spec {
	var out []Spec
	for _, spec := range specs {
		if subagentDirectSendBlocked(tc, spec.Name) {
			continue
		}
		if !toolAllowedByAllowlist(tc, spec.Name) {
			continue
		}
		if tc.ReadOnly && !spec.ReadOnly {
			continue
		}
		if !categoryAllowed(tc, spec) {
			continue
		}
		out = append(out, spec)
	}
	return out
}

// coreToolNames are always loaded when the catalog is narrowed.
var coreToolNames = []string{
	"search_tools", "skill_read", "ask_person", "memory_search",
	"core_memory_append", "core_memory_replace", "memory_rethink",
	"archival_memory_insert", "archival_memory_search", "human_memory_update",
	"web_search", "web_fetch", "tg_history", "tg_search",
	"send_buttons", "request_secret_input", "browser_handoff",
}

// fullAccessCoreToolNames are additionally always loaded when the
// catalog is narrowed AND the run has full access. These are the
// everyday investigation / delegation / browser tools; leaving them to
// the selector caused repeated search_tools -> call_tool detours (and
// timeouts) when the selector dropped them. They are only added when
// visible, so non-full-access runs are unchanged.
var fullAccessCoreToolNames = []string{
	"bash", "cursor_task", "cursor_followup", "code_lookup", "file_read", "view_image", "tg_download_media",
	"browser_navigate", "browser_read", "browser_click", "browser_type", "browser_screenshot",
}

// BuildTools returns Eino tools for one run. Compatible wrapper:
// no query, so narrowing (if triggered) uses keyword matching on
// an empty query = core tools only.
func BuildTools(d *Deps, tc core.ToolContext) []tool.BaseTool {
	return BuildToolsForQuery(d, tc, "")
}

// BuildToolsForQuery returns Eino tools for one run, filtered by
// category/read-only access. When the visible catalog exceeds
// Deps.ToolThreshold (default 40), only core tools plus a selected
// subset (Deps.ToolSelector, else keyword match on query) are
// loaded; the rest stay discoverable via search_tools and callable
// via call_tool (which runs the full gateway). Read-only runs load
// every visible read-only tool directly (there are few, and
// call_tool is a write dispatcher they cannot use).
func BuildToolsForQuery(d *Deps, tc core.ToolContext, query string) []tool.BaseTool {
	visible := visibleSpecs(tc, fullCatalog(d, tc))
	threshold := d.ToolThreshold
	if threshold <= 0 {
		threshold = 40
	}
	loaded := visible
	if len(visible) > threshold && !tc.ReadOnly {
		loaded = narrowSpecs(d, tc, query, visible, threshold)
	}
	d.mu.Lock()
	d.catalog = visible
	d.loaded = make(map[string]bool, len(loaded))
	for _, spec := range loaded {
		d.loaded[spec.Name] = true
	}
	d.mu.Unlock()
	// Deterministic tool order (narrowing may return core tools and
	// selections in query-dependent order) keeps the request prefix
	// stable for provider prompt caches whenever the same set loads.
	sort.SliceStable(loaded, func(i, j int) bool { return loaded[i].Name < loaded[j].Name })
	out := make([]tool.BaseTool, 0, len(loaded))
	for _, spec := range loaded {
		if spec.RunMulti != nil {
			out = append(out, &enhancedEinoTool{spec: spec, d: d, tc: tc})
		} else {
			out = append(out, &einoTool{spec: spec, d: d, tc: tc})
		}
	}
	return out
}

// interactiveInitiator reports whether a run is a normal conversation
// with a person (as opposed to an unattended background run).
func interactiveInitiator(initiator string) bool {
	return normalizeInitiator(initiator) == "person"
}

func narrowSpecs(d *Deps, tc core.ToolContext, query string, visible []Spec, threshold int) []Spec {
	byName := make(map[string]Spec, len(visible))
	for _, spec := range visible {
		byName[spec.Name] = spec
	}
	var out []Spec
	seen := map[string]bool{}
	add := func(name string) {
		if spec, ok := byName[name]; ok && !seen[name] {
			seen[name] = true
			out = append(out, spec)
		}
	}
	// Core tools + call_tool are always loaded, even if that alone
	// exceeds a very small threshold; the selected subset fills
	// the remaining budget.
	for _, name := range coreToolNames {
		// ask_person is for unattended background runs only; in normal
		// conversations it stays discoverable via search_tools but is
		// not loaded by default.
		if name == "ask_person" && interactiveInitiator(tc.Initiator) {
			continue
		}
		add(name)
	}
	add("call_tool") // deferred execution for everything not loaded
	if tc.FullAccess && !tc.ReadOnly {
		for _, name := range fullAccessCoreToolNames {
			add(name)
		}
	}
	var selected []string
	if d.ToolSelector != nil {
		selected = d.ToolSelector(query, visible)
	} else {
		for _, spec := range keywordMatch(query, visible) {
			selected = append(selected, spec.Name)
		}
	}
	for _, name := range selected {
		if len(out) >= threshold {
			break
		}
		add(name)
	}
	return out
}

// catalogFor returns the visible catalog recorded by
// BuildToolsForQuery, building it on first use (direct Execute
// without a prior build, e.g. tests).
// VisibleToolNames returns the names of every tool visible to this
// run (loaded or discoverable via search_tools/call_tool), after
// the read-only and category gates. The pipeline uses it to render
// standing tool guidance only for tools the run can actually reach
// (G6 resident slimming).
func VisibleToolNames(d *Deps, tc core.ToolContext) []string {
	if d == nil {
		return nil
	}
	catalog, _ := d.catalogFor(tc)
	names := make([]string, 0, len(catalog))
	for _, spec := range catalog {
		names = append(names, spec.Name)
	}
	return names
}

func (d *Deps) catalogFor(tc core.ToolContext) ([]Spec, map[string]bool) {
	d.mu.Lock()
	catalog, loaded := d.catalog, d.loaded
	d.mu.Unlock()
	if catalog == nil {
		catalog = visibleSpecs(tc, fullCatalog(d, tc))
		d.mu.Lock()
		if d.catalog == nil {
			d.catalog = catalog
		}
		d.mu.Unlock()
	}
	return catalog, loaded
}

// keywordMatch scores specs against query tokens (name hits weigh
// more); only positive scores are returned, best first. CJK query
// runs also contribute bigrams so Chinese queries can match.
func keywordMatch(query string, specs []Spec) []Spec {
	tokens := queryTokens(query)
	if len(tokens) == 0 {
		return nil
	}
	type scored struct {
		spec  Spec
		score int
	}
	var hits []scored
	for _, spec := range specs {
		name := strings.ToLower(spec.Name)
		desc := strings.ToLower(spec.Desc)
		score := 0
		for _, tok := range tokens {
			if strings.Contains(name, tok) {
				score += 3
			}
			if strings.Contains(desc, tok) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, scored{spec, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out := make([]Spec, len(hits))
	for i, h := range hits {
		out[i] = h.spec
	}
	return out
}

func queryTokens(query string) []string {
	var tokens []string
	seen := map[string]bool{}
	add := func(tok string) {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if tok != "" && !seen[tok] {
			seen[tok] = true
			tokens = append(tokens, tok)
		}
	}
	for _, field := range strings.Fields(query) {
		add(field)
		for _, part := range strings.FieldsFunc(field, func(r rune) bool {
			return r == '_' || r == '-' || r == '/' || r == ','
		}) {
			add(part)
		}
		// CJK bigrams.
		runes := []rune(field)
		for i := 0; i+1 < len(runes); i++ {
			if runes[i] > 0x2E7F && runes[i+1] > 0x2E7F {
				add(string(runes[i : i+2]))
			}
		}
	}
	return tokens
}

// --- bash risk classification ---

type BashRisk int

const (
	RiskOK      BashRisk = iota
	RiskSudo             // needs operator confirmation
	RiskBlocked          // destructive, refused outright
)

var blockedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\brm\s+(-[a-z]*r[a-z]*f|-[a-z]*f[a-z]*r)\s+(/|/\*|~|\$HOME)(\s|$|;)`),
	regexp.MustCompile(`(?i)\bmkfs\b`),
	regexp.MustCompile(`(?i)\bdd\s+.*\bof=/dev/`),
	regexp.MustCompile(`(?i)\b(shutdown|reboot|halt|poweroff)\b`),
	regexp.MustCompile(`(?i):\(\)\s*\{\s*:\|:&\s*\};:`),
	regexp.MustCompile(`(?i)>\s*/dev/(sd|nvme|hd)`),
	regexp.MustCompile(`(?i)\bchmod\s+-R\s+777\s+/(\s|$)`),
	regexp.MustCompile(`(?i)\b(curl|wget)\b.*\|\s*(sudo\s+)?(ba)?sh\b`),
	regexp.MustCompile(`(?i)\bhistory\s+-c\b.*\brm\b`),
	// Sensitive files: shared word list with IsSensitivePath
	// (master.key / credentials / .env / *.key / *.pem / DB...).
	sensitiveBashPattern,
}

var sudoPattern = regexp.MustCompile(`(?i)(^|[;&|]\s*)sudo\b|\bsystemctl\s+(start|stop|restart|enable|disable)\b|\b(apt|apt-get|dnf|yum|pacman)\s+(install|remove|purge)\b`)

func ClassifyBash(cmd string) (BashRisk, string) {
	for _, p := range blockedPatterns {
		if p.MatchString(cmd) {
			return RiskBlocked, "destructive/sensitive command blocked by policy: " + strings.TrimSpace(cmd)
		}
	}
	if sudoPattern.MatchString(cmd) {
		return RiskSudo, "sudo/host change requires operator confirmation"
	}
	return RiskOK, ""
}

func argStr(args json.RawMessage, key string) string {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		if v {
			return "true"
		}
		return "false"
	}
	return ""
}

func argInt(args json.RawMessage, key string) int64 {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	if v, ok := m[key].(float64); ok {
		return int64(v)
	}
	if s, ok := m[key].(string); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func argBool(args json.RawMessage, key string) bool {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	v, _ := m[key].(bool)
	return v
}

func jsonOut(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func objSchema(props string, required ...string) string {
	req := ""
	if len(required) > 0 {
		quoted := make([]string, len(required))
		for i, r := range required {
			quoted[i] = fmt.Sprintf("%q", r)
		}
		req = `,"required":[` + strings.Join(quoted, ",") + `]`
	}
	return `{"type":"object","properties":{` + props + `}` + req + `}`
}

func strProp(desc string) string { return fmt.Sprintf(`{"type":"string","description":%q}`, desc) }
func intProp(desc string) string { return fmt.Sprintf(`{"type":"integer","description":%q}`, desc) }
func boolProp(desc string) string {
	return fmt.Sprintf(`{"type":"boolean","description":%q}`, desc)
}

func argIntSlice(args json.RawMessage, key string) []int {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []any:
		var out []int
		for _, item := range v {
			switch n := item.(type) {
			case float64:
				if int(n) > 0 {
					out = append(out, int(n))
				}
			case string:
				var parsed int
				if _, err := fmt.Sscanf(strings.TrimSpace(n), "%d", &parsed); err == nil && parsed > 0 {
					out = append(out, parsed)
				}
			}
		}
		return out
	case float64:
		if int(v) > 0 {
			return []int{int(v)}
		}
	}
	return nil
}

func strArrProp(desc string) string {
	return fmt.Sprintf(`{"type":"array","items":{"type":"string"},"description":%q}`, desc)
}

func intArrProp(desc string) string {
	return fmt.Sprintf(`{"type":"array","items":{"type":"integer"},"description":%q}`, desc)
}

// consumeCheckpoint reports whether this resumed run may still serve the
// named checkpoint from cache (once per Deps/run).
func (d *Deps) consumeCheckpoint(key string) bool {
	d.checkpointMu.Lock()
	defer d.checkpointMu.Unlock()
	if d.checkpointUsed == nil {
		d.checkpointUsed = map[string]bool{}
	}
	if d.checkpointUsed[key] {
		return false
	}
	d.checkpointUsed[key] = true
	return true
}
