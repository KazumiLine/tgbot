// Package dispatch is the Phase 1 dispatcher layer (docs/dispatcher-design.md):
// a durable task registry (agent_tasks / task_steps / inbox / outbox in
// SQLite) with lease/fencing, idempotency keys and wake_at, the eight-kind
// event protocol between the foreground dispatcher and background subagents,
// the task context-pack assembler, dispatch guards / deterministic pre-routing,
// and a background runner that claims queued tasks under a global concurrency
// cap. It deliberately knows nothing about Telegram, the agent loop or tools:
// pipeline supplies the executor and the delivery callback.
package dispatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Status is the task state machine (§5.1).
type Status string

const (
	StatusQueued          Status = "queued"
	StatusRunning         Status = "running"
	StatusWaitingInput    Status = "waiting_input"
	StatusWaitingApproval Status = "waiting_approval"
	StatusPaused          Status = "paused"
	StatusDone            Status = "done"
	StatusFailed          Status = "failed"
	StatusCancelled       Status = "cancelled"
)

// Terminal reports whether the status is final (failed may still be
// explicitly resumed to queued; done/cancelled never move again).
func (s Status) Terminal() bool {
	return s == StatusDone || s == StatusFailed || s == StatusCancelled
}

// Waiting reports whether the task is parked without holding a goroutine.
func (s Status) Waiting() bool {
	return s == StatusWaitingInput || s == StatusWaitingApproval
}

// transitions is the §5.1 state graph plus the retained extra moves
// (audit L1; each extra exists for a production path and is listed
// here so the design doc can record them):
//   - queued -> paused: operator/recovery parks work before it starts.
//   - running -> queued: transient retry with wake_at backoff, and
//     expired-lease reclaim requeue semantics.
//   - waiting_* -> queued: signal wake requeues for a fresh claim
//     (never waiting -> running directly: that would bypass lease
//     claim/fencing and the concurrency cap).
//   - waiting_* -> paused: waiting deadline exceeded parks the task.
//   - failed -> queued: explicit resume of a transient failure.
//
// Same-status moves are NOT legal (a no-op "transition" previously
// let terminal tasks appear movable and hid caller bugs), and
// done/cancelled are final.
var transitions = map[Status][]Status{
	StatusQueued:          {StatusRunning, StatusPaused, StatusCancelled},
	StatusRunning:         {StatusQueued, StatusWaitingInput, StatusWaitingApproval, StatusPaused, StatusDone, StatusFailed, StatusCancelled},
	StatusWaitingInput:    {StatusQueued, StatusPaused, StatusFailed, StatusCancelled},
	StatusWaitingApproval: {StatusQueued, StatusPaused, StatusFailed, StatusCancelled},
	StatusPaused:          {StatusQueued, StatusCancelled},
	StatusFailed:          {StatusQueued}, // explicit resume of a transient failure
	StatusDone:            {},
	StatusCancelled:       {},
}

// CanTransition reports whether from->to is a legal state-machine move.
// Same-status is false; terminal done/cancelled never move again.
func CanTransition(from, to Status) bool {
	if from == to {
		return false
	}
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Kind is the task kind.
type Kind string

const (
	KindSubagent   Kind = "subagent"
	KindCursor     Kind = "cursor"
	KindForeground Kind = "foreground"
	KindRoutine    Kind = "routine"
	KindHandoff    Kind = "handoff"
)

// EventKind is one of the eight protocol events (§5.2).
type EventKind string

const (
	EventDispatch        EventKind = "dispatch"
	EventProgress        EventKind = "progress"
	EventQuestion        EventKind = "question"
	EventHandoff         EventKind = "handoff"
	EventFailure         EventKind = "failure"
	EventSteer           EventKind = "steer"
	EventCancel          EventKind = "cancel"
	EventApprovalRequest EventKind = "approval_request"
)

// ValidEventKind reports whether k is one of the eight protocol events.
func ValidEventKind(k EventKind) bool {
	switch k {
	case EventDispatch, EventProgress, EventQuestion, EventHandoff,
		EventFailure, EventSteer, EventCancel, EventApprovalRequest:
		return true
	}
	return false
}

// PayloadVersion is the current inbox/outbox payload schema version.
// v2 (audit M9) enriches event data with the §5.2 design fields
// (brief summary/pack ref/allowlist/deadline, fresh token counts,
// question deadline, structured proposal ids / completed steps /
// approval action). ParseEnvelope still accepts v1 payloads already
// stored in existing databases.
const PayloadVersion = 2

// Envelope is the versioned JSON payload carried by inbox/outbox rows.
type Envelope struct {
	Version int             `json:"v"`
	Kind    EventKind       `json:"kind"`
	TaskID  string          `json:"task_id"`
	At      string          `json:"at"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// MarshalEnvelope builds a versioned payload for one event.
func MarshalEnvelope(kind EventKind, taskID string, data any) (string, error) {
	if !ValidEventKind(kind) {
		return "", fmt.Errorf("dispatch: unknown event kind %q", kind)
	}
	env := Envelope{Version: PayloadVersion, Kind: kind, TaskID: taskID, At: Now()}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return "", err
		}
		env.Data = raw
	}
	raw, err := json.Marshal(env)
	return string(raw), err
}

// ParseEnvelope decodes a stored payload, rejecting unknown versions/kinds.
// v1 payloads (pre-M9 rows) remain readable.
func ParseEnvelope(raw string) (*Envelope, error) {
	var env Envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return nil, err
	}
	if env.Version != 1 && env.Version != PayloadVersion {
		return nil, fmt.Errorf("dispatch: unsupported payload version %d", env.Version)
	}
	if !ValidEventKind(env.Kind) {
		return nil, fmt.Errorf("dispatch: unknown event kind %q", env.Kind)
	}
	return &env, nil
}

// Central dispatch constants (audit L7: previously scattered magic
// numbers; the design doc should record these values).
const (
	DefaultLeaseDuration    = 90 * time.Second // claim lease, renewed at lease/3
	DefaultRetryBackoff     = 30 * time.Second // transient-retry wake_at delay
	DefaultTaskTimeout      = 10 * time.Minute // executor timeout fallback
	SubagentTaskTimeout     = 5 * time.Minute
	CursorTaskTimeout       = 35 * time.Minute
	DefaultWaitingDeadline  = 24 * time.Hour // waiting_* wake_at when none/invalid (L2)
	ProgressNoteMaxRunes    = 200            // §5.2 progress note cap
	HandoffSummaryMaxRunes  = 2000           // §5.2 handoff summary cap
	StepSummaryMaxRunes     = 8000           // checkpoint output summary cap
	TaskTitleMaxRunes       = 120
	DefaultStaleAfter       = 15 * time.Minute // §8 stale-running window
	DefaultQueuedStuckAfter = 30 * time.Minute
	DefaultDeadlineWarn     = 30 * time.Minute
	DefaultProactiveCap     = 3 // §8 non-must-report proactive notices/day
	DefaultDigestHour       = 8
	PatrolTokenBudget       = 20000 // per-patrol token budget default
)

// ApprovalAction is the structured approval_request action (§5.2):
// what the subagent wants to do, in machine-readable form, not only
// free-text question prose.
type ApprovalAction struct {
	Kind       string `json:"kind,omitempty"` // payment|taint_send|tool|other
	Summary    string `json:"summary,omitempty"`
	Tool       string `json:"tool,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	Risk       string `json:"risk,omitempty"` // low|medium|high
}

// Event data shapes (§5.2, payload v2). Emit fills any missing design
// fields from the task row, so producers may still pass partial maps;
// these structs document the wire shape for consumers.
type DispatchEventData struct {
	Title          string   `json:"title,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	Depth          int      `json:"depth,omitempty"`
	BriefSummary   string   `json:"brief_summary,omitempty"`
	Goal           string   `json:"goal,omitempty"`
	DoneCriteria   string   `json:"done_criteria,omitempty"`
	OutputFormat   string   `json:"output_format,omitempty"`
	ContextPackRef string   `json:"context_pack_ref,omitempty"`
	ToolAllowlist  []string `json:"tool_allowlist,omitempty"`
	Deadline       string   `json:"deadline,omitempty"`
	TokenBudget    int64    `json:"token_budget,omitempty"`
	IterBudget     int      `json:"iter_budget,omitempty"`
	DeliveryMode   string   `json:"delivery_mode,omitempty"`
}

type ProgressEventData struct {
	Note      string `json:"note,omitempty"`
	TokenUsed int64  `json:"token_used"`
	IterUsed  int    `json:"iter_used,omitempty"`
}

type QuestionEventData struct {
	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
	Deadline string   `json:"deadline,omitempty"` // waiting wake_at
}

type HandoffEventData struct {
	ResultSummary     string   `json:"result_summary,omitempty"`
	ResultRef         string   `json:"result_ref,omitempty"`
	MemoryProposalIDs []string `json:"memory_proposal_ids"`
	TokenUsed         int64    `json:"token_used"`
	IterUsed          int      `json:"iter_used,omitempty"`
}

type FailureEventData struct {
	ErrorClass     string   `json:"error_class,omitempty"`
	Error          string   `json:"error,omitempty"`
	Suggestion     string   `json:"suggestion,omitempty"` // retry|resume|abandon
	CompletedSteps []string `json:"completed_steps"`
	TokenUsed      int64    `json:"token_used"`
}

type ApprovalEventData struct {
	Question   string         `json:"question,omitempty"`
	ApprovalID string         `json:"approval_id,omitempty"`
	Action     ApprovalAction `json:"action"`
	Deadline   string         `json:"deadline,omitempty"`
}

// Brief is the self-contained task brief the foreground fills in (§4.2).
// The program assembles the skeleton; the model only fills these fields.
type Brief struct {
	Title        string   `json:"title"`
	Goal         string   `json:"goal"`
	DoneCriteria string   `json:"done_criteria,omitempty"`
	OutputFormat string   `json:"output_format,omitempty"`
	Forbidden    string   `json:"forbidden,omitempty"`
	Deadline     string   `json:"deadline,omitempty"`
	TopicTags    []string `json:"topic_tags,omitempty"`
	// SelectedMessageIDs are message row ids (or TG msg ids) whose
	// verbatim text (after elision) belongs in the context pack.
	SelectedMessageIDs []int64 `json:"selected_message_ids,omitempty"`
	// ReplyToMsgID is the message this task replies to; its reply
	// chain rides into the context pack when the caller supplies it.
	ReplyToMsgID int `json:"reply_to_msg_id,omitempty"`
	// ParentPlan is the parent task's plan/todo digest (recitation,
	// §4.2 任務狀態）. Producer: the foreground may fill it; when a
	// task is created with ParentTaskID and this is empty, the
	// registry derives it from the parent row (goal + progress).
	ParentPlan string `json:"parent_plan,omitempty"`
	// EstimatedToolCalls / Independent feed the split decision
	// (ShouldSplitSubagents, §6.1): default is a single dispatch.
	EstimatedToolCalls int      `json:"estimated_tool_calls,omitempty"`
	Independent        bool     `json:"independent,omitempty"`
	ToolAllowlist      []string `json:"tool_allowlist,omitempty"`
	ReadOnly           bool     `json:"read_only,omitempty"`
	FullAccess         bool     `json:"full_access,omitempty"`
	TokenBudget        int64    `json:"token_budget,omitempty"`
	IterBudget         int      `json:"iter_budget,omitempty"`
	TimeoutMinutes     int      `json:"timeout_minutes,omitempty"`
	// Notify marks an explicit 「做完告訴我」: the result is must-report
	// and bypasses merge windows / quiet hours (§7).
	Notify bool `json:"notify,omitempty"`
	// OriginMsgID is the TG message that asked for the task; reports
	// quote it (reply) when present (§7 Telegram 呈現）.
	OriginMsgID int `json:"origin_msg_id,omitempty"`
	// Extra carries kind-specific fields (e.g. cursor workspace/prompt).
	Extra map[string]any `json:"extra,omitempty"`
}

// ExtraStr reads a string field from Brief.Extra.
func (b *Brief) ExtraStr(key string) string {
	if b == nil || b.Extra == nil {
		return ""
	}
	s, _ := b.Extra[key].(string)
	return s
}

// MemoryRef records why one memory was carried into a context pack
// (auditable selection, §4.3).
type MemoryRef struct {
	ID     string  `json:"id"`
	Score  float64 `json:"score,omitempty"`
	Source string  `json:"source,omitempty"` // scope|retrieval|pinned
}

// ContextPack is the assembled, bounded context a subagent starts from.
// It is persisted on the task row so crash recovery reuses it verbatim
// instead of re-assembling (and re-spending) it.
type ContextPack struct {
	Version    int         `json:"version"`
	Text       string      `json:"text"`
	EstTokens  int         `json:"est_tokens"`
	Trimmed    []string    `json:"trimmed,omitempty"`
	MemoryRefs []MemoryRef `json:"memory_refs,omitempty"`
	RuleIDs    []string    `json:"rule_ids,omitempty"`
	HistoryIDs []int64     `json:"history_ids,omitempty"`
	// SelectedIDs are the selected_message_ids actually carried;
	// MissingSelectedIDs were requested but not in the supplied
	// history window (caller should fetch them by id and re-pack).
	SelectedIDs        []int64 `json:"selected_ids,omitempty"`
	MissingSelectedIDs []int64 `json:"missing_selected_ids,omitempty"`
	ReplyChainIDs      []int64 `json:"reply_chain_ids,omitempty"`
	// DistilledHistory is the deterministic distillation of history
	// dropped for budget (message-id references retained, §4.3);
	// it is also rendered into Text. Stored so crash recovery
	// reuses it instead of re-distilling.
	DistilledHistory string `json:"distilled_history,omitempty"`
	// SectionTokens records per-section estimated tokens (audit
	// trail for the §4.2 section budgets).
	SectionTokens map[string]int `json:"section_tokens,omitempty"`
	GeneratedAt   string         `json:"generated_at"`
}

// Task is one agent_tasks row.
type Task struct {
	ID             string       `json:"id"`
	ParentTaskID   string       `json:"parent_task_id,omitempty"`
	ParentJobID    string       `json:"parent_job_id,omitempty"`
	JobID          string       `json:"job_id,omitempty"`
	AccountID      string       `json:"account_id"`
	ChatID         int64        `json:"chat_id"`
	ChatType       string       `json:"chat_type,omitempty"`
	SenderID       int64        `json:"sender_id,omitempty"`
	SenderName     string       `json:"sender_name,omitempty"`
	Initiator      string       `json:"initiator,omitempty"` // operator|person|routine|heartbeat|dispatch|subagent
	Kind           Kind         `json:"kind"`
	Status         Status       `json:"status"`
	Version        int64        `json:"version"`
	Title          string       `json:"title"`
	Brief          Brief        `json:"brief"`
	ContextPack    *ContextPack `json:"context_pack,omitempty"`
	ToolAllowlist  []string     `json:"tool_allowlist,omitempty"`
	ReadOnly       bool         `json:"read_only"`
	FullAccess     bool         `json:"full_access"`
	Depth          int          `json:"depth"`
	Priority       int          `json:"priority"`
	ModelProfileID string       `json:"model_profile_id,omitempty"`
	TokenBudget    int64        `json:"token_budget,omitempty"`
	TokenUsed      int64        `json:"token_used"`
	// TokenUsedCursor / TokenUsedUtility are the categorized subsets
	// of TokenUsed (audit M13: cursor and utility spend count too).
	TokenUsedCursor  int64  `json:"token_used_cursor,omitempty"`
	TokenUsedUtility int64  `json:"token_used_utility,omitempty"`
	IterBudget       int    `json:"iter_budget,omitempty"`
	IterUsed         int    `json:"iter_used,omitempty"`
	ResultSummary    string `json:"result_summary,omitempty"`
	ResultRef        string `json:"result_ref,omitempty"`
	ErrorClass       string `json:"error_class,omitempty"` // transient|permanent|budget|permission
	ErrorText        string `json:"error_text,omitempty"`
	ProgressNote     string `json:"progress_note,omitempty"`
	// ProgressAt is when the executor last reported real progress
	// (UpdateProgress / checkpoint / progress-bearing renew). Lease
	// renewals alone never move it, so heartbeat stale detection
	// (progress_at, else started_at) cannot be masked (audit M1).
	ProgressAt      string `json:"progress_at,omitempty"`
	LeaseOwner      string `json:"-"`
	LeaseUntil      string `json:"lease_until,omitempty"`
	Attempts        int    `json:"attempts"`
	MaxAttempts     int    `json:"max_attempts"`
	CancelRequested bool   `json:"cancel_requested,omitempty"`
	WakeAt          string `json:"wake_at,omitempty"`
	DeadlineAt      string `json:"deadline_at,omitempty"`
	DeliveredAt     string `json:"delivered_at,omitempty"`
	DeliveryMode    string `json:"delivery_mode,omitempty"` // steer|wake|notify_only|silent
	IdempotencyKey  string `json:"idempotency_key,omitempty"`
	CreatedAt       string `json:"created_at"`
	StartedAt       string `json:"started_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
}

// Step is one task_steps checkpoint row. StepName is a stable semantic
// name (llm:3, tool:bash:<hash>, cursor:launched), never a bare sequence.
type Step struct {
	TaskID        string `json:"task_id"`
	StepName      string `json:"step_name"`
	Seq           int64  `json:"seq"`
	InputDigest   string `json:"input_digest,omitempty"`
	OutputSummary string `json:"output_summary,omitempty"`
	OutputRef     string `json:"output_ref,omitempty"`
	ErrorText     string `json:"error_text,omitempty"`
	TokenUsed     int64  `json:"token_used,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// InboxEvent is one inbox row (signal/update into the dispatcher or a task).
type InboxEvent struct {
	ID          int64     `json:"id"`
	AccountID   string    `json:"account_id"`
	ChatID      int64     `json:"chat_id"`
	TaskID      string    `json:"task_id,omitempty"`
	Kind        EventKind `json:"kind"`
	PayloadJSON string    `json:"payload_json"`
	DedupeKey   string    `json:"dedupe_key,omitempty"`
	Status      string    `json:"status"` // pending|processed
	CreatedAt   string    `json:"created_at"`
	ProcessedAt string    `json:"processed_at,omitempty"`
}

// OutboxEvent is one outbox row (delivery intent written before sending).
type OutboxEvent struct {
	ID          int64     `json:"id"`
	AccountID   string    `json:"account_id"`
	ChatID      int64     `json:"chat_id"`
	TaskID      string    `json:"task_id,omitempty"`
	Kind        EventKind `json:"kind,omitempty"` // envelope kind for bare payloads
	PayloadJSON string    `json:"payload_json"`
	DedupeKey   string    `json:"dedupe_key,omitempty"`
	Status      string    `json:"status"` // pending|sent
	CreatedAt   string    `json:"created_at"`
	SentAt      string    `json:"sent_at,omitempty"`
}

// Now returns the current UTC time in the store's RFC3339 format.
func Now() string { return time.Now().UTC().Format(time.RFC3339) }

func nowPlus(d time.Duration) string {
	return time.Now().UTC().Add(d).Format(time.RFC3339)
}

// TruncateRunes caps s at max runes with an ellipsis marker.
func TruncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if max <= 0 || len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// EstimateTokens approximates tokens as runes/2, matching the pipeline's
// existing estimator so budgets are comparable across layers.
func EstimateTokens(s string) int { return len([]rune(s)) / 2 }

func jsonUnmarshal(raw []byte, v any) error { return json.Unmarshal(raw, v) }

// ParseBoolSetting is the single boolean-setting parser (audit M17:
// three ad-hoc parsers disagreed). Accepts 1/true/yes/on and
// 0/false/no/off (case-insensitive); anything else returns def.
func ParseBoolSetting(s string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// TaipeiLocation is the operator timezone for all daily accounting
// (proactive caps, digest dates, token-ledger days) so cap dates
// never depend on the process timezone (audit M6).
func TaipeiLocation() *time.Location {
	if loc, err := time.LoadLocation("Asia/Taipei"); err == nil {
		return loc
	}
	return time.FixedZone("Asia/Taipei", 8*60*60)
}

// ProactiveDate is the Asia/Taipei calendar date (YYYY-MM-DD) used as
// the daily-cap bucket key everywhere.
func ProactiveDate(now time.Time) string {
	return now.In(TaipeiLocation()).Format("2006-01-02")
}

// ParseDeadline parses a brief/waiting deadline. Free-text deadlines
// ("明天早上") do not parse: callers fall back to
// DefaultWaitingDeadline instead of storing an unparseable wake_at
// that heartbeat could never fire on (audit L2).
func ParseDeadline(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, TaipeiLocation()); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// WaitingWakeAt resolves a waiting task's wake_at: the parsed
// deadline when valid (even if already past — heartbeat then parks
// it immediately), else now+24h. A waiting task therefore never
// waits forever, and an overdue deadline is never silently extended.
func WaitingWakeAt(deadline string, now time.Time) string {
	if t, ok := ParseDeadline(deadline); ok {
		return t.UTC().Format(time.RFC3339)
	}
	return now.UTC().Add(DefaultWaitingDeadline).Format(time.RFC3339)
}
