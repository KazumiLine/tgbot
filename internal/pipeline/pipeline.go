// Package pipeline is the message pipeline: accepted-chat gate ->
// per-chat queue -> debounce -> selective-reply judgment -> agent run ->
// GrokBot-style multi-bubble sending. It also owns unattended-run
// governance (budget, stop-check, compaction thrash), tiered approval
// handling, event routines, handoff execution and tool selection.
package pipeline

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/dispatch"
	"tgagent/internal/jobs"
	"tgagent/internal/letta"
	"tgagent/internal/memory"
	"tgagent/internal/scheduler"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

type Account struct {
	ID               string
	Name             string
	Persona          string
	OperatorUserID   int64
	ModelProfileID   string
	UtilityProfileID string
	// ToolSelectorProfileID / ToolSelectorFallbackProfileID: model
	// profiles used for tool selection (primary, then fallback). Empty =
	// not set; when both are empty tool selection uses the utility model
	// exactly as before.
	ToolSelectorProfileID         string
	ToolSelectorFallbackProfileID string
	Enabled                       bool
	// DailyTokenBudget caps prompt+completion tokens per UTC day
	// (accounts.daily_token_budget); 0 = unlimited.
	DailyTokenBudget int64
}

// RunnerIface is the agent execution surface the pipeline needs
// (*agent.Runner in production, fakes in tests).
type RunnerIface interface {
	Run(ctx context.Context, accountID string, p agent.Profile, instruction string,
		history []*agent.Message, tools []agent.Tool, maxIterations int) (*agent.Result, error)
	Generate(ctx context.Context, accountID string, p agent.Profile, system, user string) (string, error)
}

type Service struct {
	Store          *store.Store
	Secrets        *secrets.Box
	Memory         *memory.Service
	Runner         RunnerIface
	Scheduler      *scheduler.Service
	Jobs           *jobs.Hub
	Decision       *decision.Service
	LettaBlocks    *letta.BlockStore
	LettaSources   *letta.SourceStore
	LettaToolRules *letta.ToolRuleStore
	LettaSleepTime *letta.SleepTimeStore
	lettaOnce      sync.Once

	holdOnce sync.Once
	hold     *watermarkHold

	BridgeFor func(accountID string) (core.Bridge, bool)
	// Wallet/payment approval callbacks (wired in main).
	ApprovePayment func(ctx context.Context, accountID, intentID string) (string, error)
	RejectPayment  func(ctx context.Context, accountID, intentID string) (string, error)
	// ToolsDeps builds tool dependencies for an account (bridge filled by pipeline).
	ToolsDeps func(accountID string) *tools.Deps
	// DisableTools offers no tools to the model at all (text-only
	// runs, e.g. cmd/benchadapter benchmark sessions). Default false:
	// production behavior is unchanged.
	DisableTools bool
	// BenchTools, when non-nil, replaces the tool registry entirely:
	// the model is offered exactly these tools and nothing else (no
	// real bash/payment/messaging tools), e.g. cmd/benchadapter's
	// deterministic mock tool world. Priority: BenchTools (non-nil)
	// > DisableTools > tool registry. Default nil: production
	// behavior is unchanged.
	BenchTools []agent.Tool
	// OnFormatRepair, when set, receives one event per format-guard
	// trigger (explicit format request violated, repair attempted
	// or skipped as unbounded). Nil in production; cmd/benchadapter
	// uses it for CTRB instrumentation.
	OnFormatRepair func(FormatRepairEvent)
	// OnHistoryElision, when set, receives assembly-layer elision
	// and recite events (counts/sizes only, never values). Nil in
	// production; cmd/benchadapter uses it for CTRB instrumentation.
	OnHistoryElision func(HistoryElisionEvent)
	// OnDynamicInjection, when set, receives one G5 classification/
	// injection event per assembled turn (kind, whether the format
	// section injected, omitted counts/runes; never values). Nil
	// in production; cmd/benchadapter uses it for CTRB stats.
	OnDynamicInjection func(DynamicInjectionEvent)

	mu        sync.Mutex
	queues    map[string]*chatQueue
	grantMu   sync.Mutex
	grantExec map[string]grantExecRec

	eventMu    sync.Mutex
	eventTimes map[string][]time.Time
	lastEvent  map[string]time.Time

	// Pacing overrides human-like delays (nil = DefaultPacing at runtime,
	// no delays under go test). Set explicitly in pacing tests.
	Pacing *PacingConfig

	// ReadReceipt overrides the prompt read-receipt delay on incoming
	// messages (nil = DefaultReadReceipt at runtime, zero delay under go test).
	ReadReceipt  *ReadReceiptConfig
	readReceipts readReceiptState

	// Debounce overrides the per-chat batching quiet window (nil =
	// DefaultDebounce, random 10-20s, at runtime; no delay under go test).
	Debounce *DebounceConfig

	// MaxSubagentsPerAccount caps concurrent background tasks when >0;
	// otherwise the dispatcher global concurrency cap (2) applies.
	MaxSubagentsPerAccount int
	subagents              *subagentManager
	// DisableDispatcher cuts back to the synchronous paths (in-memory
	// subagents, blocking cursor_task). The dispatcher_enabled=0 setting
	// does the same at runtime. Default false: dispatcher on.
	DisableDispatcher bool
	dispatchReg       *dispatch.Registry
	dispatchMgr       *dispatch.Manager
	// dispatchSeq counts dispatches per (run, goal-hash) so parallel
	// same-goal dispatches from one message get distinct idempotency
	// keys while a retry of the first call still dedupes (M11).
	dispatchSeqMu sync.Mutex
	dispatchSeq   map[string]int
	// Phase 2 selective-reporting state: merge-window batches,
	// heartbeat loop, proposal-consolidation cadence.
	reportMu          sync.Mutex
	reportBatches     map[string]*reportBatch
	heartbeatStop     chan struct{}
	lastConsolidation time.Time

	// Interval sampler state & test knobs.
	samplerMu           sync.Mutex
	lastSampled         map[string]time.Time
	SamplerTickInterval time.Duration
	UsePolicyDebounce   bool
}

type grantExecRec struct {
	output string
	at     time.Time
}

// decisionService returns the configured decision service, lazily creating one
// bound to Store/Secrets when tests or callers omit explicit wiring.
func (s *Service) decisionService() *decision.Service {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Decision != nil {
		return s.Decision
	}
	if s.Store == nil {
		return nil
	}
	s.Decision = &decision.Service{Store: s.Store, Secrets: s.Secrets}
	return s.Decision
}

type chatQueue struct {
	mu        sync.Mutex
	pending   []core.IncomingMessage
	steering  []core.IncomingMessage
	timer     *time.Timer
	running   bool
	steerable bool
	firstAt   time.Time // arrival of the first message of the pending batch
	fast      bool      // pending batch contains a message addressing the bot
	// activeSender is the sender the running turn is answering (the
	// turn target's sender), used to filter mid-turn steering.
	activeSender int64
	// activePrompt is the joined text of the running turn's batch, used
	// by the semantic steering gate to tell follow-ups from new topics.
	activePrompt string
	// activeBatch is the batch of the running turn; activeReplied is set
	// once that turn has sent anything to the chat. activeStale is set
	// when a message of the running turn was edited before the reply, so
	// the reply based on the original text is withheld.
	activeBatch              []core.IncomingMessage
	activeReplied            bool
	activeStale              bool
	activeStaleEditUnchanged bool
	// Multi-session tracking for concurrent sessions up to MaxConcurrentSessions.
	sessions    []*activeSession
	queuedTurns [][]core.IncomingMessage
	// queuedIndependent parallels queuedTurns: true when the queued turn
	// was routed as an independent new request while sessions ran.
	queuedIndependent []bool
	// deferredRoute holds batches whose routing failed; they are
	// re-evaluated after the running sessions end.
	deferredRoute []core.IncomingMessage
}

func (s *Service) LoadAccount(id string) (*Account, error) {
	var a Account
	var en int
	var budget *int64
	err := s.Store.DB().QueryRow(`SELECT id,name,persona,operator_user_id,model_profile_id,utility_profile_id,enabled,daily_token_budget,
		COALESCE(tool_selector_profile_id,''),COALESCE(tool_selector_fallback_profile_id,'')
		FROM accounts WHERE id=?`, id).Scan(&a.ID, &a.Name, &a.Persona, &a.OperatorUserID,
		&a.ModelProfileID, &a.UtilityProfileID, &en, &budget,
		&a.ToolSelectorProfileID, &a.ToolSelectorFallbackProfileID)
	if err != nil {
		return nil, err
	}
	a.Enabled = en == 1
	if budget != nil {
		a.DailyTokenBudget = *budget
	}
	return &a, nil
}

func (s *Service) LoadProfile(id string) (*agent.Profile, error) {
	var p agent.Profile
	var keyEnc string
	var temp float64
	thinking := 1
	err := s.Store.DB().QueryRow(`SELECT id,name,provider,base_url,model,api_key_enc,temperature,max_tokens,COALESCE(thinking,1)
		FROM model_profiles WHERE id=?`, id).Scan(&p.ID, &p.Name, &p.Provider, &p.BaseURL, &p.Model,
		&keyEnc, &temp, &p.MaxTokens, &thinking)
	p.DisableThinking = thinking == 0
	if err != nil {
		return nil, err
	}
	p.Temperature = float32(temp)
	if keyEnc != "" && s.Secrets != nil {
		p.APIKey, _ = s.Secrets.DecryptString(keyEnc)
	}
	return &p, nil
}

type chatPolicy struct {
	Accepted, FullAccess, Selective bool
	Rules                           string
	Found                           bool
	// SelectiveConditions is the admin-configured natural-language list of
	// conditions under which a selective group answers messages that
	// neither @mention the assistant nor reply to it. Empty = never.
	SelectiveConditions string
	// Sampling & session config (resolved with global default fallback).
	SamplingMode          string
	SamplingIntervalMin   int
	DebounceSec           int
	LookbackCount         int
	MaxConcurrentSessions int
	LastProcessedMsgID    int
}

func (s *Service) policy(accountID string, chatID int64) chatPolicy {
	var p chatPolicy
	var acc, full, sel int
	err := s.Store.DB().QueryRow(`SELECT accepted,full_access,selective,rules,selective_conditions,
		COALESCE(sampling_mode,''),COALESCE(sampling_interval_min,0),COALESCE(debounce_sec,0),
		COALESCE(lookback_count,0),COALESCE(max_concurrent_sessions,0),COALESCE(last_processed_msg_id,0)
		FROM chat_policies WHERE account_id=? AND chat_id=?`,
		accountID, chatID).Scan(&acc, &full, &sel, &p.Rules, &p.SelectiveConditions,
		&p.SamplingMode, &p.SamplingIntervalMin, &p.DebounceSec,
		&p.LookbackCount, &p.MaxConcurrentSessions, &p.LastProcessedMsgID)
	if err != nil {
		return s.resolvePolicyDefaults(p)
	}
	p.Found, p.Accepted, p.FullAccess, p.Selective = true, acc == 1, full == 1, sel == 1
	return s.resolvePolicyDefaults(p)
}

// OnMessage is the telegram handler entry point.
func (s *Service) OnMessage(msg core.IncomingMessage) {
	acct, err := s.LoadAccount(msg.AccountID)
	if err != nil || !acct.Enabled {
		return
	}
	if msg.SenderID != 0 && acct.OperatorUserID != 0 && msg.SenderID == acct.OperatorUserID {
		msg.IsOperator = true
	}
	// Record everything we can see in accepted/operator chats.
	pol := s.policy(msg.AccountID, msg.ChatID)
	if !msg.IsOperator && (!pol.Found || !pol.Accepted) {
		return // not an accepted chat: ignore entirely
	}
	// Signal-first inbox record (design §5.2, audit M11): a TG
	// message lands in the dispatch inbox under a (chat,message)
	// dedupe key before handling, so a redelivered update is
	// dropped instead of running a second turn. Button callbacks
	// are exempt (repeated clicks share the message id) and the
	// flag-off legacy path is unchanged.
	if done, dup := s.recordTGInbox(msg); dup {
		return
	} else if done != nil {
		defer done()
	}
	// Prompt read receipt (✓✓) shortly after receipt; never waits for
	// the debounce window or the agent run.
	s.scheduleReadReceipt(msg)
	_ = s.Memory.RecordWithMeta(msg.AccountID, msg.ChatID, msg.ChatType, msg.SenderID, msg.SenderName,
		"user", msg.Text, msg.MsgID, msg.ReplyToID, msg.ReplyQuote, msg.MediaPath, msg.MediaMIME)
	// Per-person identity memory: remember who was seen (never
	// overwrites operator-curated role/trust/notes).
	if s.Memory != nil && msg.SenderID > 0 {
		_ = s.Memory.TouchPersonSeen(msg.AccountID, msg.SenderID, msg.SenderName, msg.SenderUsername)
	}

	// Operator explicitly saying 「記住 X」: approved memory, no review.
	// A message that also carries an immediate request (or an explicit
	// change of an approved memory) is not consumed: the memory side
	// is handled here and the request part flows to the agent below.
	if msg.IsOperator {
		if consumed, rest := s.handleOperatorMemory(msg); consumed {
			s.markConsumed(msg)
			s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
			return
		} else if rest != "" {
			msg.Text = rest
		}
	}
	// Operator approval commands in private chat.
	if msg.IsOperator && msg.ChatType == "private" {
		if handled := s.handleOperatorCommand(msg); handled {
			s.markConsumed(msg)
			s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
			return
		}
	}
	// Natural reply to a pending ask_person question: resolve it right
	// away (no debounce) and consume the message so no duplicate turn runs.
	if s.matchAskReply(msg) {
		s.markConsumed(msg)
		s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
		return
	}
	// Follow-up routing (003 §4–6): an addressed owner reply to a
	// waiting task is delivered as its answer and consumed;
	// context-only subscriptions attach context without consuming;
	// handback/running-task follow-ups fall through to the
	// foreground as fresh requests. See routeFollowUpMessage.
	if s.routeFollowUpMessage(msg) {
		s.markConsumed(msg)
		s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
		return
	}
	// Phase 2: user interaction ends quiet-hours deferral — flush any
	// held background-task reports as one digest (async, never blocks
	// or hijacks the current turn).
	if s.dispatcherEnabled() && strings.TrimSpace(msg.Text) != "" {
		go s.flushDeferredForChat(msg.AccountID, msg.ChatID)
	}
	// Event-triggered routines observe every accepted message.
	s.maybeEventRoutines(msg)
	// Operator says they took over: stop the running job on that topic
	// immediately, without waiting for the debounce window.
	if s.handleOperatorTakeover(msg) {
		return
	}
	s.enqueue(msg, pol)
}

func (s *Service) enqueue(msg core.IncomingMessage, pol chatPolicy) {
	key := chatKey(msg.AccountID, msg.ChatID)
	q := s.queueFor(msg.AccountID, msg.ChatID)
	addressed := s.addressesBot(msg)

	q.mu.Lock()
	if len(q.sessions) > 0 {
		// A session is running: collect the message in the normal debounce
		// window (so the sender can finish sending or editing). When the
		// window closes, flush routes the whole batch through the router
		// model. Nothing is judged or consumed before that.
		s.enqueuePendingLocked(key, q, pol, msg)
		q.mu.Unlock()
		return
	}

	// No active session (or media message): apply per-chat sampling mode.
	// Mentions / replies to the assistant ALWAYS trigger immediately regardless of mode.
	if !addressed {
		switch pol.SamplingMode {
		case SamplingModeMentionOnly:
			q.mu.Unlock()
			s.markTurn(msg.AccountID, msg.ChatID, []int{msg.MsgID}, "silent")
			s.advanceWatermark(msg.AccountID, msg.ChatID, msg.MsgID)
			return
		case SamplingModeInterval:
			// Recorded in DB as pending; the periodic interval sampler will batch-judge it.
			q.mu.Unlock()
			return
		}
	}

	// Realtime mode (or direct mention/reply override): debounce to merge bursts.
	s.enqueuePendingLocked(key, q, pol, msg)
	q.mu.Unlock()
}

func (s *Service) maxSessionsFor(pol chatPolicy) int {
	if pol.MaxConcurrentSessions > 0 {
		return pol.MaxConcurrentSessions
	}
	return DefaultMaxConcurrentSessions
}

func (s *Service) flush(key string, q *chatQueue, pol chatPolicy) {
	q.mu.Lock()
	msgs := q.pending
	q.pending = nil
	q.firstAt = time.Time{}
	q.fast = false
	if len(msgs) == 0 {
		q.mu.Unlock()
		return
	}
	if len(q.sessions) > 0 {
		snaps := snapshotSessions(q.sessions)
		q.mu.Unlock()
		s.routeBatchWhileRunning(key, q, msgs, pol, snaps)
		return
	}
	capSessions := s.maxSessionsFor(pol)
	if len(q.sessions) >= capSessions {
		q.queuedTurns = append(q.queuedTurns, msgs)
		q.queuedIndependent = append(q.queuedIndependent, false)
		q.mu.Unlock()
		s.noticeQueued(msgs)
		return
	}
	sess := s.registerSessionLocked(q, msgs)
	q.mu.Unlock()

	if s.noteTakeoverInBatch(msgs) {
		// The operator took over this topic: do not start a job for it.
		s.dropSessionWithoutRun(key, q, sess, msgs)
		return
	}
	s.runSession(key, q, sess, msgs, pol)
}

// dispatchTurnBatch starts a new session immediately if under the chat's
// concurrent session cap, otherwise queues it behind active sessions.
func (s *Service) dispatchTurnBatch(msgs []core.IncomingMessage, pol chatPolicy) {
	if len(msgs) == 0 {
		return
	}
	last := msgs[len(msgs)-1]
	key := chatKey(last.AccountID, last.ChatID)
	q := s.queueFor(last.AccountID, last.ChatID)
	capSessions := s.maxSessionsFor(pol)

	q.mu.Lock()
	if len(q.sessions) >= capSessions {
		q.queuedTurns = append(q.queuedTurns, msgs)
		q.queuedIndependent = append(q.queuedIndependent, false)
		q.mu.Unlock()
		s.noticeQueued(msgs)
		return
	}
	sess := s.registerSessionLocked(q, msgs)
	q.mu.Unlock()

	if (s.noteTakeoverInBatch(msgs) || s.batchTakenOver(msgs)) && !s.isDirectlyAddressed(last.AccountID, last.ChatID, msgs) {
		s.Store.LogChat("info", last.AccountID, last.ChatID,
			fmt.Sprintf("skip batch msgs=%v: operator took over this topic", msgIDsOf(msgs)))
		s.dropSessionWithoutRun(key, q, sess, msgs)
		return
	}
	go s.runSession(key, q, sess, msgs, pol)
}

func (s *Service) registerSessionLocked(q *chatQueue, msgs []core.IncomingMessage) *activeSession {
	target := s.pickTurnTarget(msgs)
	sess := &activeSession{
		id:           secrets.NewID(),
		accountID:    target.AccountID,
		chatID:       target.ChatID,
		senderID:     target.SenderID,
		targetMsgID:  target.MsgID,
		activePrompt: batchPromptText(msgs),
		batch:        msgs,
		startedAt:    time.Now(),
	}
	q.sessions = append(q.sessions, sess)
	q.running = true
	q.steerable = true
	q.activeSender = target.SenderID
	q.activePrompt = sess.activePrompt
	q.activeBatch = msgs
	q.activeReplied = false
	q.activeStale = false
	s.trackSession(sess)
	return sess
}

func (s *Service) runSession(key string, q *chatQueue, sess *activeSession, msgs []core.IncomingMessage, pol chatPolicy) {
	defer func() {
		remSteering := sess.takeRemainingSteering()
		var nextTurn []core.IncomingMessage

		s.untrackSession(sess)
		nextIndependent := false

		q.mu.Lock()
		for i, cur := range q.sessions {
			if cur == sess {
				q.sessions = append(q.sessions[:i], q.sessions[i+1:]...)
				break
			}
		}
		if len(q.sessions) == 0 {
			q.running = false
			q.steerable = false
			q.activeSender = 0
			q.activePrompt = ""
			q.activeBatch = nil
			q.activeStale = false
		}
		if len(remSteering) > 0 && s.sessionCanceledByAdmin(sess) {
			// The admin canceled this job: its leftover group messages are
			// dropped instead of being judged again.
			last := remSteering[len(remSteering)-1]
			s.markTurn(last.AccountID, last.ChatID, msgIDsOf(remSteering), "silent")
			if s.Store != nil {
				s.Store.LogChat("info", last.AccountID, last.ChatID,
					fmt.Sprintf("job %s canceled from admin; dropped leftover msgs=%v", sess.id, msgIDsOf(remSteering)))
			}
			remSteering = nil
		}
		if len(remSteering) > 0 {
			// Unread steering messages left when the session finishes must never be dropped.
			q.pending = append(remSteering, q.pending...)
			if q.timer != nil {
				q.timer.Stop()
			}
			q.timer = time.AfterFunc(s.policyDebounceDelay(pol), func() { s.flush(key, q, pol) })
		} else if len(q.queuedTurns) > 0 && len(q.sessions) < s.maxSessionsFor(pol) {
			nextTurn = q.queuedTurns[0]
			q.queuedTurns = q.queuedTurns[1:]
			if len(q.queuedIndependent) > 0 {
				nextIndependent = q.queuedIndependent[0]
				q.queuedIndependent = q.queuedIndependent[1:]
			}
		} else if len(q.deferredRoute) > 0 && len(q.sessions) == 0 {
			// Routing failed earlier: re-evaluate through the normal
			// debounce + judgment path now that no session is running.
			q.pending = append(q.deferredRoute, q.pending...)
			q.deferredRoute = nil
			if q.firstAt.IsZero() {
				q.firstAt = time.Now()
			}
			s.schedulePendingLocked(key, q, pol, s.policyDebounceDelay(pol))
		} else if len(q.pending) > 0 && len(q.sessions) < s.maxSessionsFor(pol) {
			for _, m := range q.pending {
				if s.addressesBot(m) {
					q.fast = true
				}
			}
			if q.firstAt.IsZero() {
				q.firstAt = time.Now()
			}
			delay := s.policyDebounceDelay(pol)
			if q.fast {
				delay = s.fastTrackDelay()
			}
			s.schedulePendingLocked(key, q, pol, delay)
		}
		var nextSess *activeSession
		if len(nextTurn) > 0 {
			nextSess = s.registerSessionLocked(q, nextTurn)
			nextSess.independent = nextIndependent
		}
		q.mu.Unlock()

		if nextSess != nil {
			go s.runSession(key, q, nextSess, nextTurn, pol)
		}
	}()

	s.processSession(msgs, pol, sess, sess.drainSteering)
}

func (s *Service) process(msgs []core.IncomingMessage, pol chatPolicy) {
	s.processSession(msgs, pol, nil, nil)
}

func (s *Service) processWithSteering(msgs []core.IncomingMessage, pol chatPolicy, drainSteering func() []agent.SteeringMessage) {
	s.processSession(msgs, pol, nil, drainSteering)
}

func (s *Service) processSession(msgs []core.IncomingMessage, pol chatPolicy, sess *activeSession, drainSteering func() []agent.SteeringMessage) {
	last := msgs[len(msgs)-1]
	target := s.pickTurnTarget(msgs)
	budget := newJobBudget(10 * time.Minute)
	ctx := tools.WithDeadlineExtender(budget, budget)
	cancel := budget.Cancel
	defer cancel()
	if sess != nil {
		sess.setCancel(cancel)
	}
	acct, err := s.LoadAccount(last.AccountID)
	if err != nil {
		return
	}
	profile, err := s.LoadProfile(acct.ModelProfileID)
	if err != nil {
		s.Store.LogChat("error", acct.ID, last.ChatID, "no model profile configured for account "+acct.ID+": "+err.Error()+" (not sent to chat)")
		return
	}

	batchIDs := msgIDsOf(msgs)
	maxID := maxMsgID(msgs)
	s.releaseHandled(last.AccountID, last.ChatID, batchIDs)
	s.advanceWatermark(last.AccountID, last.ChatID, maxID)

	directlyAddressed := s.isDirectlyAddressed(acct.ID, last.ChatID, msgs)
	// A reply after a browser handoff continues the original task: always handle it.
	if !directlyAddressed && tools.HasBrowserHandoffPending(s.Store, acct.ID, last.ChatID, browserHandoffContinuationTTL) {
		directlyAddressed = true
	}
	var sel *ContextSelectionResult
	var candidates []memory.Entry
	judgmentSelected := false

	// Determine whether to run the unified single-call context selection & relevance decision.
	needSelectiveJudge := pol.Selective && !directlyAddressed
	if needSelectiveJudge && isGroupChat(last.ChatType) &&
		strings.TrimSpace(pol.SelectiveConditions) == "" &&
		strings.TrimSpace(pol.Rules) == "" &&
		pol.SamplingMode != SamplingModeInterval {
		// Selective group with no configured conditions or rules stays quiet when not addressed.
		s.logSelective(acct.ID, last.ChatID, batchIDs, "ignore", "no selective reply conditions configured")
		s.markTurn(last.AccountID, last.ChatID, batchIDs, "silent")
		return
	}

	isButtonBatch := false
	for _, m := range msgs {
		if m.IsButtonCallback || strings.HasPrefix(strings.TrimSpace(m.Text), "[按鈕選擇]") {
			isButtonBatch = true
			break
		}
	}
	runContextSelect := !isButtonBatch && (needSelectiveJudge || pol.SamplingMode == SamplingModeInterval || pol.LookbackCount > 0)
	if runContextSelect {
		// If a selective group has configured selective_conditions and decision.Service is active
		// with SelectiveReply enabled, honor the existing calibrated gate first when not addressed.
		if needSelectiveJudge && isGroupChat(last.ChatType) {
			// Per-message addressee judgment: reply only to a message
			// addressed to the bot, or an open in-scope question nobody is
			// already handling. The qualifying message becomes the target.
			aj := s.judgeAddressees(ctx, acct, pol, msgs)
			if !aj.Reply {
				s.markTurn(last.AccountID, last.ChatID, batchIDs, "silent")
				return
			}
			if aj.Target != nil {
				target = *aj.Target
				// The mandate follows this one selected message.
				judgmentSelected = true
			}
			// Passed calibrated gate: if LookbackCount > 0, still select context & mode.
			if pol.LookbackCount > 0 {
				sel, candidates = s.selectContextAndDecide(ctx, acct, pol, msgs, true)
			}
		} else {
			sel, candidates = s.selectContextAndDecide(ctx, acct, pol, msgs, directlyAddressed)
			if !sel.ShouldHandle {
				s.logSelective(acct.ID, last.ChatID, batchIDs, "ignore", "context_select: "+sel.Reason)
				s.markTurn(last.AccountID, last.ChatID, batchIDs, "silent")
				return
			}
			if pol.Selective {
				s.logSelective(acct.ID, last.ChatID, batchIDs, "reply", "context_select: "+sel.Reason)
			}
		}
	} else if pol.Selective {
		s.logSelective(acct.ID, last.ChatID, batchIDs, "reply", "directly addressed (@mention, reply to assistant, or button)")
	}

	sessionMode := ""
	taskSummary := ""
	ackText := ""
	contextHint := ""
	if sel != nil {
		if !sel.Fallback {
			sessionMode = sel.Mode
			taskSummary = sel.TaskSummary
			ackText = sel.AckText
			contextHint = s.formatSelectedContextHint(acct, sel, candidates)
		} else {
			sessionMode = SessionModeReact
		}
	}
	if sess != nil {
		sess.mode = sessionMode
		sess.taskSummary = taskSummary
	}

	// Full access / operator initiator follow the turn target's
	// identity only (audit H4): an operator message elsewhere in a
	// debounced group batch is context, it does not upgrade a
	// member-targeted turn to full access.
	initiator := "member"
	if target.IsOperator {
		initiator = "operator"
	}
	s.humanPresence(ctx, last.AccountID, last.ChatID, maxID)
	sessionID := ""
	if sess != nil {
		sessionID = sess.id
	}
	// Dispatcher pre-routing (deterministic, zero model cost): explicit
	// task status/cancel/steer is answered from the registry; explicit
	// background requests run as a restricted foreground dispatcher;
	// everything else keeps the direct path byte-for-byte, with the
	// in-flight task list appended when tasks are running.
	foreground := false
	var toolAllowlist []string
	if s.dispatcherEnabled() {
		route := dispatch.PreRoute(turnQueryText(target, msgs))
		switch route.Mode {
		case dispatch.RouteStatus, dispatch.RouteCancel, dispatch.RouteSteer:
			if s.handleDispatchPreRoute(ctx, acct, msgs, route) {
				s.markTurn(last.AccountID, last.ChatID, batchIDs, "silent")
				return
			}
		case dispatch.RouteDispatch:
			foreground = true
			toolAllowlist = foregroundToolAllowlist()
			sessionMode = SessionModeReact
			hint := foregroundDispatchRules
			if tasks := s.activeTasksHint(acct.ID, last.ChatID); tasks != "" {
				hint += "\n" + tasks
			}
			if contextHint != "" {
				hint += "\n" + contextHint
			}
			contextHint = hint
		default:
			// Merged judgment (Phase 2): the context-select call that
			// already ran may route this turn to the foreground
			// dispatcher — no extra model call.
			if sel != nil && !sel.Fallback && sel.DispatchMode == "dispatch" {
				foreground = true
				toolAllowlist = foregroundToolAllowlist()
				sessionMode = SessionModeReact
				hint := foregroundDispatchRules
				if contextHint != "" {
					hint += "\n" + contextHint
				}
				contextHint = hint
			}
			if tasks := s.activeTasksHint(acct.ID, last.ChatID); tasks != "" {
				if contextHint != "" {
					contextHint += "\n"
				}
				contextHint += tasks
			}
		}
	}
	var toolCategories []string
	if sel != nil && !sel.Fallback {
		toolCategories = sel.ToolCategories
	}
	_, _ = s.runAgent(ctx, acct, profile, target, pol, runOptions{
		judgmentSelected:    judgmentSelected && isGroupChat(target.ChatType),
		initiator:           initiator,
		fullAccess:          pol.FullAccess || target.IsOperator,
		batch:               msgs,
		drainSteering:       drainSteering,
		sessionID:           sessionID,
		independentSession:  sess != nil && sess.independent,
		sessionMode:         sessionMode,
		taskSummary:         taskSummary,
		ackText:             ackText,
		selectedContextHint: contextHint,
		foreground:          foreground,
		toolAllowlist:       toolAllowlist,
		toolCategories:      toolCategories,
	})
	s.markTurn(last.AccountID, last.ChatID, batchIDs, "silent")
}

// isDirectlyAddressed returns true when any message in the batch @mentions
// this account or replies directly to one of our own assistant messages.
func (s *Service) isDirectlyAddressed(accountID string, chatID int64, msgs []core.IncomingMessage) bool {
	for _, m := range msgs {
		if m.Mentioned || m.IsButtonCallback || strings.HasPrefix(m.Text, "[按鈕選擇]") {
			return true
		}
		if m.ReplyToID > 0 && s.Memory != nil {
			if ref, err := s.Memory.FindByTGMsgID(accountID, chatID, m.ReplyToID); err == nil && ref != nil && ref.Role == "assistant" {
				return true
			}
		}
	}
	return false
}

// judgeReply asks the utility model: reply / ignore / react:<emoji>.
func (s *Service) judgeReply(ctx context.Context, acct *Account, msgs []core.IncomingMessage) string {
	var sb strings.Builder
	for _, m := range msgs {
		who := s.speakerName(m.AccountID, m.SenderID, m.SenderName)
		if m.IsOperator {
			who += " (operator)"
		}
		fmt.Fprintf(&sb, "%s: %s", who, m.Text)
		if rc := s.judgeReplyContext(m); rc != "" {
			fmt.Fprintf(&sb, " %s", rc)
		}
		sb.WriteString("\n")
	}
	out, err := s.generateUtility(ctx, acct,
		"You decide whether an AI assistant in a selective group chat should respond. "+
			"Answer exactly one of: reply, ignore, react:<emoji>. "+
			"The strong default is ignore: whenever there is any doubt, answer ignore. "+
			"Do NOT chime in on human-to-human back-and-forth, casual banter, jokes, status updates between teammates, "+
			"short reactions (好, 對, 😂, 收到), or discussions where nobody is asking the assistant. "+
			"Answer reply ONLY when someone is clearly asking the assistant, or asks the whole group a question that "+
			"requires the assistant's help or technical verification and nobody else is already answering it, "+
			"or explicitly mentions/calls the assistant. "+
			"If a message replies to ANOTHER member's message (not the assistant's own) and does not mention the assistant, "+
			"answer ignore unless it is clearly asking the assistant. "+
			"Messages from the operator follow the same rules: the operator talking to other members is not talking to the assistant. "+
			"Use react:<emoji> rarely, only for brief lighthearted moments, never for every message.",
		sb.String())
	if err != nil {
		// Selective groups: when in doubt, stay quiet.
		return "ignore"
	}
	out = strings.TrimSpace(strings.ToLower(out))
	if out == "ignore" || strings.HasPrefix(out, "react:") {
		return out
	}
	return "reply"
}

// judgeReplyContext describes what a message replies to, so the selective
// judge can tell replies to other members apart from replies to the bot.
func (s *Service) judgeReplyContext(m core.IncomingMessage) string {
	if m.ReplyToID <= 0 && strings.TrimSpace(m.ReplyQuote) == "" {
		return ""
	}
	target, text, isBot := "another member", strings.TrimSpace(m.ReplyQuote), false
	if m.ReplyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(m.AccountID, m.ChatID, m.ReplyToID); err == nil && ref != nil {
			if ref.Role == "assistant" {
				isBot = true
				target = "the assistant's own message"
			} else if ref.Sender != "" {
				target = "another member " + ref.Sender
			}
			if text == "" {
				text = ref.Content
			}
		}
	}
	if isBot {
		if text == "" {
			return "[replying to the assistant's own message]"
		}
		return fmt.Sprintf("[replying to the assistant's own message: %q]", truncateRunes(text, 160))
	}
	if text == "" {
		return fmt.Sprintf("[replying to %s's message]", target)
	}
	return fmt.Sprintf("[replying to %s: %q]", target, truncateRunes(text, 160))
}

// RunRoutine executes a scheduled routine/proactive/heartbeat/goal.
//
// Permission model (decided): proactive is strictly read-only
// (tc.ReadOnly=true, FullAccess=false — notify only, never act).
// Heartbeat is the operator's own checklist, so it may act
// (FullAccess=true) but every action is audit-marked
// initiator=heartbeat. Routine/goal may act with FullAccess.
//
// Acceptance gate: when the dispatcher is enabled the routine body
// itself passes GateAcceptance at inferred strength before any
// model runs (gateRoutineRun) — timer, event, webhook and manual
// firings all enter here. Under policy observe/off the firing is
// recorded as a decision and held: return nil, no model spend, the
// routine is not disabled, its next slot fires as scheduled, and a
// goal is not judged achieved. Dispatcher disabled: unchanged.
func (s *Service) RunRoutine(ctx context.Context, r scheduler.Routine) error {
	proceed, err := s.gateRoutineRun(r)
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}
	acct, err := s.LoadAccount(r.AccountID)
	if err != nil {
		return err
	}
	if !acct.Enabled {
		return fmt.Errorf("account %s disabled", r.AccountID)
	}
	profile, err := s.LoadProfile(acct.ModelProfileID)
	if err != nil {
		return err
	}
	chatID := r.ChatID
	if chatID == 0 {
		chatID = acct.OperatorUserID
	}
	prompt := r.Prompt
	opts := runOptions{initiator: r.Kind, overridePrompt: prompt, fullAccess: true}
	switch r.Kind {
	case "proactive":
		opts.readOnly = true
		opts.fullAccess = false
		opts.overridePrompt = "唯讀檢查，只回報值得注意的事，不要採取行動。\n" + prompt
	case "heartbeat":
		opts.overridePrompt = "Heartbeat 檢查清單，逐項確認，有事才回報，沒事回覆 HEARTBEAT_OK。\n" + prompt
	case "goal":
		opts.overridePrompt = fmt.Sprintf(
			"目標型任務。達成定義：%s\n任務：%s\n朝目標推進；未達成前不要宣告完成。", r.Outcome, prompt)
	}
	msg := core.IncomingMessage{AccountID: r.AccountID, ChatID: chatID, ChatType: "private",
		SenderName: "scheduler", Text: opts.overridePrompt, At: time.Now()}
	pol := chatPolicy{Found: true, Accepted: true, FullAccess: opts.fullAccess}
	text, err := s.runAgent(ctx, acct, profile, msg, pol, opts)
	if err != nil {
		return err
	}
	// Goal routines stop only when the utility judge confirms the
	// outcome. Plain routines never self-declare completion: a result
	// claiming 「已完成」 does not disable them.
	if r.Kind == "goal" && s.Scheduler != nil && s.judgeGoalAchieved(ctx, acct, r, text) {
		if err := s.Scheduler.SetEnabled(r.AccountID, r.ID, false); err == nil {
			s.Store.Audit(r.AccountID, "routine", "goal_achieved", r.ID, text, "")
			_ = s.NotifyOperator(ctx, r.AccountID,
				fmt.Sprintf("目標已達成，排程已停用：%s（%s）\n達成定義：%s", r.Name, r.ID, r.Outcome))
		}
	}
	return nil
}

type runOptions struct {
	initiator       string
	overridePrompt  string
	readOnly        bool
	fullAccess      bool
	suppressSend    bool // handoff: result returns to caller, not to chat
	skipLearning    bool
	handoffDepth    int
	historyOverride []*agent.Message
	// batch holds every message flushed together for this turn (nil for
	// single-message / unattended runs) so all speakers' identity cards
	// can be injected.
	batch               []core.IncomingMessage
	drainSteering       func() []agent.SteeringMessage
	triggerSource       string
	sessionID           string
	independentSession  bool
	subagentRunID       string
	sessionMode         string // "react" | "plan_execute" | ""
	taskSummary         string
	ackText             string
	selectedContextHint string
	// Dispatcher fields: owning task, restricted toolset, checkpoints.
	taskID         string
	parentJobID    string
	taskLeaseOwner string
	taskResumed    bool
	foreground     bool
	toolAllowlist  []string
	// toolCategories from the merged context-select judgment: when
	// non-empty the tool selector narrows by category deterministically
	// instead of its own model call.
	toolCategories []string
	// judgmentSelected: the addressee judgment picked this turn's
	// target message (see core.ToolContext.JudgmentSelected).
	judgmentSelected bool
	checkpointLLM  func(iter int, content string, toolCalls []string, promptTokens, completionTokens int)
	// onToolComplete fires after every tool call of this run
	// (dispatch executor stamps task progress from it, audit M1).
	onToolComplete func(toolName string, toolErr error)
	// preIterCheck fires before each model iteration (OnModelStart);
	// the dispatch executor wires ExecEnv.PreIterCheck here so an
	// over-budget task pauses before spending another call (M13).
	preIterCheck func(iter int)
	// utilityTokenSink receives estimated utility-model spend made
	// inside this run (compaction summarizer) so the dispatch
	// executor can charge it to the task ledger (M13).
	utilityTokenSink func(n int64)
}

// toolRegistry adapts tools.BuildToolsForQuery to agent.ToolRegistry.
type toolRegistry struct {
	deps *tools.Deps
	tc   core.ToolContext
}

func (r toolRegistry) ToolsForQuery(query string) []agent.Tool {
	return tools.BuildToolsForQuery(r.deps, r.tc, query)
}

var _ agent.ToolRegistry = toolRegistry{}

// runAgent executes one turn with governance: budget gate, compaction
// thrash guard, stop-check for unattended runs, learning afterwards.
func (s *Service) runAgent(ctx context.Context, acct *Account, profile *agent.Profile,
	msg core.IncomingMessage, pol chatPolicy, opts runOptions) (string, error) {
	initiator := opts.initiator
	if initiator == "" {
		initiator = "member"
		if msg.IsOperator {
			initiator = "operator"
		}
	}
	runID := opts.sessionID
	if runID == "" {
		runID = secrets.NewID()
	}
	// Show "typing…" from the start of an interactive chat turn (thinking,
	// tools, Cursor) until the reply is delivered. Same condition as paced
	// replies: an incoming chat message, attended, and sent to the chat.
	if msg.MsgID > 0 && !isUnattended(initiator) && !opts.suppressSend {
		if tr := s.startTypingRefresher(ctx, acct.ID, msg.ChatID); tr != nil {
			defer tr.stop()
			ctx = withTypingRefresher(ctx, tr)
		}
	}
	// Live Job & per-loop tracking (Muse-style observability + admin cancel).
	// The job row is created here, at the very start of the turn, before
	// the budget check, history compaction and tool selection (which may
	// each call a model), so the admin job list shows the turn while it
	// is still waiting on those pre-run steps. The deferred FinishJob
	// below closes it on every later return path.
	parentCtx := ctx
	var currentIter atomic.Int32
	query := msg.Text
	if opts.overridePrompt != "" {
		query = opts.overridePrompt
	}
	jobFinalized := false
	jobStatus := "done"
	jobReply := ""
	jobErrText := ""
	if s.Jobs != nil {
		trigger := opts.triggerSource
		if trigger == "" {
			switch initiator {
			case "routine":
				trigger = "cron"
			case "heartbeat", "proactive", "handoff", "subagent":
				trigger = initiator
			default:
				if strings.HasPrefix(opts.overridePrompt, "[密鑰表單") || strings.Contains(query, "密鑰表單") {
					trigger = "secret_callback"
				} else if msg.ChatType == "private" {
					trigger = "telegram_dm"
				} else if msg.ChatType != "" {
					trigger = "telegram_group"
				} else {
					trigger = initiator
				}
			}
		}
		chatTitle := strings.TrimSpace(msg.ChatTitle)
		if chatTitle == "" {
			chatTitle = strings.TrimSpace(msg.SenderName)
		}
		trigger = s.resumedTriggerSource(acct.ID, msg.ChatID, msg.MsgID, trigger)
		ctx, _ = s.Jobs.StartJob(ctx, store.AgentJob{
			ID:            runID,
			AccountID:     acct.ID,
			ChatID:        msg.ChatID,
			ChatTitle:     chatTitle,
			TriggerSource: trigger,
			UserPrompt:    query,
		})
		if opts.taskID != "" || opts.parentJobID != "" {
			_, _ = s.Store.DB().Exec(`UPDATE agent_jobs SET task_id=?, parent_job_id=? WHERE id=?`,
				opts.taskID, opts.parentJobID, runID)
			if reg := s.dispatchRegistry(); reg != nil && opts.taskID != "" {
				reg.SetJobID(opts.taskID, runID)
			}
		}
		defer func() {
			if !jobFinalized {
				s.Jobs.FinishJob(runID, jobStatus, jobReply, jobErrText)
			}
		}()
	}
	// Budget gate before any model spend.
	if err := s.checkBudget(ctx, acct); err != nil {
		// Budget pause is an internal condition: logged for the admin
		// Logs page, never posted into the chat.
		s.Store.LogChat("error", acct.ID, msg.ChatID, "run paused: "+err.Error()+" (not sent to chat)")
		jobStatus = "failed"
		jobErrText = "run paused: " + err.Error()
		return "", err
	}
	subagentScopeID := opts.subagentRunID
	if subagentScopeID == "" && initiator == "subagent" {
		subagentScopeID = runID
	}
	// Compress before building history so a chat that already reached the
	// threshold (e.g. one summarized under the old rules) starts this turn
	// from the compressed, stable prefix.
	if opts.historyOverride == nil {
		s.maybeCompact(ctx, acct, msg.ChatID)
	}
	var deps *tools.Deps
	if s.ToolsDeps != nil {
		deps = s.ToolsDeps(acct.ID)
	}
	if deps == nil {
		deps = &tools.Deps{Store: s.Store, Memory: s.Memory}
	}
	if s.BridgeFor != nil {
		if b, ok := s.BridgeFor(acct.ID); ok {
			deps.Bridge = b
		}
	}
	var batchMsgIDs []int
	for _, bm := range opts.batch {
		if bm.MsgID > 0 {
			batchMsgIDs = append(batchMsgIDs, bm.MsgID)
		}
	}
	tc := core.ToolContext{AccountID: acct.ID, ChatID: msg.ChatID, ChatType: msg.ChatType,
		Initiator: initiator, SenderID: msg.SenderID, SenderName: msg.SenderName,
		FullAccess: opts.fullAccess || msg.IsOperator,
		ReadOnly:   opts.readOnly, RunID: runID,
		UserText:      s.cursorUserText(msg, opts),
		TriggerMsgID:  msg.MsgID,
		ReplyToID:     msg.ReplyToID,
		Mentioned:        msg.Mentioned || msg.IsButtonCallback,
		JudgmentSelected: opts.judgmentSelected,
		MediaPath:        msg.MediaPath,
		MediaMIME:     msg.MediaMIME,
		BatchMsgIDs:   batchMsgIDs,
		TaskID:        opts.taskID,
		ToolAllowlist: opts.toolAllowlist,
		Foreground:    opts.foreground,
		TaskResumed:   opts.taskResumed, TaskLeaseOwner: opts.taskLeaseOwner}
	// Handoff execution + tool narrowing selector injection.
	depth := opts.handoffDepth
	deps.HandoffDepth = depth
	s.ensureLetta()
	if deps.LettaBlocks == nil {
		deps.LettaBlocks = s.LettaBlocks
	}
	if deps.LettaSources == nil {
		deps.LettaSources = s.LettaSources
	}
	if deps.LettaToolRules == nil {
		deps.LettaToolRules = s.LettaToolRules
	}
	deps.Handoff = func(hctx context.Context, htc core.ToolContext, to, task, bounds, expected string) (string, error) {
		return s.handoff(hctx, htc, to, task, bounds, expected, depth)
	}
	deps.SpawnSubagent = func(sctx context.Context, stc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string) (string, error) {
		return s.spawnSubagent(sctx, stc, task, expected, readOnly, toolAllowlist, depth)
	}
	deps.DispatchTask = func(dctx context.Context, dtc core.ToolContext, brief dispatch.Brief, kind string) (string, error) {
		return s.dispatchTaskTool(dctx, dtc, brief, kind, depth)
	}
	deps.TaskStatus = s.taskStatusTool
	deps.TaskCancel = s.taskCancelTool
	deps.TaskSteer = s.taskSteerTool
	deps.TaskResume = s.taskResumeTool
	deps.TaskQuestion = s.taskQuestionTool
	if s.dispatcherEnabled() {
		deps.DispatchCursor = func(dctx context.Context, dtc core.ToolContext, req tools.CursorTaskRequest) (string, error) {
			return s.dispatchCursorTool(dctx, dtc, req, depth)
		}
	} else {
		deps.DispatchCursor = nil // synchronous cursor_task fallback
	}
	if opts.taskID != "" {
		leaseOwner := opts.taskLeaseOwner
		deps.TaskCheckpointLookup = func(taskID, stepName string) (string, bool) {
			reg := s.dispatchRegistry()
			if reg == nil {
				return "", false
			}
			step, err := reg.GetStep(taskID, stepName)
			if err != nil {
				return "", false
			}
			return step.OutputSummary, true
		}
		deps.TaskCheckpointRecord = func(taskID, stepName, output string) {
			reg := s.dispatchRegistry()
			if reg == nil {
				return
			}
			_, _, _ = reg.CheckpointStep(taskID, leaseOwner, dispatch.Step{
				StepName: stepName, OutputSummary: output,
			})
		}
	}
	if len(opts.toolCategories) > 0 && len(opts.toolAllowlist) == 0 {
		deps.ToolSelector = categoryToolSelector(opts.toolCategories)
	} else {
		deps.ToolSelector = s.makeToolSelector(ctx, acct)
	}
	if deps.RequestApproval == nil {
		deps.RequestApproval = s.RequestApproval
	}
	if deps.TaintGrant == nil {
		deps.TaintGrant = func(accountID string, chatID int64, pattern string) bool {
			return s.CheckGrant(accountID, chatID, "taint", pattern)
		}
	}
	if deps.TaintOnceConsume == nil {
		deps.TaintOnceConsume = s.ConsumeTaintOnce
	}
	if deps.ParkTaskForApproval == nil {
		deps.ParkTaskForApproval = s.parkTaskForApproval
	}
	if deps.WatchManage == nil {
		deps.WatchManage = s.watchManageTool
	}
	if deps.NotifyOperator == nil {
		deps.NotifyOperator = s.NotifyOperator
		if deps.NotifyOperatorMessage == nil {
			deps.NotifyOperatorMessage = s.NotifyOperatorMessage
		}
		if deps.SendOperatorQuestion == nil {
			deps.SendOperatorQuestion = s.SendOperatorQuestion
		}
	}
	if deps.NotifyMemoryReview == nil {
		deps.NotifyMemoryReview = s.NotifyMemoryReview
	}

	// Tool selection sees the whole debounced batch, not only the turn
	// target's single message (a multi-part request may only make sense
	// when all parts are read together).
	toolQuery := query
	if opts.overridePrompt == "" {
		if bt := strings.TrimSpace(turnUserText(msg, opts)); bt != "" {
			toolQuery = bt
		}
	}
	var toolList []agent.Tool
	switch {
	case s.BenchTools != nil:
		// BenchTools wins over DisableTools and the registry: the
		// model sees exactly the injected (mock) tools, never the
		// real tool catalog.
		toolList = s.BenchTools
	case !s.DisableTools:
		toolList = toolRegistry{deps: deps, tc: tc}.ToolsForQuery(toolQuery)
	}

	// G6 resident slimming: standing tool guidance renders only for
	// tools this run can call or discover (loaded set, plus the
	// visible catalog when search_tools/call_tool discovery is
	// loaded). Restricted runs (bench/mock, tools disabled,
	// read-only) no longer pay for absent-tool procedures.
	avail := toolAvailability{}
	for _, t := range toolList {
		if t == nil {
			continue
		}
		if info, err := t.Info(ctx); err == nil && info != nil {
			avail[info.Name] = true
		}
	}
	if avail["search_tools"] {
		for _, name := range tools.VisibleToolNames(deps, tc) {
			avail[name] = true
		}
	}
	ctx = withToolAvailability(ctx, avail)
	buildInstr := s.buildInstructionForTools
	if opts.foreground {
		buildInstr = s.buildInstructionForeground
	}
	instruction := buildInstr(acct, msg, pol, cursorHandoffAvailable(core.ToolContext{
		Initiator: initiator, FullAccess: opts.fullAccess || msg.IsOperator, ReadOnly: opts.readOnly}), avail, subagentScopeID)
	if opts.foreground {
		instruction += "\n\n" + foregroundDispatchRules
	}
	buildHist := func() []*agent.Message {
		var history []*agent.Message
		if opts.historyOverride != nil {
			history = append(history, opts.historyOverride...)
		} else {
			history = s.buildHistoryBatch(ctx, acct, msg, opts.batch, subagentScopeID)
			if opts.overridePrompt != "" {
				history = append(history, agent.UserMessage(opts.overridePrompt))
			}
			if opts.selectedContextHint != "" {
				history = append(history, agent.UserMessage(opts.selectedContextHint))
			}
			if hint := s.browserHandoffContinuationHint(acct.ID, msg, initiator, opts); hint != "" {
				history = append(history, agent.UserMessage(hint))
			}
		}
		return history
	}
	history := buildHist()
	// Carry the previous job's investigation (final reply, file paths,
	// tool digest) into this follow-up turn in the same chat.
	prevJobReply := ""
	if opts.historyOverride == nil && initiator != "subagent" && !opts.independentSession {
		if _, pr, _, ok := s.previousChatJob(acct.ID, msg.ChatID, runID); ok {
			prevJobReply = pr
		}
		if f := s.previousJobFindings(acct.ID, msg.ChatID, runID); f != "" {
			history = append(history, agent.UserMessage(f))
		}
	}
	delegateImmediate, delegateCandidate := false, false
	if opts.overridePrompt == "" && opts.historyOverride == nil {
		delegateImmediate, delegateCandidate = delegationIntent(turnUserText(msg, opts), prevJobReply)
	}
	// Compaction thrash guard: unified model context threshold (single source of truth).
	// If estimated context exceeds the limit, run Letta self-summarizer compaction
	// (with pre-eviction memory save) once and re-check; still over means stop and report.
	th := s.contextThreshold(acct)
	limit := th.ContextWindow
	if est := estimateContext(instruction, history); est > limit {
		s.compactWithSelfSummarizer(ctx, acct, msg.ChatID, msg.ChatType, historyKeepVerbatim, historyKeepVerbatim)
		history = buildHist()
		if est2 := estimateContext(instruction, history); est2 > limit {
			reason := fmt.Sprintf(
				"context compaction thrash: estimated %d tokens > limit %d after compaction (estimate=runes/2); run stopped",
				est2, limit)
			s.Store.LogChat("error", acct.ID, msg.ChatID, "run stopped: "+reason+" (not sent to chat)")
			s.Store.Audit(acct.ID, initiator, "compaction_thrash", "", "", reason)
			jobStatus = "failed"
			jobErrText = reason
			if s.Jobs != nil {
				s.Jobs.RecordStep(runID, 0, "error", "", reason, 0, true)
			}
			return "", fmt.Errorf("%s", reason)
		}
	}

	prevToolStart, prevToolEnd := deps.OnToolStart, deps.OnToolEnd
	deps.OnToolStart = func(rID, toolName, argsJSON string) {
		if rID == runID {
			s.noteToolStart(runID, toolName)
		}
		if prevToolStart != nil {
			prevToolStart(rID, toolName, argsJSON)
		}
	}
	deps.OnToolEnd = func(rID, toolName, argsJSON, result string, toolErr error, durMS int64) {
		if rID == runID {
			s.noteToolEnd(runID, toolName)
			if opts.onToolComplete != nil {
				opts.onToolComplete(toolName, toolErr)
			}
		}
		if prevToolEnd != nil {
			prevToolEnd(rID, toolName, argsJSON, result, toolErr, durMS)
		}
	}
	defer s.noteToolEnd(runID, "")
	if s.Jobs != nil {
		deps.OnMemoryEdit = func(rID string) {
			if rID == runID {
				s.Jobs.RecordMemoryEdit(runID, 1)
			}
		}
		deps.OnToolStart = func(rID, toolName, argsJSON string) {
			if rID != runID {
				return
			}
			iter := int(currentIter.Load())
			s.Jobs.RecordStep(runID, iter, "tool_start", toolName, argsJSON, 0, false)
			if toolName == "request_secret_input" || toolName == "ask_person" {
				s.Jobs.SetStatus(runID, "waiting_input", "等待使用者回覆："+toolName)
			}
		}
		deps.OnToolEnd = func(rID, toolName, argsJSON, result string, toolErr error, durMS int64) {
			if rID != runID {
				return
			}
			if opts.onToolComplete != nil {
				opts.onToolComplete(toolName, toolErr)
			}
			iter := int(currentIter.Load())
			summary := result
			isErr := toolErr != nil
			if toolErr != nil {
				if summary != "" {
					summary = "ERROR: " + toolErr.Error() + " | " + summary
				} else {
					summary = "ERROR: " + toolErr.Error()
				}
			}
			s.Jobs.RecordStep(runID, iter, "tool_end", toolName, summary, durMS, isErr)
			if toolName == "request_secret_input" || toolName == "ask_person" {
				s.Jobs.SetStatus(runID, "running", "")
			}
		}
	}

	// Interactive chats report progress according to session mode:
	//   - Simple ReAct: put a 👀 reaction on the triggering message, send only final answer.
	//   - Plan-Execute / long: send one start message, edit it in-place per stage, send final as NEW message.
	var progress *progressForwarder
	if !isUnattended(initiator) && !opts.suppressSend && msg.MsgID > 0 {
		rt := 0
		if msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned {
			rt = msg.MsgID
		}
		progress = &progressForwarder{
			s:           s,
			acct:        acct,
			msg:         msg,
			replyTo:     rt,
			sessionMode: opts.sessionMode,
			now:         time.Now,
		}
		defer progress.close()
		switch opts.sessionMode {
		case SessionModeReact:
			progress.startReaction(ctx)
		case SessionModePlanExecute:
			progress.startProgressMessage(ctx, opts.ackText, opts.taskSummary)
		}
	}
	deps.OnCursorAgentLaunched = func(jobID, agentID, cursorRunID, agentURL string) {
		if s.Jobs != nil && jobID == runID {
			s.Jobs.SetCursorAgent(jobID, agentID, cursorRunID, agentURL)
		}
	}
	deps.OnCursorNotice = func(nctx context.Context, rID, noticeText string) int {
		if rID != runID || strings.TrimSpace(noticeText) == "" {
			return 0
		}
		if progress != nil {
			progress.sendOrEdit(nctx, noticeText, true)
			return progress.currentMsgID()
		}
		return 0
	}
	hooks := &agent.RunHooks{
		DrainSteering: opts.drainSteering,
		Background:    isUnattended(initiator),
		CheckLoopStop: func() string { return deps.LoopStopReason(runID) },
		Delegate: &agent.DelegateGuard{Available: cursorHandoffAvailable(tc) && toolListHas(toolList, "cursor_task"),
			Immediate: delegateImmediate, Candidate: delegateCandidate},
		ContextTokenLimit: limit,
		Summarize: func(sctx context.Context, text string) (string, error) {
			out, err := s.generateUtility(sctx, acct, letta.SelfSummarizerSystemPrompt, text)
			if opts.utilityTokenSink != nil {
				// generateUtility exposes no provider usage; charge
				// the runes/2 estimate of prompt+reply (M13).
				opts.utilityTokenSink(int64(EstimateTokens(letta.SelfSummarizerSystemPrompt + text + out)))
			}
			return out, err
		},
		OnPreEvictionSave: func(sctx context.Context, evicting []*agent.Message) {
			s.preEvictionSaveMessages(sctx, acct, msg.ChatID, msg.ChatType, evicting)
		},
	}
	if progress != nil {
		hooks.OnProgressText = progress.onText
	}
	planQuery := turnUserText(msg, opts)
	if strings.TrimSpace(planQuery) == "" {
		planQuery = query
	}
	planEnabled := opts.sessionMode != SessionModeReact
	if planEnabled {
		hooks.PlanExec = &agent.PlanExecConfig{
			Enabled:          true,
			UserQuery:        planQuery,
			HasCursorOutcome: func() bool { return deps.HasCursorOutcome(runID) },
			OnPlanEvent: func(pctx context.Context, kind, detail string) {
				if s.Jobs != nil {
					s.Jobs.RecordStep(runID, int(currentIter.Load()), kind, "", detail, 0, false)
				}
				if kind == "plan_created" || kind == "plan_replan" || kind == "plan_early_finish" {
					s.Store.LogChat("info", acct.ID, msg.ChatID, kind+": "+detail)
				}
				if progress != nil {
					progress.onPlanEvent(pctx, kind, detail)
				}
			},
		}
	}
	if s.Jobs != nil {
		hooks.OnModelStart = func(_ context.Context, iter int, msgCount int) {
			currentIter.Store(int32(iter))
			s.Jobs.RecordStep(runID, iter, "model_start", "",
				fmt.Sprintf("第 %d 輪模型推理開始（messages=%d）", iter, msgCount), 0, false)
		}
		hooks.OnModelEnd = func(_ context.Context, iter int, durMS int64, content string, toolCalls []string, pt, ct int) {
			var parts []string
			if len(toolCalls) > 0 {
				parts = append(parts, "呼叫工具: "+strings.Join(toolCalls, ", "))
			} else {
				parts = append(parts, "產生最終回覆")
			}
			if pt > 0 || ct > 0 {
				parts = append(parts, fmt.Sprintf("tokens=%d/%d", pt, ct))
			}
			if pt > 0 {
				s.Jobs.RecordContextTokens(runID, pt)
			}
			s.Jobs.RecordStep(runID, iter, "model_end", "", strings.Join(parts, " · "), durMS, false)
			if strings.TrimSpace(content) != "" && len(toolCalls) > 0 {
				s.Jobs.RecordStep(runID, iter, "assistant_text", "", content, 0, false)
			}
		}
		hooks.OnReasoning = func(_ context.Context, iter int, reasoning string) {
			s.Jobs.RecordStepWithReasoning(runID, iter, "thought", "", "內心獨白", reasoning, 0, false)
		}
	}
	if opts.checkpointLLM != nil {
		prevOnModelEnd := hooks.OnModelEnd
		hooks.OnModelEnd = func(mctx context.Context, iter int, durMS int64, content string, toolCalls []string, pt, ct int) {
			if prevOnModelEnd != nil {
				prevOnModelEnd(mctx, iter, durMS, content, toolCalls, pt, ct)
			}
			currentIter.Store(int32(iter))
			opts.checkpointLLM(iter, content, toolCalls, pt, ct)
		}
		if hooks.OnModelStart == nil {
			hooks.OnModelStart = func(_ context.Context, iter int, msgCount int) {
				currentIter.Store(int32(iter))
			}
		}
	}
	if opts.preIterCheck != nil {
		prevOnModelStart := hooks.OnModelStart
		hooks.OnModelStart = func(mctx context.Context, iter int, msgCount int) {
			if prevOnModelStart != nil {
				prevOnModelStart(mctx, iter, msgCount)
			}
			currentIter.Store(int32(iter))
			opts.preIterCheck(iter)
		}
	}
	if cursorOutcomeTestHook != nil {
		cursorOutcomeTestHook(runID)
	}
	// Recheck: the operator may have taken over while this job was being
	// prepared (sampling, context selection). Stop before reasoning.
	if !isUnattended(initiator) && s.recheckTakeoverBeforeStart(acct, opts.batch, s.sessionByID(runID)) {
		if s.Jobs != nil {
			jobStatus = "canceled"
			jobErrText = "操作者已接手，停止處理"
		}
		return "", nil
	}
	runCtx := agent.WithRunHooks(ctx, hooks)
	res, err := s.Runner.Run(runCtx, acct.ID, *profile, instruction, history, toolList, agent.DefaultMaxIterations)
	if err != nil {
		if s.Jobs != nil {
			if (ctx.Err() == context.Canceled && parentCtx.Err() == nil) || errors.Is(err, context.Canceled) {
				jobStatus = "canceled"
				jobErrText = "已中止"
			} else {
				jobStatus = "failed"
				jobErrText = err.Error()
			}
			s.Jobs.RecordStep(runID, int(currentIter.Load()), "error", "", err.Error(), 0, true)
		}
		// LLM/provider/runtime failures (e.g. HTTP 402) are recorded in
		// app_logs for the admin Logs page and never sent to Telegram.
		s.Store.LogChat("error", acct.ID, msg.ChatID,
			fmt.Sprintf("agent run failed (initiator=%s, not sent to chat): %v", initiator, err))
		// A cursor_task that was running when the run died (timeout,
		// kill) must not vanish silently: tell the chat what Cursor
		// produced, or that it failed.
		cursorNotified := false
		if co, ok := deps.TakeCursorOutcome(runID); ok && !opts.suppressSend && msg.MsgID > 0 {
			s.sendCursorOutcomeAfterFailure(ctx, acct, msg, co, progress)
			cursorNotified = true
		}
		// Never leave an interactive chat completely silent on a hard timeout.
		isCanceled := (ctx.Err() == context.Canceled && parentCtx.Err() == nil) || errors.Is(err, context.Canceled)
		isTimeout := errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)
		if !cursorNotified && !isCanceled && isTimeout && !opts.suppressSend && msg.MsgID > 0 && !isUnattended(initiator) {
			s.sendTimeoutFallback(ctx, acct, msg, progress, runID)
		}
		// Other terminal failures (e.g. repeated empty choices or a
		// provider error) must not leave an interactive chat silent.
		if !cursorNotified && !isCanceled && !isTimeout && !opts.suppressSend && msg.MsgID > 0 && !isUnattended(initiator) {
			s.sendFailureFallback(acct, msg, progress)
		}
		return "", err
	}
	if res.StopReason != "" {
		s.Store.LogChat("warn", acct.ID, msg.ChatID,
			fmt.Sprintf("agent run wrapped up early (stop_reason=%s, tool_calls=%d)", res.StopReason, res.ToolCalls))
	}
	text := strings.TrimSpace(res.Text)
	cursorRan := false
	promiseUnfulfilled := false
	// Cursor handoff: when this turn dispatched cursor_task, the chat gets
	// a short summary of Cursor's result instead of Cursor's long report
	// or the chat model's own text.
	var cursorDeliv *cursorDelivery
	if co, ok := deps.TakeCursorOutcome(runID); ok {
		cursorRan = true
		// Deliver the full Cursor result: inline when short, otherwise as
		// a .md document together with a short summary.
		if cd := s.prepareCursorDelivery(ctx, acct, deps, runID, co); cd != nil {
			cursorDeliv = cd
			text = cd.text
		} else if ct := s.summarizeCursorOutcome(ctx, acct, co); ct != "" {
			text = ct
		}
	}

	// Promise check: a reply that says the work will be / was handed to
	// Cursor while cursor_task never ran is either delegated for real or
	// rewritten to say it has not been handed off yet.
	if !cursorRan && text != "" && text != "HEARTBEAT_OK" {
		var forced bool
		text, promiseUnfulfilled, forced = s.promiseCheck(ctx, acct, deps, tc, runID, text, delegateCandidate || delegateImmediate, cursorRan)
		if forced {
			cursorRan = true
			if co, ok := deps.TakeCursorOutcome(runID); ok {
				if cd := s.prepareCursorDelivery(ctx, acct, deps, runID, co); cd != nil {
					cursorDeliv = cd
					text = cd.text
				} else if ct := s.summarizeCursorOutcome(ctx, acct, co); ct != "" {
					text = ct
				}
			}
		}
	}
	cutoff := res.StopReason != ""

	// Stop-check: unattended runs that hand work back to a human
	// without using tools get pushed back at most twice (nudge is not
	// stored in the conversation), then the result is reported as-is.
	if isUnattended(initiator) {
		for push := 0; push < 2 && text != "" && text != "HEARTBEAT_OK" &&
			res.ToolCalls == 0 && LooksLikeHandback(text); push++ {
			if err := s.checkBudget(ctx, acct); err != nil {
				break
			}
			s.Store.Log("info", fmt.Sprintf(
				"stop-check push %d account=%s initiator=%s", push+1, acct.ID, initiator))
			nudgeHist := append(append([]*agent.Message{}, history...),
				agent.AssistantMessage(text),
				agent.UserMessage("你剛才把事項丟回給人處理，但這是無人看守的排程執行，沒有人會接手。"+
					"請自己用工具把未竟事項做完；真的做不到就明確回報卡在哪裡、已嘗試什麼。"))
			nudgeHooks := *hooks
			nudgeHooks.PlanExec = nil
			res2, err2 := s.Runner.Run(agent.WithRunHooks(ctx, &nudgeHooks), acct.ID, *profile, instruction, nudgeHist, toolList, agent.DefaultMaxIterations)
			if err2 != nil {
				break
			}
			res = res2
			if t := strings.TrimSpace(res2.Text); t != "" {
				text = t
			}
		}
	}

	// Safety net: a browser run that stopped on a captcha / human-only step
	// without calling browser_handoff gets the remote browser button sent
	// into this chat automatically, so the user can take over directly.
	if !isUnattended(initiator) && !opts.suppressSend && msg.MsgID > 0 && deps != nil {
		used, captcha, retryStopped, called := deps.BrowserHandoffState(runID)
		if used && !called && (captcha != "" || retryStopped) {
			reason := "captcha"
			if captcha == "" {
				reason = "verification"
			}
			hctx, hcancel := context.WithTimeout(context.Background(), 20*time.Second)
			out, herr := tools.SendBrowserHandoff(hctx, deps, tc, reason, "")
			hcancel()
			if herr != nil || strings.Contains(out, "unavailable") || strings.Contains(out, "尚未能") {
				s.Store.LogChat("warn", acct.ID, msg.ChatID, fmt.Sprintf("auto browser_handoff not delivered: err=%v out=%s", herr, truncateRunes(out, 200)))
			} else {
				s.Store.LogChat("info", acct.ID, msg.ChatID, "auto browser_handoff sent after human-only browser step (captcha="+captcha+")")
				if !strings.Contains(text, "按鈕") {
					text = strings.TrimSpace(text) + "\n\n這邊有一步我自己過不了，你點上面那個開啟機器人瀏覽器的按鈕接手一下，弄好跟我說，我再接著處理。"
				}
			}
		}
	}

	// A tool-argument validation error returned as the model's text (for
	// example a provider rejecting a malformed tool call) is not a reply.
	// Hand it back to the model once so it can retry the call.
	if !cursorRan && core.IsToolErrorOnlyText(text) && !isUnattended(initiator) {
		s.Store.LogChat("warn", acct.ID, msg.ChatID, "model returned a tool validation error as text; asking it to retry")
		if err := s.checkBudget(ctx, acct); err == nil {
			nudgeHist := append(append([]*agent.Message{}, history...),
				agent.AssistantMessage(text),
				agent.UserMessage("[tool error] 剛才的工具呼叫參數格式不正確，沒有執行。請修正參數後重新呼叫工具（參數必須是 JSON 物件，數字欄位可以直接給數字），或直接根據已知資料回覆。不要把工具錯誤訊息當成回覆內容。"))
			nudgeHooks := *hooks
			nudgeHooks.PlanExec = nil
			if res2, err2 := s.Runner.Run(agent.WithRunHooks(ctx, &nudgeHooks), acct.ID, *profile, instruction, nudgeHist, toolList, agent.DefaultMaxIterations); err2 == nil && res2 != nil {
				text = strings.TrimSpace(res2.Text)
			}
		}
		if core.IsToolErrorOnlyText(text) || text == "" {
			text = toolErrorUnfinishedText
		}
	}

	// Reply hygiene: an opener / statement of intent is not a result.
	// Ask once for the actual findings; if it is still only an opener,
	// say honestly that nothing was concluded.
	if !cursorRan && isOpenerOnlyReply(text) && !isUnattended(initiator) {
		if err := s.checkBudget(ctx, acct); err == nil {
			nudgeHist := append(append([]*agent.Message{}, history...),
				agent.AssistantMessage(text),
				agent.UserMessage("你剛才的回覆只是表示準備要做（例如「我來看一下…」），沒有給出結果。請把已經查到的結果整理出來回覆；如果還沒查完或工具失敗，就直接說明查到哪裡、卡在哪裡、還缺什麼，不要只說你要去查。"))
			nudgeHooks := *hooks
			nudgeHooks.PlanExec = nil
			if res2, err2 := s.Runner.Run(agent.WithRunHooks(ctx, &nudgeHooks), acct.ID, *profile, instruction, nudgeHist, toolList, agent.DefaultMaxIterations); err2 == nil && res2 != nil {
				if t := strings.TrimSpace(res2.Text); t != "" {
					text = t
				}
			}
		}
		if isOpenerOnlyReply(text) || strings.TrimSpace(core.StripToolErrorText(text)) == "" {
			text = openerUnfinishedText
		}
		s.Store.LogChat("info", acct.ID, msg.ChatID, "final reply was only an opener; asked for findings")
	}
	if stripped := strings.TrimSpace(core.StripToolErrorText(text)); stripped != text {
		if stripped == "" || isOpenerOnlyReply(stripped) {
			text = openerUnfinishedText
		} else {
			text = stripped
		}
	}

	// Format guard (G2): if the user's message carried an explicit,
	// mechanically checkable format request and the merged reply
	// violates it, run at most one bounded form-only repair turn
	// before multi-bubble splitting. Cursor summaries are exempt
	// (their content is a summary, not the requested form), as are
	// empty/heartbeat replies. Chat without an explicit format
	// request never triggers.
	if !cursorRan && text != "" && text != "HEARTBEAT_OK" {
		userText := turnUserText(msg, opts)
		if strings.TrimSpace(userText) == "" {
			userText = query
		}
		var ev *FormatRepairEvent
		text, ev = formatGuardValidateAndRepair(ctx, userText, text,
			func(gctx context.Context, system, user string) (string, error) {
				return s.Runner.Generate(gctx, acct.ID, *profile, system, user)
			})
		if ev != nil {
			s.Store.LogChat("info", acct.ID, msg.ChatID, fmt.Sprintf(
				"format guard: spec=%q violations=%q repaired=%v content_changed=%v still_violating=%v est_tokens=%d/%d err=%q",
				ev.Spec, strings.Join(ev.Violations, "; "), ev.Repaired,
				ev.ContentChanged, ev.StillViolating, ev.EstInputTokens, ev.EstOutputTokens, ev.Err))
			if s.Jobs != nil {
				s.Jobs.RecordStep(runID, int(currentIter.Load()), "format_repair", "",
					fmt.Sprintf("spec=%s violations=%s repaired=%v content_changed=%v est_tokens=%d/%d",
						ev.Spec, strings.Join(ev.Violations, "; "), ev.Repaired,
						ev.ContentChanged, ev.EstInputTokens, ev.EstOutputTokens), 0, false)
			}
			if s.OnFormatRepair != nil {
				s.OnFormatRepair(*ev)
			}
		}
	}

	jobStatus = "done"
	jobReply = text
	if promiseUnfulfilled {
		jobStatus = "incomplete"
		jobErrText = "回覆提到交給 Cursor，但 cursor_task 沒有執行"
	} else if cutoff && !cursorRan {
		jobStatus = "incomplete"
		jobErrText = "reached limit, wrapped up early (stop_reason=" + res.StopReason + ")"
	}
	if progress != nil && (cutoff || promiseUnfulfilled) {
		progress.markNotDone()
	}
	if text == "" || text == "HEARTBEAT_OK" {
		return text, nil
	}
	// Recheck before replying: if the operator took over while this job
	// ran, do not send the result.
	if !opts.suppressSend && !isUnattended(initiator) && msg.MsgID > 0 {
		sess := s.sessionByID(runID)
		triggerID := maxMsgID(opts.batch)
		if triggerID == 0 {
			triggerID = msg.MsgID
		}
		if m, ok := s.operatorTakeoverSince(acct, msg.ChatID, triggerID); ok {
			s.stopForTakeover(acct, m, opts.batch, "before_reply")
			jobStatus = "canceled"
			jobErrText = "操作者已接手，結果不送出"
			return text, nil
		} else if sess.wasTakenOver() || (ctx.Err() == context.Canceled && parentCtx.Err() == nil) {
			jobStatus = "canceled"
			jobErrText = "已中止"
			return text, nil
		}
	}
	if !opts.suppressSend && strings.HasPrefix(msg.SenderName, "subagent:") {
		// Handoff reply for a background task: if it claims the
		// Cursor result is attached or below, make sure the full
		// result really went out (no-op when already delivered).
		s.ensureCursorAttachmentForHandoff(msg, text)
	}
	if cursorDeliv != nil && cursorDeliv.sendDoc && !opts.suppressSend {
		if !s.sendCursorDocument(ctx, acct, msg.ChatID, cursorDeliv) {
			text = cursorDeliveryFallbackText(cursorDeliv)
		}
	}
	if cursorDeliv != nil {
		if fixed, changed := enforceCursorAttachmentClaim(text, cursorDeliv); changed {
			text = fixed
			if cursorDeliv.sendDoc && !cursorDeliv.docSent && !opts.suppressSend {
				// Claim says attached but the document is missing: send full text.
				text = cursorDeliveryFallbackText(cursorDeliv)
			}
		}
		text = stripCursorSendQuestion(text)
		if strings.TrimSpace(text) == "" {
			text = "Cursor 做完了，完整結果如下。"
			if cursorDeliv.docSent {
				text = "Cursor 做完了，完整結果在附件檔案裡。"
			} else if !cursorDeliv.sendDoc {
				text = cursorDeliv.full
			}
		}
	}
	if !opts.suppressSend {
		replyTo := 0
		if msg.MsgID > 0 && (msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned) {
			replyTo = msg.MsgID
		} else if msg.MsgID == 0 && msg.ReplyToID > 0 {
			// Synthetic foreground notice (single-task handoff):
			// quote the origin message the brief recorded (M5).
			replyTo = msg.ReplyToID
		}
		// Agent replies to incoming chat messages are paced like a
		// person typing; routine/scheduled posts are not.
		paced := msg.MsgID > 0 && !isUnattended(initiator)
		staleNoop := false
		if msg.MsgID > 0 && !isUnattended(initiator) && s.withholdStaleReply(acct.ID, msg.ChatID) && s.staleEditWasNoop(acct.ID, msg.ChatID) {
			ids := msgIDsOf(opts.batch)
			if len(ids) == 0 {
				ids = []int{msg.MsgID}
			}
			s.dropNoopEditedPending(acct.ID, msg.ChatID, ids)
			staleNoop = true
			s.Store.LogChat("info", acct.ID, msg.ChatID, "edit before reply did not change the text; delivering the completed reply")
		}
		if !staleNoop && msg.MsgID > 0 && !isUnattended(initiator) && s.withholdStaleReply(acct.ID, msg.ChatID) {
			s.Store.LogChat("info", acct.ID, msg.ChatID, "message edited before reply; withholding reply based on the original text")
		} else if progress != nil && progress.hasMessage() {
			sentID := progress.deliverFinal(ctx, text, paced)
			_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", text, sentID)
			if sentID != 0 {
				s.noteTurnReplied(acct.ID, msg.ChatID)
				if s.Store != nil {
					_ = s.Store.UpdateCursorAgentFinalMsgByJob(runID, sentID)
				}
			}
		} else if progress.alreadySent(text) {
			s.Store.LogChat("info", acct.ID, msg.ChatID, "final reply identical to progress line already sent; not resent")
			s.noteTurnReplied(acct.ID, msg.ChatID)
		} else {
			sentID := s.sendBubblesPaced(ctx, acct.ID, msg.ChatID, text, replyTo, paced)
			_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", text, sentID)
			if sentID != 0 {
				s.noteTurnReplied(acct.ID, msg.ChatID)
			}
		}
	}
	s.maybeCompact(ctx, acct, msg.ChatID)
	// Q5 B: Sleep-time background consolidation replaces per-turn learnFromRun.
	if !opts.skipLearning {
		s.recordSleepTimeTurn(acct, msg.ChatID, msg.ChatType)
	}
	return text, nil
}

func estimateContext(instruction string, history []*agent.Message) int {
	total := EstimateTokens(instruction)
	for _, m := range history {
		if m == nil {
			continue
		}
		total += EstimateTokens(m.Content)
		for _, part := range m.UserInputMultiContent {
			if part.Text != "" {
				total += EstimateTokens(part.Text)
			}
			if part.Image != nil {
				total += 1000 // approximate vision token cost; never count raw base64 chars
			}
		}
	}
	return total
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

func (s *Service) resolveReplyContext(ctx context.Context, accountID string, chatID int64, replyToID int, replyQuote string, allowLive bool) string {
	if replyToID <= 0 && strings.TrimSpace(replyQuote) == "" {
		return ""
	}
	var sender, text string
	if replyToID > 0 && s.Memory != nil {
		if ref, err := s.Memory.FindByTGMsgID(accountID, chatID, replyToID); err == nil && ref != nil {
			sender = ref.Sender
			text = ref.Content
		}
	}
	if text == "" && replyToID > 0 && allowLive && s.BridgeFor != nil {
		if b, ok := s.BridgeFor(accountID); ok {
			if hist, err := b.History(ctx, chatID, 50); err == nil {
				for _, hm := range hist {
					if hm.MsgID == replyToID {
						sender = hm.SenderName
						text = hm.Text
						break
					}
				}
			}
		}
	}
	if strings.TrimSpace(replyQuote) != "" {
		text = replyQuote
	}
	if sender == "" {
		sender = "someone"
	}
	if text == "" {
		return fmt.Sprintf("[Replying to message #%d]", replyToID)
	}
	return fmt.Sprintf("[Replying to %s: %q]", sender, truncateRunes(text, 240))
}

func loadImageBase64(path string) (string, bool) {
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= 0 || fi.Size() > 10*1024*1024 {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(raw), true
}

// buildHistory assembles summary + long-term memory context data +
// recent messages after the summary point. Memories are context data
// in history, never part of the instruction.
func (s *Service) buildHistory(acct *Account, msg core.IncomingMessage) []*agent.Message {
	return s.buildHistoryCtx(context.Background(), acct, msg)
}

// batchHasOperator reports whether any message in the batch was sent by the operator.
func batchHasOperator(msgs []core.IncomingMessage) bool {
	for _, m := range msgs {
		if m.IsOperator {
			return true
		}
	}
	return false
}

func (s *Service) buildHistoryCtx(ctx context.Context, acct *Account, msg core.IncomingMessage) []*agent.Message {
	return s.buildHistoryBatch(ctx, acct, msg, nil)
}

func (s *Service) buildHistoryBatch(ctx context.Context, acct *Account, msg core.IncomingMessage, batch []core.IncomingMessage, subagentRunID ...string) []*agent.Message {
	var out []*agent.Message
	// G5 dynamic injection: classify this turn once; the same plan
	// governs the current-rules format section, the recite format
	// values and retrieved format memories, so no path re-injects
	// what another path omitted.
	plan := classifyTask(turnQueryText(msg, batch))
	dynEvent := DynamicInjectionEvent{
		Kind: string(plan.kind), InjectFormat: plan.injectFormat, Reason: plan.reason,
		PerTaskContract: detectFormatSpec(turnQueryText(msg, batch)).active(),
	}
	// Superseded statement spans still sitting in history/summary are
	// physically elided at assembly (G4; DB originals untouched).
	elider := s.newHistoryElider(acct.ID, msg.ChatID, msg.ChatType, "history")
	sum, upTo := s.Memory.GetSummary(acct.ID, msg.ChatID)
	if sum != "" {
		out = append(out, agent.UserMessage("[先前對話摘要，僅供參考]\n"+elider.elide(sum)))
	}
	if mems := s.prefixMemories(acct, msg.ChatID, msg.ChatType); len(mems) > 0 {
		for _, m := range mems {
			if classifyRule(m).format {
				dynEvent.FormatRules++
			}
		}
		block, omittedRules, omittedRunes := memoryContextMessagePlan(mems, plan)
		dynEvent.OmittedRules = omittedRules
		dynEvent.OmittedRunes = omittedRunes
		out = append(out, agent.UserMessage(block))
	}
	// Every message after the summary point, not a sliding "latest 40":
	// between compressions the summary point is fixed, so the prefix
	// [summary, memories, messages after summary] is identical across
	// turns and new messages only append (prompt-cache friendly).
	entries, _ := s.Memory.After(acct.ID, msg.ChatID, upTo)
	// Only inline base64 images for the last 3 media-bearing messages to keep context compact.
	mediaIndices := map[int]bool{}
	mediaFound := 0
	for i := len(entries) - 1; i >= 0 && mediaFound < 3; i-- {
		if entries[i].ID > upTo && entries[i].MediaPath != "" {
			mediaIndices[i] = true
			mediaFound++
		}
	}
	for i, e := range entries {
		if e.ID <= upTo {
			continue // already covered by the summary
		}
		if e.Role == "assistant" {
			out = append(out, agent.AssistantMessage(elider.elide(e.Content)))
			continue
		}
		name := s.speakerName(acct.ID, e.SenderID, e.Sender)
		var prefix strings.Builder
		// Reply context is rendered the same way whether or not the
		// message is the current turn, so a message's rendered form does
		// not change once it becomes history (prompt-cache stability).
		// Turn-specific markers ([Mentioned you]) go into the volatile
		// tail block below instead of the message itself.
		if rc := s.resolveReplyContext(ctx, acct.ID, msg.ChatID, e.ReplyToID, e.ReplyQuote, true); rc != "" {
			prefix.WriteString(rc + " ")
		}
		body := elider.elide(fmt.Sprintf("%s[%s] %s", prefix.String(), name, e.Content))
		if e.MediaPath != "" {
			body += fmt.Sprintf(" [附帶圖片: %s]", e.MediaPath)
			if mediaIndices[i] {
				if b64, ok := loadImageBase64(e.MediaPath); ok {
					mime := e.MediaMIME
					if mime == "" {
						mime = "image/jpeg"
					}
					out = append(out, agent.UserImageMessage(body, b64, mime))
					continue
				}
			}
		}
		out = append(out, agent.UserMessage(body))
	}
	if len(out) == 0 {
		out = append(out, agent.UserMessage(msg.Text))
	}
	// Volatile tail: the [發話者身分記憶] block (changes with who speaks)
	// and current-turn mention markers are appended AFTER all history,
	// so the prefix [system, summary, memories, history incl. the
	// previous turns] stays byte-identical across turns and providers'
	// automatic prefix caches keep hitting.
	tail, reciteOmitted := s.turnTailContextPlan(ctx, acct, msg, batch, plan, subagentRunID...)
	dynEvent.ReciteOmitted = reciteOmitted
	// Retrieval mode: Top-K relevant memories go into the volatile tail,
	// AFTER all history (and after an override prompt such as a routine
	// task, see runAgent), so the stable prefix is unchanged by retrieval.
	if rb := s.retrievedMemoryBlockPlan(ctx, acct, msg.ChatID, msg.ChatType, turnQueryText(msg, batch), plan); rb != "" {
		if tail != "" {
			tail += "\n"
		}
		tail += rb
	}
	if tail != "" {
		out = append(out, agent.UserMessage(tail))
	}
	if s.OnDynamicInjection != nil {
		s.OnDynamicInjection(dynEvent)
	}
	return out
}

// turnTailContext renders the per-turn volatile context: mention markers
// for the current batch followed by the speaker identity block.
func (s *Service) turnTailContext(acct *Account, msg core.IncomingMessage, batch []core.IncomingMessage, subagentRunID ...string) string {
	tail, _ := s.turnTailContextPlan(context.Background(), acct, msg, batch,
		classifyTask(turnQueryText(msg, batch)), subagentRunID...)
	return tail
}

func (s *Service) turnTailContextPlan(ctx context.Context, acct *Account, msg core.IncomingMessage, batch []core.IncomingMessage, plan injectionPlan, subagentRunID ...string) (string, int) {
	var parts []string
	cur := batch
	if len(cur) == 0 {
		cur = []core.IncomingMessage{msg}
	}
	for _, m := range cur {
		who := m.SenderName
		if who == "" {
			who = "user"
		}
		if m.Mentioned {
			parts = append(parts, fmt.Sprintf("[Mentioned you] %s 這則訊息有 @ 你", who))
		} else if m.Mentions != "" {
			parts = append(parts, fmt.Sprintf("[Mentions: %s] %s 這則訊息有提及", m.Mentions, who))
		}
	}
	if pc := s.personContextBatch(acct, msg, batch); pc != "" {
		parts = append(parts, pc)
	}
	// Mutable Letta core memory blocks (including persona, working_notes, shared blocks)
	// live in the volatile tail so edits never invalidate the cached prompt prefix.
	if _, mutable := s.lettaBlocksSplit(acct, msg.ChatID, subagentRunID...); len(mutable) > 0 {
		// G6: without memory-edit tools the block XML affordances
		// (description/metadata/line numbers) are dead weight;
		// render label+value only. Nil availability (legacy
		// callers) keeps the full Letta rendering.
		xml := letta.CompileBlocks(mutable, true)
		if avail := toolAvailabilityFrom(ctx); avail != nil && !avail.has(memoryEditTools...) {
			xml = letta.CompileBlocksPlain(mutable)
		}
		if xml != "" {
			parts = append(parts, xml)
		}
	}
	if focus := s.groupTurnFocus(msg, batch); focus != "" {
		parts = append(parts, focus)
	}
	// Internal recite (G4) goes last, tight against generation:
	// live values + this turn's format contract + pinned digest.
	// It replaces the former current-value reminder (no duplication).
	// Under a G5 omission plan its format values are omitted too.
	recite, reciteOmitted := s.reciteBlockPlan(acct, msg, batch, plan)
	if recite != "" {
		parts = append(parts, recite)
	}
	return strings.Join(parts, "\n"), reciteOmitted
}

// History compression thresholds (same for groups and private chats).
// When the messages after the summary point reach historyCompressAt,
// the older ones are folded into the stored summary and the newest
// historyKeepVerbatim stay verbatim. Afterwards new messages only
// append until the next compression, so the prompt prefix is stable.
const (
	historyCompressAt   = 40
	historyKeepVerbatim = 10
)

// maybeCompact implements Letta sliding-window compaction + self-summarizer (Q4 B).
// It evicts older messages once either message count or estimated token usage
// crosses the model threshold, rolling them into the persisted chat summary.
func (s *Service) maybeCompact(ctx context.Context, acct *Account, chatID int64) {
	prev, upTo := s.Memory.GetSummary(acct.ID, chatID)
	old, err := s.Memory.After(acct.ID, chatID, upTo)
	if err != nil || len(old) <= historyKeepVerbatim {
		return
	}
	th := s.contextThreshold(acct)
	estTokens := letta.EstimateTokens(prev)
	sliding := make([]letta.SlidingMsg, len(old))
	for i, e := range old {
		tok := letta.EstimateTokens(e.Content) + 4
		estTokens += tok
		sliding[i] = letta.SlidingMsg{Role: e.Role, Tokens: tok}
	}
	// Trigger when either unified token budget reaches compaction threshold or raw message count >= historyCompressAt.
	if estTokens < th.CompactionTokens() && len(old) < historyCompressAt {
		return
	}
	start, end := letta.SelectEvictionCutoff(sliding, th.KeepFraction, historyKeepVerbatim)
	if end <= start || end > len(old) {
		return
	}
	toSummarize := old[start:end]
	chatType := defaultChatScope("", chatID)
	// Pre-eviction memory-pressure save pass: give sleep-time consolidation a
	// chance to persist important facts before these messages are evicted.
	s.preEvictionMemorySave(ctx, acct, chatID, chatType, toSummarize)

	elider := s.newHistoryElider(acct.ID, chatID, chatType, "compaction")
	var transcript strings.Builder
	for _, e := range toSummarize {
		fmt.Fprintf(&transcript, "%s: %s\n", e.Sender, elider.elide(e.Content))
	}
	payload := letta.FormatSelfSummaryInput(prev, transcript.String())
	out, err := s.generateUtility(ctx, acct, letta.SelfSummarizerSystemPrompt, payload)
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}
	_ = s.Memory.SetSummary(acct.ID, chatID, toSummarize[len(toSummarize)-1].ID, strings.TrimSpace(out))
}

// compactWithSelfSummarizer replaces the legacy emergency compact() path using
// Letta's self-summarizer prompt plus a pre-eviction memory-save pass.
func (s *Service) compactWithSelfSummarizer(ctx context.Context, acct *Account, chatID int64, chatType string, keepRecent, minOld int) {
	prev, upTo := s.Memory.GetSummary(acct.ID, chatID)
	old, err := s.Memory.After(acct.ID, chatID, upTo)
	if err != nil {
		return
	}
	if len(old) < minOld || len(old) <= keepRecent {
		return
	}
	toSummarize := old[:len(old)-keepRecent]
	s.preEvictionMemorySave(ctx, acct, chatID, chatType, toSummarize)
	elider := s.newHistoryElider(acct.ID, chatID, chatType, "compaction")
	var transcript strings.Builder
	for _, e := range toSummarize {
		fmt.Fprintf(&transcript, "%s: %s\n", e.Sender, elider.elide(e.Content))
	}
	payload := letta.FormatSelfSummaryInput(prev, transcript.String())
	out, err := s.generateUtility(ctx, acct, letta.SelfSummarizerSystemPrompt, payload)
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}
	_ = s.Memory.SetSummary(acct.ID, chatID, toSummarize[len(toSummarize)-1].ID, strings.TrimSpace(out))
}

// sendBubbles splits text into natural consecutive short messages and
// returns the Telegram message ID of the first sent bubble (0 on error).
// Raw technical error lines are stripped and logged, never sent.
func (s *Service) sendBubbles(ctx context.Context, accountID string, chatID int64, text string, replyTo int) int {
	return s.sendBubblesPaced(ctx, accountID, chatID, text, replyTo, false)
}

// sendBubblesPaced sends bubbles with human-like typing. When paced is
// true (agent replies to chat messages) a typing indicator precedes the
// first bubble for a realistic duration; otherwise only later bubbles
// get a short typing pause.
func (s *Service) sendBubblesPaced(ctx context.Context, accountID string, chatID int64, text string, replyTo int, paced bool) int {
	if s.BridgeFor == nil {
		return 0
	}
	b, ok := s.BridgeFor(accountID)
	text = core.SanitizeOutgoingText(text)
	if !ok || text == "" {
		return 0
	}
	if clean, removed := stripInternalErrors(text); len(removed) > 0 {
		s.Store.LogChat("error", accountID, chatID,
			"suppressed internal error text from chat output: "+strings.Join(removed, " | "))
		text = clean
		if text == "" {
			return 0
		}
	}
	p := s.pacing()
	firstID := 0
	bubbles := SplitBubbles(text)
	for i, bubble := range bubbles {
		sendTyping := func() { _ = b.SendTyping(ctx, chatID) }
		switch {
		case i == 0 && paced:
			// The refresher already showed typing while thinking: stop it
			// right before sending and skip the extra pre-send typing wait.
			if stopTypingBeforeDelivery(ctx) {
				if ctx.Err() != nil {
					return firstID
				}
			} else if !typingFor(ctx, sendTyping, typingDuration(p, len([]rune(text)))) {
				return firstID
			}
		case i > 0:
			if !typingFor(ctx, sendTyping, jitter(p.BubbleMin, p.BubbleMax)) {
				return firstID
			}
		}
		rt := 0
		if i == 0 {
			rt = replyTo
		}
		sentID, err := b.SendText(ctx, chatID, bubble, rt)
		if err != nil {
			s.Store.LogChat("error", accountID, chatID, "send bubble: "+err.Error())
			return firstID
		}
		if i == 0 {
			firstID = sentID
		}
	}
	return firstID
}

// NotifyOperator sends to the operator private chat.
func (s *Service) NotifyOperator(ctx context.Context, accountID, text string) error {
	acct, err := s.LoadAccount(accountID)
	if err != nil {
		return err
	}
	if acct.OperatorUserID == 0 {
		return fmt.Errorf("operator_user_id not set")
	}
	s.sendBubbles(ctx, accountID, acct.OperatorUserID, text, 0)
	return nil
}

// RequestApproval records a pending approval (bound to the calling
// run tc: account/chat/sender/task) and notifies the operator
// with the tiered-approval card. If a chat/always grant already covers
// kind+pattern, it auto-approves instead: sudo executes immediately
// (audit-first, grant hit audited, output returned to the model via the
// error channel so it does not re-run; identical re-runs within 90s are
// deduped), other kinds get an already-approved approval row.
func (s *Service) RequestApproval(ctx context.Context, tc core.ToolContext, kind, payload string) (string, error) {
	// Origin binding comes from the calling run's ToolContext
	// (audit H3): with parallel chats/tasks there is no single
	// "active chat" to infer from, and inferring one could bind a
	// chat-scoped grant to — or auto-approve under — the wrong chat.
	accountID, chatID := tc.AccountID, tc.ChatID
	meta := approvalMeta{AccountID: accountID, ChatID: chatID,
		Initiator: tc.Initiator, SenderID: tc.SenderID, TaskID: tc.TaskID}
	pattern := PatternFor(kind, payload)
	if s.CheckGrant(accountID, chatID, kind, pattern) {
		s.GrantHitAudit(accountID, "operator", kind, pattern, "auto-approved: "+payload, tc.TaskID)
		if kind == "sudo" {
			key := accountID + "|" + payload
			s.grantMu.Lock()
			if s.grantExec == nil {
				s.grantExec = map[string]grantExecRec{}
			}
			if rec, ok := s.grantExec[key]; ok && time.Since(rec.at) < 90*time.Second {
				s.grantMu.Unlock()
				return "", fmt.Errorf("grant 已自動核准並執行（勿重跑），輸出：\n%s", rec.output)
			}
			s.grantMu.Unlock()
			auditID := s.Store.AuditIntentTask(accountID, "operator", "sudo_grant_exec", payload, tc.TaskID)
			out, runErr := runApprovedSudo(ctx, payload)
			errText := ""
			if runErr != nil {
				out += "\nerror: " + runErr.Error()
				errText = runErr.Error()
			}
			s.Store.AuditFinish(auditID, out, errText)
			s.grantMu.Lock()
			s.grantExec[key] = grantExecRec{output: out, at: time.Now()}
			s.grantMu.Unlock()
			_ = s.NotifyOperator(ctx, accountID,
				fmt.Sprintf("grant 命中自動執行 sudo（pattern=%s）：%s", pattern, payload))
			return "", fmt.Errorf("grant 已自動核准並執行（勿重跑），輸出：\n%s", out)
		}
		id := secrets.NewID()
		_, err := s.Store.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at) VALUES(?,?,?,'approved',?)`,
			id, kind, payload, store.Now())
		if err != nil {
			return "", err
		}
		meta.Initiator = "grant"
		s.SetApprovalMetaFull(id, meta)
		return id, nil
	}
	id := secrets.NewID()
	_, err := s.Store.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at) VALUES(?,?,?,'pending',?)`,
		id, kind, payload, store.Now())
	if err != nil {
		return "", err
	}
	s.SetApprovalMetaFull(id, meta)
	auditInit := tc.Initiator
	if tc.Foreground || auditInit == "" {
		auditInit = "dispatch"
	}
	s.Store.AuditTask(accountID, auditInit, "approval_requested",
		fmt.Sprintf("kind=%s pattern=%s id=%s chat=%d", kind, pattern, id, chatID), "", "", tc.TaskID)
	_ = s.NotifyOperator(ctx, accountID, confirmationCard(kind, id, payload))
	return id, nil
}

const timeoutFallbackNotice = "這題處理太久逾時了，我先停下來。你可以稍後再問一次，或把問題拆小一點、補充關鍵線索讓我重查。"

const failureFallbackNotice = "這次處理失敗了，模型服務暫時沒有正常回應。請稍後再問我一次。"

// partialFindingsFromJob collects the latest useful intermediate findings
// (completed plan step results or assistant progress text) recorded for a
// job, so a timeout notice can include what was already found.
func (s *Service) partialFindingsFromJob(runID string) string {
	if s.Jobs == nil || runID == "" {
		return ""
	}
	_, steps, err := s.Jobs.GetJob(runID)
	if err != nil {
		return ""
	}
	var planResults []string
	lastAssistant := ""
	for _, st := range steps {
		switch st.Kind {
		case "plan_step_end":
			if i := strings.Index(st.Summary, "\nresult:\n"); i >= 0 {
				if r := strings.TrimSpace(st.Summary[i+len("\nresult:\n"):]); r != "" {
					planResults = append(planResults, r)
				}
			}
		case "assistant_text":
			if t := strings.TrimSpace(st.Summary); t != "" {
				lastAssistant = t
			}
		}
	}
	var out string
	if len(planResults) > 0 {
		if len(planResults) > 3 {
			planResults = planResults[len(planResults)-3:]
		}
		out = strings.Join(planResults, "\n\n")
	} else {
		out = lastAssistant
	}
	out = strings.TrimSpace(out)
	if r := []rune(out); len(r) > 1200 {
		out = string(r[:1200]) + "…"
	}
	return out
}

// sendTimeoutFallback sends a short, polite notice when an interactive turn
// hits the hard timeout before producing a final reply, so the chat is not
// left completely silent. When intermediate findings were recorded they are
// included. Uses a fresh context because turnCtx has expired.
func (s *Service) sendTimeoutFallback(turnCtx context.Context, acct *Account, msg core.IncomingMessage, progress *progressForwarder, runID string) {
	stopTypingBeforeDelivery(turnCtx)
	notice := timeoutFallbackNotice
	if found := s.partialFindingsFromJob(runID); found != "" {
		notice = "這題處理太久逾時了，我先停下來。目前已經查到的部分：\n" + found + "\n\n要我接著查的話，再跟我說一聲就可以。"
	}
	fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var sentID int
	if progress != nil && progress.hasMessage() {
		sentID = progress.deliverFailure(fctx, notice, true)
	} else {
		replyTo := 0
		if msg.MsgID > 0 && (msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned) {
			replyTo = msg.MsgID
		} else if msg.MsgID == 0 && msg.ReplyToID > 0 {
			// Synthetic foreground notice (single-task handoff):
			// quote the origin message the brief recorded (M5).
			replyTo = msg.ReplyToID
		}
		sentID = s.sendBubblesPaced(fctx, acct.ID, msg.ChatID, notice, replyTo, false)
	}
	if s.Memory != nil {
		_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", notice, sentID)
	}
	if sentID != 0 {
		s.noteTurnReplied(acct.ID, msg.ChatID)
	}
}

// sendFailureFallback tells an interactive chat that a turn failed with a
// non-timeout error, instead of staying silent.
func (s *Service) sendFailureFallback(acct *Account, msg core.IncomingMessage, progress *progressForwarder) {
	fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var sentID int
	if progress != nil && progress.hasMessage() {
		sentID = progress.deliverFailure(fctx, failureFallbackNotice, false)
	} else {
		replyTo := 0
		if msg.MsgID > 0 && (msg.ChatType != "private" || msg.ReplyToID > 0 || msg.Mentioned) {
			replyTo = msg.MsgID
		} else if msg.MsgID == 0 && msg.ReplyToID > 0 {
			// Synthetic foreground notice (single-task handoff):
			// quote the origin message the brief recorded (M5).
			replyTo = msg.ReplyToID
		}
		sentID = s.sendBubblesPaced(fctx, acct.ID, msg.ChatID, failureFallbackNotice, replyTo, false)
	}
	if s.Memory != nil {
		_ = s.Memory.Record(acct.ID, msg.ChatID, msg.ChatType, 0, acct.Name, "assistant", failureFallbackNotice, sentID)
	}
	if sentID != 0 {
		s.noteTurnReplied(acct.ID, msg.ChatID)
	}
}
