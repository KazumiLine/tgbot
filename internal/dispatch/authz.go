package dispatch

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Authorization semantics core.
//
// The concepts here (admission table with explicit/inferred/ignore
// strength, versioned Policy, immutable Mandate recording the policy
// version it was granted under, resume revalidation, observe-mode
// would-accept decisions, context-only subscriptions with follow-up
// ownership/handback, a worker slot reserved for human messages, and
// a hard ack length cap) are adapted from the design of
// dsh-superagent-prototype (MIT License, DeepSeek Harness team;
// see continuous-task-reliability/DSH_VS_TGBOT.md 可借清單 1/2/3/5/6).
// This is a clean-room reimplementation for tgbot's dispatch
// registry; no upstream code is copied.
//
// Nothing here weakens the existing guard/taint/payment gates:
// admission strength only ever *narrows* what a dispatch may do
// (inferred can never carry full_access or cursor scope, payment is
// never mandate-authorized and always goes through the existing
// operator-private confirmation), and every pre-existing caller that
// supplies no admission input keeps its current behavior except
// where a mandate/policy row exists and says otherwise.

// ---------------------------------------------------------------------------
// Admission table
// ---------------------------------------------------------------------------

// SourceKind classifies where a piece of work originates. The caller
// (pipeline) is responsible for classifying honestly from verified
// facts (operator identity, accepted-chat list, bot list); this
// package only maps the classification to a strength.
type SourceKind string

const (
	SourceOperatorDM   SourceKind = "operator_dm"   // operator private message
	SourceAcceptedChat SourceKind = "accepted_chat" // accepted chat (group or private)
	SourceGroupOther   SourceKind = "group_other"   // non-accepted group / other member
	SourceBot          SourceKind = "bot"           // another bot account
	SourceSchedule     SourceKind = "schedule"      // operator-created schedule/routine
	SourcePatrol       SourceKind = "patrol"        // proactive watchlist patrol
	SourceWebhook      SourceKind = "webhook"       // external webhook trigger
	SourceSubagent     SourceKind = "subagent"      // nested dispatch from a subagent
)

// AllSourceKinds lists every source kind (exhaustive tests iterate it).
var AllSourceKinds = []SourceKind{
	SourceOperatorDM, SourceAcceptedChat, SourceGroupOther, SourceBot,
	SourceSchedule, SourcePatrol, SourceWebhook, SourceSubagent,
}

// ValidSourceKind reports whether s is a known source kind.
func ValidSourceKind(s SourceKind) bool {
	for _, k := range AllSourceKinds {
		if k == s {
			return true
		}
	}
	return false
}

// Strength is how strongly a source authorizes work.
//
//   - explicit: a human directly asked for this work. May carry
//     full_access/cursor scope (when the chat itself is full-access).
//   - inferred: work is authorized by standing configuration or
//     indirect addressing, not a direct human ask. Capped at
//     standard scope: never full_access, never cursor.
//   - ignore: not authorized to start work at all.
type Strength string

const (
	StrengthExplicit Strength = "explicit"
	StrengthInferred Strength = "inferred"
	StrengthIgnore   Strength = "ignore"
)

// Rank orders strengths for downgrade comparison (ignore < inferred
// < explicit). Unknown values rank as ignore (fail closed).
func (s Strength) Rank() int {
	switch s {
	case StrengthExplicit:
		return 2
	case StrengthInferred:
		return 1
	default:
		return 0
	}
}

// AdmissionInput is one admission-table lookup.
//
//   - InAllowlist: the sender/chat/schedule/bot is on the relevant
//     allowed list (accepted chats, bot list, registered schedule).
//   - Addressing: the message addresses the agent (mention/reply/
//     direct command), as opposed to ambient group chatter.
//   - FullAccess: the originating chat holds full_access. This never
//     raises strength; it only gates full_access/cursor *scope* for
//     explicit work (see AuthorizeScope).
//   - Verified: the trigger is authenticated (webhook signature /
//     shared secret verified by the caller). Only webhooks need it.
type AdmissionInput struct {
	Source      SourceKind
	InAllowlist bool
	Addressing  bool
	FullAccess  bool
	Verified    bool
}

// AdmissionResult is the admission verdict with its reason.
type AdmissionResult struct {
	Strength Strength
	Reason   string
}

// EvaluateAdmission is the admission table as a pure function:
// source kind × allowlist × addressing → strength.
//
//	operator_dm    explicit (identity already verified by caller;
//	               allowlist/addressing/fullAccess are moot)
//	accepted_chat  allowlisted+addressing → explicit
//	               allowlisted, ambient   → inferred
//	               other member addressing→ inferred (cap: a group
//	               member who is not allowlisted can never be
//	               explicit, even in an accepted chat)
//	               other member, ambient  → ignore
//	group_other    ignore, unconditionally (if the chat were
//	               accepted it would classify as accepted_chat;
//	               a contradictory classification fails closed)
//	bot            allowlisted+addressing → inferred (hard cap:
//	               a bot can never be explicit); else ignore
//	schedule       registered (allowlisted) → inferred; else ignore
//	patrol         registered (allowlisted) → inferred; else ignore
//	webhook        verified AND allowlisted → inferred; else ignore
//	subagent       parent-authorized (allowlisted) → inferred
//	               (hard cap: nested work inherits at most
//	               inferred, whatever the parent held); else ignore
//	unknown        ignore (fail closed)
//
// FullAccess never changes the result: privilege of the chat is not
// evidence that a human asked for this work.
func EvaluateAdmission(in AdmissionInput) AdmissionResult {
	switch in.Source {
	case SourceOperatorDM:
		return AdmissionResult{StrengthExplicit, "operator private message: explicit"}
	case SourceAcceptedChat:
		switch {
		case in.InAllowlist && in.Addressing:
			return AdmissionResult{StrengthExplicit, "accepted chat, allowlisted sender addressing the agent: explicit"}
		case in.InAllowlist:
			return AdmissionResult{StrengthInferred, "accepted chat, allowlisted sender not addressing: inferred"}
		case in.Addressing:
			return AdmissionResult{StrengthInferred, "accepted chat, non-allowlisted member addressing: inferred (cap)"}
		default:
			return AdmissionResult{StrengthIgnore, "accepted chat, non-allowlisted member ambient chatter: ignore"}
		}
	case SourceGroupOther:
		return AdmissionResult{StrengthIgnore, "non-accepted group: ignore"}
	case SourceBot:
		if in.InAllowlist && in.Addressing {
			return AdmissionResult{StrengthInferred, "allowlisted bot addressing the agent: inferred (bot cap)"}
		}
		return AdmissionResult{StrengthIgnore, "bot not allowlisted or not addressing: ignore"}
	case SourceSchedule:
		if in.InAllowlist {
			return AdmissionResult{StrengthInferred, "registered schedule: inferred"}
		}
		return AdmissionResult{StrengthIgnore, "unregistered schedule: ignore"}
	case SourcePatrol:
		if in.InAllowlist {
			return AdmissionResult{StrengthInferred, "registered patrol: inferred"}
		}
		return AdmissionResult{StrengthIgnore, "unregistered patrol: ignore"}
	case SourceWebhook:
		if in.Verified && in.InAllowlist {
			return AdmissionResult{StrengthInferred, "verified allowlisted webhook: inferred"}
		}
		return AdmissionResult{StrengthIgnore, "webhook unverified or not allowlisted: ignore"}
	case SourceSubagent:
		if in.InAllowlist {
			return AdmissionResult{StrengthInferred, "parent-authorized subagent dispatch: inferred (cap)"}
		}
		return AdmissionResult{StrengthIgnore, "subagent without parent authorization: ignore"}
	default:
		return AdmissionResult{StrengthIgnore, fmt.Sprintf("unknown source kind %q: ignore (fail closed)", in.Source)}
	}
}

// Scope is the privilege scope a mandate/dispatch asks for.
type Scope string

const (
	ScopeReadOnly   Scope = "read_only"
	ScopeStandard   Scope = "standard"
	ScopeFullAccess Scope = "full_access"
	ScopeCursor     Scope = "cursor"
	// ScopePayment is never mandate-authorized: payment always goes
	// through the existing intent + operator-private confirmation.
	ScopePayment Scope = "payment"
)

// ValidScope reports whether s is a known scope.
func ValidScope(s Scope) bool {
	switch s {
	case ScopeReadOnly, ScopeStandard, ScopeFullAccess, ScopeCursor, ScopePayment:
		return true
	}
	return false
}

// AuthorizeScope decides whether strength may carry scope.
// fullAccess is the originating chat's full_access standing; it is
// required in addition to explicit strength for full_access/cursor
// (explicit alone is not host privilege, and host privilege alone
// is not an explicit ask).
func AuthorizeScope(strength Strength, scope Scope, fullAccess bool) (bool, string) {
	if !ValidScope(scope) {
		return false, fmt.Sprintf("unknown scope %q (fail closed)", scope)
	}
	if scope == ScopePayment {
		return false, "payment is never mandate-authorized; existing operator-private confirmation applies"
	}
	switch strength {
	case StrengthExplicit:
		if (scope == ScopeFullAccess || scope == ScopeCursor) && !fullAccess {
			return false, fmt.Sprintf("explicit strength but chat is not full_access: %s denied", scope)
		}
		return true, "explicit strength carries " + string(scope)
	case StrengthInferred:
		if scope == ScopeFullAccess || scope == ScopeCursor {
			return false, fmt.Sprintf("inferred strength is capped at standard scope: %s denied", scope)
		}
		return true, "inferred strength carries " + string(scope)
	default:
		return false, "ignore strength authorizes no work"
	}
}

// ---------------------------------------------------------------------------
// Ack cap
// ---------------------------------------------------------------------------

// AckMaxRunes caps a dispatch ack bubble. Acks are receipts, not
// reports: one short line, never a wall of text.
const AckMaxRunes = 100

// TruncateAck normalizes an ack to a single line of at most
// AckMaxRunes runes (ellipsis included in the cap).
func TruncateAck(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= AckMaxRunes {
		return s
	}
	return string(r[:AckMaxRunes-1]) + "…"
}

// ---------------------------------------------------------------------------
// Human-reserved worker slot
// ---------------------------------------------------------------------------

// IsHumanInitiator reports whether a task was initiated by a human
// message (operator/person). Only human-initiated work may take the
// reserved last worker slot.
func IsHumanInitiator(initiator string) bool {
	return initiator == "operator" || initiator == "person"
}

// IsBackgroundInitiator reports whether a task is background work
// (heartbeat patrol / routine) that must never occupy every slot.
func IsBackgroundInitiator(initiator string) bool {
	return initiator == "heartbeat" || initiator == "routine"
}

// CanClaimSlot is the pure concurrency-slot rule used by claimTx:
// background (and any non-human) work may occupy at most capN-1
// slots, reserving one slot so a human message can always start or
// resume work. Human work may use the full cap.
//
// Starvation guard: at capN<=1 the reserve would leave background
// work zero slots forever, so a non-human claim is allowed when no
// human task is waiting to claim (humanWaiting=false). The moment a
// human task queues, the single slot is reserved for it again.
func CanClaimSlot(initiator string, activeTotal, activeNonHuman, capN int, humanWaiting bool) (bool, string) {
	capN = ClampConcurrency(capN)
	if activeTotal >= capN {
		return false, "concurrency cap reached"
	}
	if IsHumanInitiator(initiator) {
		return true, "human-initiated: may use reserved slot"
	}
	if activeNonHuman >= capN-1 {
		if capN <= 1 && !humanWaiting {
			return true, "cap=1 and no human task waiting: background may use the slot"
		}
		return false, "last worker slot reserved for human-initiated work"
	}
	return true, "non-human slot available"
}

// ---------------------------------------------------------------------------
// Policy / Mandate / Decision / Subscription storage
// ---------------------------------------------------------------------------

// AcceptMode is the policy's auto-acceptance mode for proactive /
// inferred work. Operator explicit dispatch is not gated by it
// (that is a direct human ask, not auto-acceptance); resume of a
// mandated task is blocked by AcceptOff (see RevalidateMandate).
type AcceptMode string

const (
	AcceptOff     AcceptMode = "off"     // accept no proactive/inferred work
	AcceptObserve AcceptMode = "observe" // record would-accept decisions, run nothing
	AcceptAuto    AcceptMode = "auto"    // accept and run
)

// ValidAcceptMode reports whether m is a known accept mode.
func ValidAcceptMode(m AcceptMode) bool {
	return m == AcceptOff || m == AcceptObserve || m == AcceptAuto
}

// Policy is one version of the acceptance policy. Versions only
// increase; a mandate records the version it was granted under, and
// a policy change does not retroactively revoke running work — it
// takes effect at the next acceptance/resume revalidation.
type Policy struct {
	Version    int64      `json:"version"`
	AcceptMode AcceptMode `json:"accept_mode"`
	UpdatedAt  string     `json:"updated_at"`
	Note       string     `json:"note,omitempty"`
}

// DefaultPolicy applies when no policy row exists. It is auto, not
// observe: tgbot proactive work is already opt-in behind
// dispatch_proactive_enabled (default off), so an observe default
// here would silently double-gate an operator who explicitly
// enabled patrols. Observe is available via SetPolicy for the
// dsh-style "watch decisions before enabling" rollout.
func DefaultPolicy() Policy {
	return Policy{Version: 0, AcceptMode: AcceptAuto, Note: "default (no policy row)"}
}

// Mandate is the immutable authorization record for one task: under
// which policy version, at what strength, from what source, for
// what scope it was accepted. There is deliberately no update or
// delete path, and the schema enforces that with triggers.
type Mandate struct {
	TaskID        string     `json:"task_id"`
	PolicyVersion int64      `json:"policy_version"`
	Strength      Strength   `json:"strength"`
	Source        SourceKind `json:"source"`
	Scope         Scope      `json:"scope"`
	CreatedAt     string     `json:"created_at"`
}

// Decision is one recorded acceptance decision (observe mode's
// would-accept trail, and an audit row for gated auto acceptance).
type Decision struct {
	ID          int64      `json:"id"`
	AccountID   string     `json:"account_id,omitempty"`
	ChatID      int64      `json:"chat_id,omitempty"`
	TaskID      string     `json:"task_id,omitempty"`
	Source      SourceKind `json:"source"`
	Strength    Strength   `json:"strength"`
	AcceptMode  AcceptMode `json:"accept_mode"`
	WouldAccept bool       `json:"would_accept"`
	Reason      string     `json:"reason,omitempty"`
	Detail      string     `json:"detail,omitempty"`
	DedupeKey   string     `json:"dedupe_key,omitempty"`
	CreatedAt   string     `json:"created_at"`
}

// Subscription routes follow-up messages in a chat to a task.
// Owner is the sender who owns the follow-up authority for the
// task; a ContextOnly subscription attaches messages as context
// for the task but grants the sender no authority over it.
type Subscription struct {
	ChatID      int64  `json:"chat_id"`
	TaskID      string `json:"task_id"`
	Owner       int64  `json:"owner"`
	ContextOnly bool   `json:"context_only"`
	CreatedAt   string `json:"created_at"`
}

var (
	// ErrNoMandate: the task has no mandate (legacy task).
	ErrNoMandate = errors.New("dispatch: no mandate for task")
	// ErrMandateExists: mandates are immutable; a second write for
	// the same task is rejected even if identical.
	ErrMandateExists = errors.New("dispatch: mandate already exists and is immutable")
	// ErrResumeBlocked: resume revalidation refused the resume.
	ErrResumeBlocked = errors.New("dispatch: resume blocked by mandate revalidation")
)

const authzSchema = `
CREATE TABLE IF NOT EXISTS dispatch_policies(
 version INTEGER PRIMARY KEY,
 accept_mode TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 note TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS dispatch_mandates(
 task_id TEXT PRIMARY KEY,
 policy_version INTEGER NOT NULL DEFAULT 0,
 strength TEXT NOT NULL,
 source TEXT NOT NULL,
 scope TEXT NOT NULL DEFAULT 'standard',
 created_at TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS dispatch_mandates_no_update
 BEFORE UPDATE ON dispatch_mandates
 BEGIN SELECT RAISE(ABORT, 'dispatch mandate is immutable'); END;
CREATE TRIGGER IF NOT EXISTS dispatch_mandates_no_delete
 BEFORE DELETE ON dispatch_mandates
 BEGIN SELECT RAISE(ABORT, 'dispatch mandate is immutable'); END;
CREATE TABLE IF NOT EXISTS dispatch_decisions(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account_id TEXT NOT NULL DEFAULT '',
 chat_id INTEGER NOT NULL DEFAULT 0,
 task_id TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '',
 strength TEXT NOT NULL DEFAULT '',
 accept_mode TEXT NOT NULL DEFAULT '',
 would_accept INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '',
 detail TEXT NOT NULL DEFAULT '',
 dedupe_key TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS idx_dispatch_decisions_dedupe
 ON dispatch_decisions(dedupe_key) WHERE dedupe_key<>'';
CREATE INDEX IF NOT EXISTS idx_dispatch_decisions_account
 ON dispatch_decisions(account_id, id DESC);
CREATE TABLE IF NOT EXISTS dispatch_subscriptions(
 chat_id INTEGER NOT NULL,
 task_id TEXT NOT NULL,
 owner INTEGER NOT NULL DEFAULT 0,
 context_only INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 PRIMARY KEY(chat_id, task_id));
CREATE INDEX IF NOT EXISTS idx_dispatch_subscriptions_chat
 ON dispatch_subscriptions(chat_id, created_at DESC);
`

// ensureAuthzSchema creates the authz tables. EnsureSchema calls it
// at registry construction; individual methods also call it so a
// registry built before this schema existed upgrades in place
// (same lazy pattern as the watchlist table).
func (r *Registry) ensureAuthzSchema() error {
	_, err := r.db.Exec(authzSchema)
	return err
}

// CurrentPolicy returns the highest-version policy, or
// DefaultPolicy when none was ever set.
func (r *Registry) CurrentPolicy() (Policy, error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return Policy{}, err
	}
	var p Policy
	var mode string
	err := r.db.QueryRow(`SELECT version,accept_mode,updated_at,note
		FROM dispatch_policies ORDER BY version DESC LIMIT 1`).
		Scan(&p.Version, &mode, &p.UpdatedAt, &p.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultPolicy(), nil
	}
	if err != nil {
		return Policy{}, err
	}
	p.AcceptMode = AcceptMode(mode)
	if !ValidAcceptMode(p.AcceptMode) {
		// Corrupt/unknown mode fails closed to off rather than auto.
		p.AcceptMode = AcceptOff
		p.Note = strings.TrimSpace(p.Note + " [unknown accept_mode in DB, treated as off]")
	}
	return p, nil
}

// SetPolicy appends a new policy version (previous versions stay
// for mandate audit). It never edits an existing version.
func (r *Registry) SetPolicy(mode AcceptMode, note string) (Policy, error) {
	if !ValidAcceptMode(mode) {
		return Policy{}, fmt.Errorf("dispatch: invalid accept_mode %q (off|observe|auto)", mode)
	}
	if err := r.ensureAuthzSchema(); err != nil {
		return Policy{}, err
	}
	cur, err := r.CurrentPolicy()
	if err != nil {
		return Policy{}, err
	}
	p := Policy{Version: cur.Version + 1, AcceptMode: mode,
		UpdatedAt: r.nowStr(), Note: TruncateRunes(note, 500)}
	if _, err := r.db.Exec(`INSERT INTO dispatch_policies(version,accept_mode,updated_at,note)
		VALUES(?,?,?,?)`, p.Version, string(p.AcceptMode), p.UpdatedAt, p.Note); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// ListPolicies returns policy versions newest first (read-only; for
// the operator policy view). limit<=0 means 50, capped at 500. The
// implicit default v0 is not a row and is not included — callers
// combine this with CurrentPolicy, whose Version==0 marks the
// default. An unknown stored mode is reported as off, same
// fail-closed rule as CurrentPolicy.
func (r *Registry) ListPolicies(limit int) ([]Policy, error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := r.db.Query(`SELECT version,accept_mode,updated_at,note
		FROM dispatch_policies ORDER BY version DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Policy{}
	for rows.Next() {
		var p Policy
		var mode string
		if err := rows.Scan(&p.Version, &mode, &p.UpdatedAt, &p.Note); err != nil {
			return nil, err
		}
		p.AcceptMode = AcceptMode(mode)
		if !ValidAcceptMode(p.AcceptMode) {
			p.AcceptMode = AcceptOff
			p.Note = strings.TrimSpace(p.Note + " [unknown accept_mode in DB, treated as off]")
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateMandate records the immutable mandate for an existing task.
// PolicyVersion 0 means "current policy". A second mandate for the
// same task is rejected (ErrMandateExists) even if identical:
// authorization history is never rewritten. Ignore strength and
// scope/strength mismatches (inferred+full_access/cursor, payment)
// are refused at the door.
func (r *Registry) CreateMandate(m Mandate) (*Mandate, error) {
	if m.TaskID == "" {
		return nil, fmt.Errorf("dispatch: mandate task_id is required")
	}
	if !ValidSourceKind(m.Source) {
		return nil, fmt.Errorf("dispatch: mandate source %q is not a known source kind", m.Source)
	}
	if m.Strength == StrengthIgnore || m.Strength.Rank() == 0 {
		return nil, fmt.Errorf("dispatch: mandate strength %q authorizes no work; refusing to record it", m.Strength)
	}
	if m.Scope == "" {
		m.Scope = ScopeStandard
	}
	// Scope/strength shape check. fullAccess=true here only checks
	// the strength cap; whether the chat actually held full_access
	// is the caller's admission fact, re-checked at resume.
	if ok, reason := AuthorizeScope(m.Strength, m.Scope, true); !ok {
		return nil, fmt.Errorf("dispatch: mandate refused: %s", reason)
	}
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	if _, err := r.GetTask(m.TaskID); err != nil {
		return nil, fmt.Errorf("dispatch: mandate for unknown task: %w", err)
	}
	cur, err := r.CurrentPolicy()
	if err != nil {
		return nil, err
	}
	if m.PolicyVersion == 0 {
		m.PolicyVersion = cur.Version
	} else if m.PolicyVersion < 0 || m.PolicyVersion > cur.Version {
		return nil, fmt.Errorf("dispatch: mandate policy_version %d does not exist (current %d)",
			m.PolicyVersion, cur.Version)
	}
	m.CreatedAt = r.nowStr()
	_, err = r.db.Exec(`INSERT INTO dispatch_mandates(task_id,policy_version,strength,source,scope,created_at)
		VALUES(?,?,?,?,?,?)`,
		m.TaskID, m.PolicyVersion, string(m.Strength), string(m.Source),
		string(m.Scope), m.CreatedAt)
	if err != nil {
		if isUniqueErr(err) {
			return nil, ErrMandateExists
		}
		return nil, err
	}
	return &m, nil
}

// GetMandate loads a task's mandate, or ErrNoMandate.
func (r *Registry) GetMandate(taskID string) (*Mandate, error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	var m Mandate
	var strength, source, scope string
	err := r.db.QueryRow(`SELECT task_id,policy_version,strength,source,scope,created_at
		FROM dispatch_mandates WHERE task_id=?`, taskID).
		Scan(&m.TaskID, &m.PolicyVersion, &strength, &source, &scope, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoMandate
	}
	if err != nil {
		return nil, err
	}
	m.Strength, m.Source, m.Scope = Strength(strength), SourceKind(source), Scope(scope)
	return &m, nil
}

// Revalidation is the resume-revalidation verdict.
type Revalidation struct {
	Allowed bool
	Reason  string
	// Legacy: the task had no mandate (pre-authz task) when this
	// revalidation started. Legacy is no longer a compatibility
	// pass: a standard-scope legacy task gets a conservative
	// inferred mandate backfilled and is then revalidated like any
	// mandated task; a privileged (full_access/cursor) legacy task
	// is never backfilled and resumes only on an operator-explicit
	// admission (see BackfillLegacyMandate).
	Legacy bool
	// Backfilled: this revalidation created the task's mandate via
	// legacy backfill (inferred strength, standard/read_only scope).
	Backfilled bool
	Mandate    *Mandate
	Policy     Policy
	Current    AdmissionResult
}

// RevalidateMandate re-checks a task's mandate against the current
// policy and the source's current standing. current describes the
// mandate source's standing *now* (chat still accepted? sender
// still allowlisted? webhook still verified?) — or an operator
// explicit input when the operator personally resumes the task.
//
// Blocked when: policy accept_mode=off; current admission is
// ignore (authorization revoked); current strength is below the
// mandate strength (downgrade); or the mandate scope needs
// explicit+full_access and current standing no longer provides it.
// Observe mode does not block resume of already-mandated work
// (observe gates new acceptance, it is not a revocation).
//
// A task with no mandate is legacy (pre-authz). It is not waved
// through: standard/read-only legacy work gets a conservative
// inferred mandate backfilled on the spot and is revalidated
// against it (so revocation and policy=off now reach legacy tasks
// too); privileged legacy work (full_access/cursor) is never
// backfilled — backfilling it at explicit strength would launder
// an unrecorded authorization into a recorded one — and resumes
// only when current is an operator-explicit admission, with no
// mandate recorded, so every such resume needs the operator again.
func (r *Registry) RevalidateMandate(taskID string, current AdmissionInput) (*Revalidation, error) {
	policy, err := r.CurrentPolicy()
	if err != nil {
		return nil, err
	}
	mandate, err := r.GetMandate(taskID)
	legacy, backfilled := false, false
	if errors.Is(err, ErrNoMandate) {
		task, gerr := r.GetTask(taskID)
		if gerr != nil {
			return nil, gerr
		}
		if _, privileged := legacyTaskScope(task); privileged {
			return r.revalidateLegacyPrivileged(task, policy, current), nil
		}
		m, created, berr := r.BackfillLegacyMandate(taskID)
		if berr != nil {
			return nil, berr
		}
		mandate, legacy, backfilled = m, true, created
	} else if err != nil {
		return nil, err
	}
	rv := &Revalidation{Mandate: mandate, Policy: policy, Legacy: legacy,
		Backfilled: backfilled, Current: EvaluateAdmission(current)}
	switch {
	case policy.AcceptMode == AcceptOff:
		rv.Reason = fmt.Sprintf("policy v%d accept_mode=off: resume blocked", policy.Version)
	case rv.Current.Strength == StrengthIgnore:
		rv.Reason = "authorization revoked: current admission is ignore (" + rv.Current.Reason + ")"
	case rv.Current.Strength.Rank() < mandate.Strength.Rank():
		rv.Reason = fmt.Sprintf("strength downgraded: mandate %s, current %s (%s)",
			mandate.Strength, rv.Current.Strength, rv.Current.Reason)
	default:
		if ok, reason := AuthorizeScope(rv.Current.Strength, mandate.Scope, current.FullAccess); !ok {
			rv.Reason = "scope no longer authorized: " + reason
			break
		}
		rv.Allowed = true
		rv.Reason = fmt.Sprintf("mandate revalidated under policy v%d (granted v%d, %s/%s)",
			policy.Version, mandate.PolicyVersion, mandate.Strength, mandate.Scope)
		if legacy {
			rv.Reason += "; legacy task backfilled with a conservative inferred mandate"
		}
	}
	if legacy && !rv.Allowed {
		rv.Reason += " (legacy task: backfilled inferred mandate applied, no compatibility pass)"
	}
	return rv, nil
}

// ---------------------------------------------------------------------------
// Legacy tasks without a mandate
// ---------------------------------------------------------------------------

// legacyTaskScope derives the scope a legacy (pre-authz, no mandate)
// task would need, from its own row. privileged=true for
// full_access/cursor work: that scope may only ever be carried by
// an explicit mandate recorded at dispatch time, so a legacy task
// needing it can never be backfilled — it would launder an
// unrecorded authorization into a recorded explicit one.
func legacyTaskScope(t *Task) (scope Scope, privileged bool) {
	switch {
	case t.Kind == KindCursor:
		return ScopeCursor, true
	case t.FullAccess || t.Brief.FullAccess:
		return ScopeFullAccess, true
	case t.ReadOnly || t.Brief.ReadOnly:
		return ScopeReadOnly, false
	default:
		return ScopeStandard, false
	}
}

// legacyMandateFor builds the conservative mandate backfilled for a
// non-privileged legacy task: strength is always inferred (the
// task's existence proves it passed the pre-authz gates, not that a
// human explicitly asked), scope is read_only/standard from the
// task row, and source is inferred from the initiator as an audit
// label. ok=false for privileged tasks (never backfilled).
func legacyMandateFor(t *Task) (Mandate, bool) {
	scope, privileged := legacyTaskScope(t)
	if privileged {
		return Mandate{}, false
	}
	source := SourceAcceptedChat
	switch t.Initiator {
	case "routine", "heartbeat", "proactive", "goal":
		source = SourceSchedule
	case "subagent", "handoff", "dispatch":
		source = SourceSubagent
	}
	return Mandate{TaskID: t.ID, Strength: StrengthInferred,
		Source: source, Scope: scope}, true
}

// BackfillLegacyMandate records the conservative inferred mandate
// for a legacy task that has none. Returns the mandate and whether
// this call created it. A privileged legacy task returns
// (nil, false, nil): it stays unmandated forever and each resume
// needs an operator-explicit admission (revalidateLegacyPrivileged).
// A task that already has a mandate returns it unchanged.
func (r *Registry) BackfillLegacyMandate(taskID string) (*Mandate, bool, error) {
	if m, err := r.GetMandate(taskID); err == nil {
		return m, false, nil
	} else if !errors.Is(err, ErrNoMandate) {
		return nil, false, err
	}
	task, err := r.GetTask(taskID)
	if err != nil {
		return nil, false, err
	}
	m, ok := legacyMandateFor(task)
	if !ok {
		return nil, false, nil
	}
	created, err := r.CreateMandate(m)
	if errors.Is(err, ErrMandateExists) {
		// Lost a race with dispatch-time attach or another resume:
		// the recorded mandate wins, whatever it says.
		existing, gerr := r.GetMandate(taskID)
		return existing, false, gerr
	}
	if err != nil {
		return nil, false, err
	}
	r.logEvent(taskID, "", "", "authz_legacy_backfill",
		fmt.Sprintf("legacy task without mandate backfilled: %s/%s/%s under policy v%d (conservative inferred; revocation and policy=off now apply)",
			created.Strength, created.Source, created.Scope, created.PolicyVersion))
	return created, true, nil
}

// BackfillLegacyMandates sweeps resumable legacy tasks (paused /
// waiting / failed) and backfills their conservative mandates, so
// the mandate is on record before any resume is attempted.
// Queued/running tasks are left alone: a just-dispatched task may
// be between CreateTask and its dispatch-time mandate attach, and
// backfilling it at inferred strength would make that attach fail
// and cancel legitimate explicit work. Privileged legacy tasks are
// counted and skipped (never backfilled). Best-effort by design:
// resume-time revalidation is the enforcement point.
func (r *Registry) BackfillLegacyMandates() (backfilled, privileged int, err error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return 0, 0, err
	}
	rows, err := r.db.Query(`SELECT t.id FROM agent_tasks t
		LEFT JOIN dispatch_mandates m ON m.task_id=t.id
		WHERE m.task_id IS NULL
		AND t.status IN ('paused','waiting_input','waiting_approval','failed')`)
	if err != nil {
		return 0, 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			rows.Close()
			return backfilled, privileged, serr
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return backfilled, privileged, err
	}
	for _, id := range ids {
		m, created, berr := r.BackfillLegacyMandate(id)
		if berr != nil {
			return backfilled, privileged, berr
		}
		switch {
		case created:
			backfilled++
		case m == nil:
			privileged++
		}
	}
	return backfilled, privileged, nil
}

// revalidateLegacyPrivileged is the resume verdict for a legacy
// full_access/cursor task. No mandate is ever recorded for it: the
// resume is allowed only under a current operator-explicit
// admission (operator private message; an explicit accepted-chat
// admission cannot be distinguished from a member's, so it does not
// qualify), and policy=off blocks even that. Every resume of such
// a task needs the operator again — there is no standing
// authorization to inherit.
func (r *Registry) revalidateLegacyPrivileged(task *Task, policy Policy, current AdmissionInput) *Revalidation {
	scope, _ := legacyTaskScope(task)
	rv := &Revalidation{Legacy: true, Policy: policy, Current: EvaluateAdmission(current)}
	switch {
	case policy.AcceptMode == AcceptOff:
		rv.Reason = fmt.Sprintf("policy v%d accept_mode=off: legacy %s resume blocked", policy.Version, scope)
	case current.Source != SourceOperatorDM || rv.Current.Strength != StrengthExplicit:
		rv.Reason = fmt.Sprintf("legacy %s task has no mandate and is never backfilled: resume requires an operator-explicit admission (operator private message), got %s/%s",
			scope, current.Source, rv.Current.Strength)
	default:
		if ok, reason := AuthorizeScope(rv.Current.Strength, scope, current.FullAccess); !ok {
			rv.Reason = "legacy privileged resume scope not authorized: " + reason
			break
		}
		rv.Allowed = true
		rv.Reason = fmt.Sprintf("legacy %s task resumed on operator-explicit admission; no mandate recorded (next resume needs the operator again)", scope)
	}
	return rv
}

// revalidateForResume is Resume's gate. With a current admission
// input it runs full revalidation (including legacy backfill /
// privileged-legacy operator-explicit rule). Without one (legacy
// Resume callers that cannot supply current standing) it still
// enforces the policy half — accept_mode=off blocks every resume,
// mandated or legacy — backfills a standard legacy task's
// conservative mandate, and blocks a privileged legacy task
// outright: with no admission input there is no evidence of an
// operator-explicit ask, and that is the only thing that may
// resume unmandated full_access/cursor work.
func (r *Registry) revalidateForResume(taskID string, current *AdmissionInput) error {
	if current != nil {
		rv, rerr := r.RevalidateMandate(taskID, *current)
		if rerr != nil {
			return rerr
		}
		r.logEvent(taskID, "", "", "authz_resume", rv.Reason)
		if !rv.Allowed {
			return fmt.Errorf("%w: %s", ErrResumeBlocked, rv.Reason)
		}
		return nil
	}
	policy, err := r.CurrentPolicy()
	if err != nil {
		return err
	}
	mandate, err := r.GetMandate(taskID)
	legacyNote := ""
	if errors.Is(err, ErrNoMandate) {
		task, gerr := r.GetTask(taskID)
		if gerr != nil {
			return gerr
		}
		if scope, privileged := legacyTaskScope(task); privileged {
			reason := fmt.Sprintf("legacy %s task has no mandate and is never backfilled: resume without a current admission cannot prove an operator-explicit ask (policy v%d mode=%s); use ResumeWithAdmission from an operator private message",
				scope, policy.Version, policy.AcceptMode)
			r.logEvent(taskID, "", "", "authz_resume", reason)
			return fmt.Errorf("%w: %s", ErrResumeBlocked, reason)
		}
		m, _, berr := r.BackfillLegacyMandate(taskID)
		if berr != nil {
			return berr
		}
		mandate = m
		legacyNote = "; legacy task backfilled with a conservative inferred mandate"
	} else if err != nil {
		return err
	}
	if policy.AcceptMode == AcceptOff {
		reason := fmt.Sprintf("policy v%d accept_mode=off: resume blocked (mandate granted v%d)%s",
			policy.Version, mandate.PolicyVersion, legacyNote)
		r.logEvent(taskID, "", "", "authz_resume", reason)
		return fmt.Errorf("%w: %s", ErrResumeBlocked, reason)
	}
	r.logEvent(taskID, "", "", "authz_resume",
		fmt.Sprintf("no current admission supplied: policy-only revalidation passed (policy v%d mode=%s); revocation/downgrade not checked%s",
			policy.Version, policy.AcceptMode, legacyNote))
	return nil
}

// RecordDecision appends one acceptance decision. A duplicate
// dedupe key returns the original row with created=false, so a
// heartbeat ticking through observe mode records each would-accept
// once per slot, not once per tick.
func (r *Registry) RecordDecision(d Decision) (stored *Decision, created bool, err error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, false, err
	}
	d.Reason = TruncateRunes(d.Reason, 500)
	d.Detail = TruncateRunes(d.Detail, 500)
	d.CreatedAt = r.nowStr()
	res, err := r.db.Exec(`INSERT INTO dispatch_decisions(
		account_id,chat_id,task_id,source,strength,accept_mode,would_accept,reason,detail,dedupe_key,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		d.AccountID, d.ChatID, d.TaskID, string(d.Source), string(d.Strength),
		string(d.AcceptMode), boolInt(d.WouldAccept), d.Reason, d.Detail,
		d.DedupeKey, d.CreatedAt)
	if err != nil {
		if d.DedupeKey != "" && isUniqueErr(err) {
			existing, gerr := r.decisionByDedupeKey(d.DedupeKey)
			if gerr == nil {
				return existing, false, nil
			}
		}
		return nil, false, err
	}
	d.ID, _ = res.LastInsertId()
	return &d, true, nil
}

func (r *Registry) decisionByDedupeKey(key string) (*Decision, error) {
	row := r.db.QueryRow(`SELECT id,account_id,chat_id,task_id,source,strength,accept_mode,
		would_accept,reason,detail,dedupe_key,created_at
		FROM dispatch_decisions WHERE dedupe_key=?`, key)
	return scanDecision(row)
}

func scanDecision(row rowScanner) (*Decision, error) {
	var d Decision
	var source, strength, mode string
	var would int
	if err := row.Scan(&d.ID, &d.AccountID, &d.ChatID, &d.TaskID, &source,
		&strength, &mode, &would, &d.Reason, &d.Detail, &d.DedupeKey,
		&d.CreatedAt); err != nil {
		return nil, err
	}
	d.Source, d.Strength, d.AcceptMode = SourceKind(source), Strength(strength), AcceptMode(mode)
	d.WouldAccept = would != 0
	return &d, nil
}

// ListDecisions returns recorded decisions newest first (accountID
// empty = all accounts).
func (r *Registry) ListDecisions(accountID string, limit int) ([]*Decision, error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT id,account_id,chat_id,task_id,source,strength,accept_mode,
		would_accept,reason,detail,dedupe_key,created_at FROM dispatch_decisions`
	var args []any
	if accountID != "" {
		q += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Decision
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GateResult is GateAcceptance's verdict: the recorded decision and
// whether the caller may actually create/run the work.
type GateResult struct {
	Decision *Decision
	Proceed  bool
}

// GateAcceptance is the acceptance gate for proactive/inferred work
// (patrols, schedules, webhooks, auto-acceptance). It evaluates
// admission, applies the current policy accept_mode, records the
// decision, and tells the caller whether to proceed:
//
//	off:     record would_accept=false, never proceed
//	observe: record would_accept=(strength!=ignore), never proceed
//	         — no executable task may be created from this path
//	auto:    proceed iff strength!=ignore (decision still recorded)
//
// Operator explicit dispatch must NOT call this gate: a direct
// human ask is not auto-acceptance and observe/off must not eat it.
func (r *Registry) GateAcceptance(in AdmissionInput, accountID string, chatID int64, dedupeKey, detail string) (*GateResult, error) {
	policy, err := r.CurrentPolicy()
	if err != nil {
		return nil, err
	}
	adm := EvaluateAdmission(in)
	if dedupeKey != "" {
		// Mode is part of the dedupe identity: observe->auto within
		// the same slot records a fresh decision, while repeated
		// ticks in the same mode record once.
		dedupeKey += ":" + string(policy.AcceptMode)
	}
	d := Decision{
		AccountID: accountID, ChatID: chatID, Source: in.Source,
		Strength: adm.Strength, AcceptMode: policy.AcceptMode,
		DedupeKey: dedupeKey, Detail: detail,
	}
	proceed := false
	switch policy.AcceptMode {
	case AcceptOff:
		d.WouldAccept = false
		d.Reason = fmt.Sprintf("policy v%d accept_mode=off: not accepted (%s)", policy.Version, adm.Reason)
	case AcceptObserve:
		d.WouldAccept = adm.Strength != StrengthIgnore
		d.Reason = fmt.Sprintf("policy v%d accept_mode=observe: would_accept=%v, not executed (%s)",
			policy.Version, d.WouldAccept, adm.Reason)
	default: // auto
		d.WouldAccept = adm.Strength != StrengthIgnore
		proceed = d.WouldAccept
		d.Reason = fmt.Sprintf("policy v%d accept_mode=auto: accepted=%v (%s)",
			policy.Version, proceed, adm.Reason)
	}
	stored, _, err := r.RecordDecision(d)
	if err != nil {
		return nil, err
	}
	// A deduped decision from an earlier mode must not leak its old
	// verdict: proceed always reflects the current policy/admission.
	return &GateResult{Decision: stored, Proceed: proceed}, nil
}

// AddSubscription creates or updates the (chat, task) subscription.
// Subscriptions are mutable routing state, unlike mandates.
func (r *Registry) AddSubscription(s Subscription) (*Subscription, error) {
	if s.ChatID == 0 || s.TaskID == "" {
		return nil, fmt.Errorf("dispatch: subscription chat_id and task_id are required")
	}
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	if _, err := r.GetTask(s.TaskID); err != nil {
		return nil, fmt.Errorf("dispatch: subscription for unknown task: %w", err)
	}
	s.CreatedAt = r.nowStr()
	if _, err := r.db.Exec(`INSERT INTO dispatch_subscriptions(chat_id,task_id,owner,context_only,created_at)
		VALUES(?,?,?,?,?)
		ON CONFLICT(chat_id,task_id) DO UPDATE SET owner=excluded.owner,
			context_only=excluded.context_only`,
		s.ChatID, s.TaskID, s.Owner, boolInt(s.ContextOnly), s.CreatedAt); err != nil {
		return nil, err
	}
	return &s, nil
}

// ListSubscriptions returns a chat's subscriptions, newest first.
func (r *Registry) ListSubscriptions(chatID int64) ([]*Subscription, error) {
	if err := r.ensureAuthzSchema(); err != nil {
		return nil, err
	}
	rows, err := r.db.Query(`SELECT chat_id,task_id,owner,context_only,created_at
		FROM dispatch_subscriptions WHERE chat_id=?
		ORDER BY created_at DESC, task_id DESC`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Subscription
	for rows.Next() {
		var s Subscription
		var ctxOnly int
		if err := rows.Scan(&s.ChatID, &s.TaskID, &s.Owner, &ctxOnly, &s.CreatedAt); err != nil {
			return nil, err
		}
		s.ContextOnly = ctxOnly != 0
		out = append(out, &s)
	}
	return out, rows.Err()
}

// RemoveSubscription deletes one subscription; false when absent.
func (r *Registry) RemoveSubscription(chatID int64, taskID string) bool {
	if err := r.ensureAuthzSchema(); err != nil {
		return false
	}
	res, err := r.db.Exec(`DELETE FROM dispatch_subscriptions WHERE chat_id=? AND task_id=?`,
		chatID, taskID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// FollowUpAction is the follow-up routing verdict.
type FollowUpAction string

const (
	// FollowUpActionRoute: deliver to the task as an authorized steer
	// from its owner. Authority is steer-only; it creates no new
	// mandate and cannot raise the task's scope.
	FollowUpActionRoute FollowUpAction = "route"
	// FollowUpActionContextOnly: attach as context for the task. The
	// sender gains no authority over the task.
	FollowUpActionContextOnly FollowUpAction = "context_only"
	// FollowUpActionHandback: outside the subscription's scope — hand
	// back to the foreground to re-route as a fresh request under
	// normal admission.
	FollowUpActionHandback FollowUpAction = "handback"
	// FollowUpActionIgnore: nothing to route (empty message).
	FollowUpActionIgnore FollowUpAction = "ignore"
)

// FollowUpRoute is one routing verdict.
type FollowUpRoute struct {
	Action     FollowUpAction
	TaskID     string // routed/context task; for handback, the task handed back from (may be empty)
	Authorized bool   // true only for FollowUpActionRoute (steer authority)
	Handback   bool   // true when Action == FollowUpActionHandback
	Reason     string
}

// handbackPhrases mark a follow-up as explicitly out of scope for
// the subscribed task: new work must re-enter through admission,
// not ride the old task's mandate.
var handbackPhrases = []string{
	"交回", "handback", "hand back", "重新派工", "新任務", "換一個任務",
	"換個任務", "不相關", "超出範圍", "另外開一個", "另開一個",
}

// RouteFollowUpFor is the pure routing rule over one chat's
// subscriptions (newest first). senderID 0 is never an owner.
func RouteFollowUpFor(subs []*Subscription, senderID int64, text string) FollowUpRoute {
	t := strings.TrimSpace(text)
	if t == "" {
		return FollowUpRoute{Action: FollowUpActionIgnore, Reason: "empty follow-up"}
	}
	var ownerSub, contextSub *Subscription
	for _, s := range subs {
		if s == nil {
			continue
		}
		if ownerSub == nil && !s.ContextOnly && senderID != 0 && s.Owner == senderID {
			ownerSub = s
		}
		if contextSub == nil && s.ContextOnly {
			contextSub = s
		}
	}
	low := strings.ToLower(t)
	for _, p := range handbackPhrases {
		if strings.Contains(low, p) {
			taskID := ""
			if ownerSub != nil {
				taskID = ownerSub.TaskID
			} else if len(subs) > 0 && subs[0] != nil {
				taskID = subs[0].TaskID
			}
			return FollowUpRoute{Action: FollowUpActionHandback, TaskID: taskID, Handback: true,
				Reason: "follow-up declares itself out of scope (" + p + "): hand back to foreground for re-routing under normal admission"}
		}
	}
	if ownerSub != nil {
		return FollowUpRoute{Action: FollowUpActionRoute, TaskID: ownerSub.TaskID, Authorized: true,
			Reason: "sender owns the subscription: route as steer (steer authority only, no new mandate)"}
	}
	if contextSub != nil {
		return FollowUpRoute{Action: FollowUpActionContextOnly, TaskID: contextSub.TaskID,
			Reason: "context-only subscription: attach as context, sender gains no authority over the task"}
	}
	if len(subs) == 0 {
		return FollowUpRoute{Action: FollowUpActionHandback, Handback: true,
			Reason: "no subscription in this chat: hand back to foreground"}
	}
	return FollowUpRoute{Action: FollowUpActionHandback, TaskID: subs[0].TaskID, Handback: true,
		Reason: "sender does not own any subscription in this chat: cannot steer another owner's task, hand back to foreground"}
}

// RouteFollowUp routes one follow-up message in a chat. Subscriptions
// pointing at terminal/missing tasks are stale: they route nothing
// and the message hands back instead of steering a finished task.
func (r *Registry) RouteFollowUp(chatID, senderID int64, text string) (FollowUpRoute, error) {
	subs, err := r.ListSubscriptions(chatID)
	if err != nil {
		return FollowUpRoute{}, err
	}
	var live []*Subscription
	stale := 0
	for _, s := range subs {
		task, gerr := r.GetTask(s.TaskID)
		if gerr != nil || task.Status.Terminal() {
			stale++
			continue
		}
		live = append(live, s)
	}
	if len(live) == 0 && stale > 0 && strings.TrimSpace(text) != "" {
		return FollowUpRoute{Action: FollowUpActionHandback, Handback: true,
			Reason: "subscribed task is terminal or gone: hand back to foreground"}, nil
	}
	return RouteFollowUpFor(live, senderID, text), nil
}
