package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/letta"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// --- Approval grants (tiered approval: once | chat | always) ---
//
// approve <id>          -> once (default): only this item.
// approve <id> chat     -> grant scope=chat, chat_id=originating chat:
//                          same pattern auto-approved in that chat.
// approve <id> always   -> grant scope=account: same pattern
//                          auto-approved for this account everywhere.
// Patterns are normalized per kind (see SudoPattern/PaymentPattern/
// MemoryPattern). Payment grants never bypass wallet limits: the
// wallet re-checks single/daily limits at approval time.

// SudoPattern normalizes a sudo command to program+subcommand prefix,
// e.g. "sudo systemctl restart nginx" -> "sudo:systemctl restart".
func SudoPattern(cmd string) string {
	fields := strings.Fields(strings.TrimSpace(cmd))
	for len(fields) > 0 && (fields[0] == "sudo" || strings.HasPrefix(fields[0], "-")) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return "sudo:"
	}
	prog := fields[0]
	if i := strings.LastIndex(prog, "/"); i >= 0 {
		prog = prog[i+1:]
	}
	// Only known multi-subcommand tools contribute a subcommand to the
	// prefix; for everything else the second token is an argument
	// (e.g. "echo hello"), not part of the pattern.
	if len(fields) > 1 && subcommandProgs[prog] && !strings.HasPrefix(fields[1], "-") {
		return "sudo:" + prog + " " + fields[1]
	}
	return "sudo:" + prog
}

var subcommandProgs = map[string]bool{
	"systemctl": true, "service": true, "apt": true, "apt-get": true,
	"dnf": true, "yum": true, "pacman": true, "docker": true,
	"kubectl": true, "git": true, "npm": true, "pip": true, "pip3": true,
	"brew": true, "snap": true, "ufw": true, "iptables": true,
}

// PaymentPattern is asset + recipient (amount intentionally excluded;
// wallet limits still bound every auto-approved payment).
func PaymentPattern(asset, toAddress string) string {
	return "payment:" + strings.ToUpper(strings.TrimSpace(asset)) + ":" +
		strings.ToLower(strings.TrimSpace(toAddress))
}

// MemoryPattern is the memory scope.
func MemoryPattern(scope string) string {
	if scope == "" {
		scope = "global"
	}
	return "memory:scope=" + scope
}

// PatternFor derives the grant pattern for a generic approval kind+payload.
func PatternFor(kind, payload string) string {
	switch kind {
	case "sudo":
		return SudoPattern(payload)
	case "memory":
		return MemoryPattern(payload)
	case "taint":
		// Payload is "pattern :: summary"; the pattern already
		// carries the recipient scope (taint.go).
		if pattern, _, ok := strings.Cut(payload, " :: "); ok {
			return strings.TrimSpace(pattern)
		}
		return strings.TrimSpace(payload)
	default:
		p := strings.Join(strings.Fields(payload), " ")
		if len([]rune(p)) > 80 {
			p = string([]rune(p)[:80])
		}
		return kind + ":" + p
	}
}

// Taint grant lifetimes (audit M18, design §9 scoped grant 期限):
// a chat-scoped taint grant lasts 30 days, an account-scoped
// ("always") one 90 days, then the operator re-approves. Other
// tiered-approval kinds (sudo/payment/memory) keep no expiry: the
// operator explicitly chose chat/always for those and payment stays
// bounded by wallet limits on every auto-approval.
const (
	taintGrantChatTTL    = 30 * 24 * time.Hour
	taintGrantAccountTTL = 90 * 24 * time.Hour
)

func grantExpiry(scope, kind string) string {
	if kind != "taint" {
		return ""
	}
	ttl := taintGrantChatTTL
	if scope == "account" {
		ttl = taintGrantAccountTTL
	}
	return time.Now().UTC().Add(ttl).Format(time.RFC3339)
}

// CreateGrant records a chat/always grant (idempotent per tuple).
// Re-approving an expired grant refreshes its expiry instead of
// leaving the dead row in place.
func (s *Service) CreateGrant(accountID, scope string, chatID int64, kind, pattern string) error {
	if scope != "chat" && scope != "account" {
		return fmt.Errorf("invalid grant scope %q", scope)
	}
	expires := grantExpiry(scope, kind)
	var id, existingExpiry string
	err := s.Store.DB().QueryRow(`SELECT id, COALESCE(expires_at,'') FROM approval_grants
		WHERE account_id=? AND scope=? AND chat_id=? AND kind=? AND pattern=?`,
		accountID, scope, chatID, kind, pattern).Scan(&id, &existingExpiry)
	if err == nil && id != "" {
		if existingExpiry == "" || existingExpiry > store.Now() {
			return nil // live grant already covers this tuple
		}
		_, err = s.Store.DB().Exec(`UPDATE approval_grants SET expires_at=?, created_at=? WHERE id=?`,
			expires, store.Now(), id)
		return err
	}
	_, err = s.Store.DB().Exec(`INSERT INTO approval_grants(id,account_id,kind,scope,chat_id,pattern,created_at,expires_at)
		VALUES(?,?,?,?,?,?,?,?)`, secrets.NewID(), accountID, kind, scope, chatID, pattern, store.Now(), expires)
	return err
}

// CheckGrant reports whether a chat- or account-scoped grant covers
// kind+pattern for this account/chat.
func (s *Service) CheckGrant(accountID string, chatID int64, kind, pattern string) bool {
	var n int
	err := s.Store.DB().QueryRow(`SELECT COUNT(*) FROM approval_grants
		WHERE account_id=? AND kind=? AND pattern=?
		AND (scope='account' OR (scope='chat' AND chat_id=?))
		AND (COALESCE(expires_at,'')='' OR expires_at>?)`,
		accountID, kind, pattern, chatID, store.Now()).Scan(&n)
	return err == nil && n > 0
}

// GrantHitAudit records an auto-approval via grant in audit_logs,
// stamped with the owning dispatch task when there is one.
func (s *Service) GrantHitAudit(accountID, initiator, kind, pattern, detail, taskID string) {
	s.Store.AuditTask(accountID, initiator, "approval_grant_hit",
		fmt.Sprintf("kind=%s pattern=%s", kind, pattern), detail, "", taskID)
}

// --- Taint-lite one-time approvals (Phase 3) ---
//
// approve <id> (once) for a taint approval mints a short-lived
// token keyed by account+chat+task+pattern; the retried external
// send consumes it. Binding to the originating chat (and task, for
// background approvals) means a one-time approval cannot be spent
// by a different chat or task that happens to send to the same
// recipient (audit M18). chat/always additionally create a scoped
// grant via maybeGrant, so the token is just the immediate-retry
// bridge. Tokens minted before this binding existed use the old
// key shape and simply expire unused (30-minute TTL).

const taintOnceTTL = 30 * time.Minute

func taintOnceKey(accountID string, chatID int64, taskID, pattern string) string {
	return fmt.Sprintf("taint_once:%s:%d:%s:%s", accountID, chatID, taskID, pattern)
}

// MintTaintOnce records a one-time taint approval token bound to
// the chat/task the approval originated from.
func (s *Service) MintTaintOnce(accountID string, chatID int64, taskID, pattern string) {
	if s.Store == nil {
		return
	}
	_ = s.Store.SetSetting(taintOnceKey(accountID, chatID, taskID, pattern),
		fmt.Sprintf("%d", time.Now().Add(taintOnceTTL).Unix()))
}

// ConsumeTaintOnce reports (and clears) a live one-time token for
// exactly this account+chat+task+pattern.
func (s *Service) ConsumeTaintOnce(accountID string, chatID int64, taskID, pattern string) bool {
	if s.Store == nil {
		return false
	}
	key := taintOnceKey(accountID, chatID, taskID, pattern)
	raw := strings.TrimSpace(s.Store.GetSetting(key))
	if raw == "" {
		return false
	}
	var exp int64
	if _, err := fmt.Sscanf(raw, "%d", &exp); err != nil || time.Now().Unix() > exp {
		_ = s.Store.SetSetting(key, "")
		return false
	}
	_ = s.Store.SetSetting(key, "")
	return true
}

// approvalMeta remembers where an approval originated (approvals table
// has no account/chat columns). Stored in settings keyed by approval id.
// ApprovalMeta is the exported alias so cmd wiring can record
// origin metadata captured from a tool call.
type ApprovalMeta = approvalMeta

type approvalMeta struct {
	AccountID string `json:"account_id"`
	ChatID    int64  `json:"chat_id"`
	Initiator string `json:"initiator"`
	SenderID  int64  `json:"sender_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
}

// SetApprovalMeta records origin metadata for an approval/payment/memory id.
func (s *Service) SetApprovalMeta(id, accountID string, chatID int64, initiator string) {
	s.SetApprovalMetaFull(id, approvalMeta{AccountID: accountID, ChatID: chatID, Initiator: initiator})
}

// SetApprovalMetaFull records origin metadata including the
// originating sender and dispatch task, captured from the calling
// run's ToolContext at request time — never inferred from whichever
// run happens to be active later (audit H3).
func (s *Service) SetApprovalMetaFull(id string, m approvalMeta) {
	b, _ := json.Marshal(m)
	_ = s.Store.SetSetting("approval_meta:"+id, string(b))
}

func (s *Service) getApprovalMeta(id string) approvalMeta {
	var m approvalMeta
	_ = json.Unmarshal([]byte(s.Store.GetSetting("approval_meta:"+id)), &m)
	return m
}

// confirmationCard renders the operator approval card with tiered
// approve instructions.
func confirmationCard(kind, id, payload string) string {
	return fmt.Sprintf("待審 %s id=%s\n%s\n"+
		"核准一次：approve %s\n"+
		"本對話同類自動核准：approve %s chat\n"+
		"此帳號永遠自動核准：approve %s always\n"+
		"拒絕：deny %s", kind, id, payload, id, id, id, id)
}

// --- Daily token budget ---

func todayUTC() string { return time.Now().UTC().Format("2006-01-02") }

// UsageToday sums prompt+completion tokens for the account today (UTC,
// matching usage_logs.created_at which is stored in UTC).
func (s *Service) UsageToday(accountID string) int64 {
	var n int64
	_ = s.Store.DB().QueryRow(`SELECT COALESCE(SUM(prompt_tokens+completion_tokens),0)
		FROM usage_logs WHERE account_id=? AND substr(created_at,1,10)=?`,
		accountID, todayUTC()).Scan(&n)
	return n
}

// checkBudget pauses the run when the account's daily token budget is
// exhausted: creates (or reuses) a pending kind='budget' approval and
// notifies the operator. Approving it records today's override in
// settings, releasing the account for the rest of the day.
func (s *Service) checkBudget(ctx context.Context, acct *Account) error {
	if acct.DailyTokenBudget <= 0 {
		return nil
	}
	if s.Store.GetSetting("budget_override:"+acct.ID) == todayUTC() {
		return nil
	}
	used := s.UsageToday(acct.ID)
	if used < acct.DailyTokenBudget {
		return nil
	}
	payload := fmt.Sprintf("account=%s date=%s used=%d budget=%d",
		acct.ID, todayUTC(), used, acct.DailyTokenBudget)
	// Reuse today's pending budget approval instead of spamming.
	var existing string
	_ = s.Store.DB().QueryRow(`SELECT id FROM approvals
		WHERE kind='budget' AND status='pending' AND payload LIKE ? LIMIT 1`,
		"account="+acct.ID+" date="+todayUTC()+"%").Scan(&existing)
	if existing == "" {
		id := secrets.NewID()
		if _, err := s.Store.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
			VALUES(?,'budget',?,'pending',?)`, id, payload, store.Now()); err == nil {
			s.SetApprovalMeta(id, acct.ID, acct.OperatorUserID, "budget")
			// Budget notices stay in the admin UI (approvals + logs),
			// never in Telegram chats.
			s.Store.LogChat("error", acct.ID, 0, fmt.Sprintf(
				"每日 token 預算已用完（%d/%d），run 已暫停；待審 budget approval id=%s（後台核准後放行今日）",
				used, acct.DailyTokenBudget, id))
		}
	}
	s.Store.Log("error", fmt.Sprintf("budget exceeded account=%s used=%d budget=%d",
		acct.ID, used, acct.DailyTokenBudget))
	return fmt.Errorf("daily token budget exceeded (%d/%d); paused pending operator approval",
		used, acct.DailyTokenBudget)
}

// --- Stop-check (unattended runs must not hand work back) ---

var handbackPhrases = []string{
	"請您", "請你", "需要你", "需要您", "無法完成", "無法處理",
	"沒辦法完成", "請自行", "麻煩你", "麻煩您", "等你確認", "等您確認",
	"你來決定", "您來決定", "請提供", "需要人工",
	"please provide", "i cannot", "i can't", "unable to complete", "need you to",
}

// LooksLikeHandback is the heuristic half of the stop-check: the reply
// throws the task back at a human. (Utility-model judgment is optional
// per spec; the heuristic + no-tool-use condition is what we ship.)
func LooksLikeHandback(text string) bool {
	lower := strings.ToLower(text)
	for _, p := range handbackPhrases {
		if strings.Contains(lower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func isUnattended(initiator string) bool {
	switch initiator {
	case "routine", "proactive", "heartbeat", "goal", "event", "webhook":
		return true
	}
	return false
}

// --- Context size estimation (compaction thrash guard) ---

// EstimateTokens approximates token count as runeCount/2. This is a
// deliberate rough approximation (CJK is closer to 1 rune/token, ASCII
// closer to 4 chars/token); it only gates the thrash guard, not billing.
func EstimateTokens(s string) int { return len([]rune(s)) / 2 }

// contextTokenLimitOverride returns an explicit operator override from settings
// (0 when unset, meaning use the model's native context window).
func (s *Service) contextTokenLimitOverride() int {
	if s == nil || s.Store == nil {
		return 0
	}
	v := strings.TrimSpace(s.Store.GetSetting("context_token_limit"))
	n := 0
	_, _ = fmt.Sscanf(v, "%d", &n)
	if n <= 0 {
		return 0
	}
	return n
}

// contextThreshold is the single source of truth for context window,
// memory-pressure warning, and sliding-window compaction thresholds.
func (s *Service) contextThreshold(acct *Account) letta.ModelThreshold {
	modelName := ""
	if acct != nil && acct.ModelProfileID != "" {
		if prof, err := s.LoadProfile(acct.ModelProfileID); err == nil && prof != nil {
			modelName = prof.Model
		}
	}
	return letta.ModelThresholdFor(modelName, s.contextTokenLimitOverride())
}

func (s *Service) contextTokenLimit(acct ...*Account) int {
	var a *Account
	if len(acct) > 0 {
		a = acct[0]
	}
	return s.contextThreshold(a).ContextWindow
}
