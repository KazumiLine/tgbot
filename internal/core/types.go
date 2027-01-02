// Package core holds shared types and interfaces to avoid import cycles.
package core

import (
	"context"
	"time"
)

// IncomingMessage is a normalized Telegram message from any chat.
type IncomingMessage struct {
	AccountID  string
	ChatID     int64
	ChatType   string // private | group | supergroup | channel
	ChatTitle  string
	SenderID   int64
	SenderName string
	// SenderUsername is the sender's @username without "@" (may be empty).
	SenderUsername string
	Text           string
	MsgID          int
	ReplyToID      int
	ReplyQuote     string
	Mentioned      bool
	// IsButtonCallback marks a press of an inline button the assistant
	// sent; it always counts as directly addressing the bot.
	IsButtonCallback bool
	Mentions         string
	MediaPath        string
	MediaMIME        string
	IsOperator       bool
	At               time.Time
	// Edited marks a Telegram message-edit update (the text is the new
	// text). EditHide is Telegram's flag for edits not shown as edited
	// to users (e.g. link-preview generation).
	Edited   bool
	EditHide bool
}

// Dialog is a chat summary for admin/policy selection.
type Dialog struct {
	ChatID   int64  `json:"chat_id"`
	ChatType string `json:"chat_type"`
	Title    string `json:"title"`
	Unread   int    `json:"unread"`
	LastText string `json:"last_text,omitempty"`
}

// HistoryMessage is one message from Telegram history/search.
type HistoryMessage struct {
	ChatID     int64            `json:"chat_id,omitempty"`
	MsgID      int              `json:"msg_id"`
	SenderID   int64            `json:"sender_id"`
	SenderName string           `json:"sender_name"`
	Text       string           `json:"text"`
	At         time.Time        `json:"at"`
	Outgoing   bool             `json:"outgoing"`
	Media      *MediaAttachment `json:"media,omitempty"`
}

// Bridge is the Telegram transport for one Agent account.
// Implemented by internal/telegram (gotd/td MTProto).
type Bridge interface {
	AccountID() string
	Connected() bool
	SendText(ctx context.Context, chatID int64, text string, replyTo int) (int, error)
	EditText(ctx context.Context, chatID int64, msgID int, text string) error
	DeleteMessages(ctx context.Context, chatID int64, msgIDs []int) error
	React(ctx context.Context, chatID int64, msgID int, emoji string) error
	SendTyping(ctx context.Context, chatID int64) error
	SendPhoto(ctx context.Context, chatID int64, path, caption string) error
	SendDocument(ctx context.Context, chatID int64, path, caption string) error
	Dialogs(ctx context.Context, limit int) ([]Dialog, error)
	History(ctx context.Context, chatID int64, limit int) ([]HistoryMessage, error)
	Search(ctx context.Context, chatID int64, query string, limit int) ([]HistoryMessage, error)
	GlobalSearch(ctx context.Context, query string, limit int) ([]HistoryMessage, error)
	DownloadMedia(ctx context.Context, chatID int64, msgID int) (*DownloadedMedia, error)
	JoinChat(ctx context.Context, link string) error
	LeaveChat(ctx context.Context, chatID int64) error
	KickUser(ctx context.Context, chatID, userID int64, ban bool) error
	PinMessage(ctx context.Context, chatID int64, msgID int) error
	SendPoll(ctx context.Context, chatID int64, question string, options []string) error
	UpdateProfile(ctx context.Context, firstName, lastName, bio string) error
	Stop()
}

// LoginState is the wizard state for Telegram login.
type LoginState struct {
	Stage     string `json:"stage"` // idle|waiting_qr|waiting_code|waiting_2fa|done|error
	QRURL     string `json:"qr_url,omitempty"`
	Phone     string `json:"phone,omitempty"`
	Error     string `json:"error,omitempty"`
	UserID    int64  `json:"user_id,omitempty"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
}

// ToolContext carries per-run context into tool execution.
type ToolContext struct {
	AccountID  string
	ChatID     int64
	ChatType   string
	Initiator  string // operator | member | routine | proactive | heartbeat | handoff | memory | deployment
	SenderID   int64
	SenderName string
	FullAccess bool
	// ReadOnly restricts the run to read-only tools (proactive
	// checks): BuildTools only offers Spec.ReadOnly tools and
	// Execute rejects the rest, regardless of FullAccess.
	ReadOnly bool
	// UserText is the verbatim text the person sent for this turn (a
	// debounced batch joined by newlines). cursor_task starts the Cursor
	// prompt with it, then appends supplementary notes and safety constraints.
	UserText string
	// RunID identifies one agent run; loop detection and handoff
	// quotas are scoped to it. Empty shares one bucket per Deps.
	RunID string
	// TriggerMsgID and ReplyToID identify the triggering Telegram message and
	// the message it replied to (for Cursor attachment forwarding and follow-up routing).
	TriggerMsgID int
	ReplyToID    int
	// Mentioned marks a trigger message that directly addressed the
	// agent (@mention or inline-button press). Admission
	// classification (dispatch authz) reads it as the addressing
	// fact; synthetic/background runs leave it false.
	Mentioned bool
	// JudgmentSelected marks a group turn whose triggering message
	// (the turn target) was selected by the per-message addressee
	// judgment: to_bot, or an in-scope open_question nobody is
	// already handling. Admission classification treats it as an
	// explicit mandate for that message only.
	JudgmentSelected bool
	MediaPath   string
	MediaMIME   string
	BatchMsgIDs []int
	// TaskID is the durable dispatch task owning this run (empty for
	// foreground/direct runs). Audit rows and memory proposals are
	// stamped with it; initiator=subagent runs always carry one.
	TaskID string
	// ToolAllowlist, when non-empty, restricts the run to exactly these
	// tools (foreground dispatcher / subagent brief allowlist). The
	// gateway hides and rejects everything else, call_tool included.
	ToolAllowlist []string
	// Foreground marks a restricted dispatcher run (dispatch + read-only
	// lookup only; no bash/browser/wallet).
	Foreground bool
	// BackgroundCursor marks the background cursor-task executor run:
	// cursor_task executes synchronously there instead of re-dispatching.
	BackgroundCursor bool
	// TaskResumed marks a task attempt after the first: completed tool
	// checkpoints may be served from the checkpoint cache once instead
	// of re-executing side effects.
	TaskResumed bool
	// TaskLeaseOwner is the dispatch lease owner of the owning task
	// attempt (empty outside background tasks); question/approval
	// parking is fenced to it (dispatch.Registry.ParkTask).
	TaskLeaseOwner string
}

// EventSink receives agent run events (for logging/usage).
type EventSink interface {
	OnEvent(accountID, kind, detail string)
}
