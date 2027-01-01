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

var transitions = map[Status][]Status{
	StatusQueued:          {StatusRunning, StatusPaused, StatusCancelled, StatusFailed},
	StatusRunning:         {StatusQueued, StatusWaitingInput, StatusWaitingApproval, StatusPaused, StatusDone, StatusFailed, StatusCancelled},
	StatusWaitingInput:    {StatusQueued, StatusRunning, StatusPaused, StatusFailed, StatusCancelled},
	StatusWaitingApproval: {StatusQueued, StatusRunning, StatusPaused, StatusFailed, StatusCancelled},
	StatusPaused:          {StatusQueued, StatusCancelled, StatusFailed},
	StatusFailed:          {StatusQueued}, // explicit resume of a transient failure
	StatusDone:            {},
	StatusCancelled:       {},
}

// CanTransition reports whether from->to is a legal state-machine move.
func CanTransition(from, to Status) bool {
	if from == to {
		return true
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
const PayloadVersion = 1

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
func ParseEnvelope(raw string) (*Envelope, error) {
	var env Envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return nil, err
	}
	if env.Version != PayloadVersion {
		return nil, fmt.Errorf("dispatch: unsupported payload version %d", env.Version)
	}
	if !ValidEventKind(env.Kind) {
		return nil, fmt.Errorf("dispatch: unknown event kind %q", env.Kind)
	}
	return &env, nil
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
	SelectedMessageIDs []int64  `json:"selected_message_ids,omitempty"`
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
	Version     int         `json:"version"`
	Text        string      `json:"text"`
	EstTokens   int         `json:"est_tokens"`
	Trimmed     []string    `json:"trimmed,omitempty"`
	MemoryRefs  []MemoryRef `json:"memory_refs,omitempty"`
	RuleIDs     []string    `json:"rule_ids,omitempty"`
	HistoryIDs  []int64     `json:"history_ids,omitempty"`
	GeneratedAt string      `json:"generated_at"`
}

// Task is one agent_tasks row.
type Task struct {
	ID              string       `json:"id"`
	ParentTaskID    string       `json:"parent_task_id,omitempty"`
	ParentJobID     string       `json:"parent_job_id,omitempty"`
	JobID           string       `json:"job_id,omitempty"`
	AccountID       string       `json:"account_id"`
	ChatID          int64        `json:"chat_id"`
	ChatType        string       `json:"chat_type,omitempty"`
	SenderID        int64        `json:"sender_id,omitempty"`
	SenderName      string       `json:"sender_name,omitempty"`
	Initiator       string       `json:"initiator,omitempty"` // operator|person|routine|heartbeat|dispatch|subagent
	Kind            Kind         `json:"kind"`
	Status          Status       `json:"status"`
	Version         int64        `json:"version"`
	Title           string       `json:"title"`
	Brief           Brief        `json:"brief"`
	ContextPack     *ContextPack `json:"context_pack,omitempty"`
	ToolAllowlist   []string     `json:"tool_allowlist,omitempty"`
	ReadOnly        bool         `json:"read_only"`
	FullAccess      bool         `json:"full_access"`
	Depth           int          `json:"depth"`
	Priority        int          `json:"priority"`
	ModelProfileID  string       `json:"model_profile_id,omitempty"`
	TokenBudget     int64        `json:"token_budget,omitempty"`
	TokenUsed       int64        `json:"token_used"`
	IterBudget      int          `json:"iter_budget,omitempty"`
	ResultSummary   string       `json:"result_summary,omitempty"`
	ResultRef       string       `json:"result_ref,omitempty"`
	ErrorClass      string       `json:"error_class,omitempty"` // transient|permanent|budget|permission
	ErrorText       string       `json:"error_text,omitempty"`
	ProgressNote    string       `json:"progress_note,omitempty"`
	LeaseOwner      string       `json:"-"`
	LeaseUntil      string       `json:"lease_until,omitempty"`
	Attempts        int          `json:"attempts"`
	MaxAttempts     int          `json:"max_attempts"`
	CancelRequested bool         `json:"cancel_requested,omitempty"`
	WakeAt          string       `json:"wake_at,omitempty"`
	DeadlineAt      string       `json:"deadline_at,omitempty"`
	DeliveredAt     string       `json:"delivered_at,omitempty"`
	DeliveryMode    string       `json:"delivery_mode,omitempty"` // steer|wake|notify_only|silent
	IdempotencyKey  string       `json:"idempotency_key,omitempty"`
	CreatedAt       string       `json:"created_at"`
	StartedAt       string       `json:"started_at,omitempty"`
	FinishedAt      string       `json:"finished_at,omitempty"`
	UpdatedAt       string       `json:"updated_at,omitempty"`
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
	ID          int64  `json:"id"`
	AccountID   string `json:"account_id"`
	ChatID      int64  `json:"chat_id"`
	TaskID      string `json:"task_id,omitempty"`
	PayloadJSON string `json:"payload_json"`
	DedupeKey   string `json:"dedupe_key,omitempty"`
	Status      string `json:"status"` // pending|sent
	CreatedAt   string `json:"created_at"`
	SentAt      string `json:"sent_at,omitempty"`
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
