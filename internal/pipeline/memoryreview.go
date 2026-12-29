package pipeline

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/inlinebot"
)

// Memory review notices (記憶待審) are sent to the operator DM with four
// inline buttons via the helper bot's inline mode. Button values are
// tagged so a press is recognised as a memory decision:
//
//	memreview:approve <id> [chat|always]
//	memreview:deny <id>
//
// Only the operator, pressing in their private chat, can trigger it.
const MemoryReviewButtonPrefix = "memreview:"

var memoryReviewButtonRe = regexp.MustCompile(`(?i)^memreview:(approve|deny)\s+([a-z0-9]+)(?:\s+(once|chat|always))?\s*$`)

// MemoryReviewNotice is the plain-text notice (also the fallback when
// buttons cannot be sent). Text replies keep working.
func MemoryReviewNotice(id, scope, content string) string {
	return fmt.Sprintf("記憶待審 id=%s scope=%s\n%s\n回覆 approve %s [once|chat|always] 或 deny %s",
		id, scope, content, id, id)
}

// MemorySupersedeNotice is the plain-text notice for a proposal that
// replaces an existing approved memory.
func MemorySupersedeNotice(id, scope, oldContent, content string) string {
	return fmt.Sprintf("記憶待審（取代舊記憶） id=%s scope=%s\n舊：%s\n新：%s\n核准後舊記憶會標記為已被取代。回覆 approve %s [once|chat|always] 或 deny %s",
		id, scope, oldContent, content, id, id)
}

func memoryReviewButtonText(id, scope, content string) string {
	return fmt.Sprintf("記憶待審 id=%s scope=%s\n%s\n請按下方按鈕，或直接回覆 approve %s [once|chat|always] 或 deny %s",
		id, scope, content, id, id)
}

func memorySupersedeButtonText(id, scope, oldContent, content string) string {
	return fmt.Sprintf("記憶待審（取代舊記憶） id=%s scope=%s\n舊：%s\n新：%s\n核准後舊記憶會標記為已被取代。請按下方按鈕，或直接回覆 approve %s 或 deny %s",
		id, scope, oldContent, content, id, id)
}

// supersedeTarget returns the old memory content when id is a pending
// supersede proposal whose target still exists.
func (s *Service) supersedeTarget(id string) (string, bool) {
	if s.Memory == nil {
		return "", false
	}
	lt, err := s.Memory.GetFull(id)
	if err != nil || lt.ReplacesID == "" {
		return "", false
	}
	old, err := s.Memory.GetFull(lt.ReplacesID)
	if err != nil {
		return "（舊記憶已不存在）", true
	}
	return old.Content, true
}

func memoryReviewButtons(id string) [][]inlinebot.Button {
	return [][]inlinebot.Button{
		{
			{Label: "核准一次", Value: MemoryReviewButtonPrefix + "approve " + id},
			{Label: "拒絕", Value: MemoryReviewButtonPrefix + "deny " + id},
		},
		{
			{Label: "本對話自動核准", Value: MemoryReviewButtonPrefix + "approve " + id + " chat"},
			{Label: "永遠自動核准", Value: MemoryReviewButtonPrefix + "approve " + id + " always"},
		},
	}
}

// helperInline is the subset of the helper bot service needed to post
// inline-mode button messages.
type helperInline interface {
	Configured() bool
	EnsureUsername(ctx context.Context) (string, error)
	PrepareInline(accountID string, chatID int64, text string, rows [][]inlinebot.Button) (string, error)
	CancelInline(token string)
}

// NotifyMemoryReview sends the 記憶待審 notice to the operator DM with
// the four decision buttons. If the helper bot is not configured or the
// inline send fails, it falls back to the plain-text notice.
func (s *Service) NotifyMemoryReview(ctx context.Context, accountID, id, scope, content string) error {
	if chatID, err := s.operatorChatID(accountID); err == nil {
		if s.sendMemoryReviewButtons(ctx, accountID, chatID, id, scope, content) {
			return nil
		}
	}
	if old, ok := s.supersedeTarget(id); ok {
		return s.NotifyOperator(ctx, accountID, MemorySupersedeNotice(id, scope, old, content))
	}
	return s.NotifyOperator(ctx, accountID, MemoryReviewNotice(id, scope, content))
}

func (s *Service) sendMemoryReviewButtons(ctx context.Context, accountID string, chatID int64, id, scope, content string) bool {
	var ib helperInline
	if s.ToolsDeps != nil {
		if d := s.ToolsDeps(accountID); d != nil && d.InlineButtons != nil {
			ib, _ = d.InlineButtons.(helperInline)
		}
	}
	if ib == nil || !ib.Configured() || s.BridgeFor == nil {
		return false
	}
	b, ok := s.BridgeFor(accountID)
	if !ok || b == nil {
		return false
	}
	sender, ok := b.(inlineMsgSender)
	if !ok {
		return false
	}
	botUser, err := ib.EnsureUsername(ctx)
	if err != nil || botUser == "" {
		s.Store.LogChat("warn", accountID, chatID, "memory review buttons: helper bot username unavailable, sending plain notice")
		return false
	}
	text := memoryReviewButtonText(id, scope, content)
	buttons := memoryReviewButtons(id)
	if old, ok := s.supersedeTarget(id); ok {
		text = memorySupersedeButtonText(id, scope, old, content)
		// Supersede proposals never create auto-approve grants.
		buttons = [][]inlinebot.Button{{
			{Label: "核准取代", Value: MemoryReviewButtonPrefix + "approve " + id},
			{Label: "拒絕", Value: MemoryReviewButtonPrefix + "deny " + id},
		}}
	}
	qtoken, err := ib.PrepareInline(accountID, chatID, text, buttons)
	if err != nil {
		s.Store.LogChat("warn", accountID, chatID, "memory review buttons failed, sending plain notice: "+err.Error())
		return false
	}
	if _, err := sender.SendInlineBotMsg(ctx, chatID, botUser, qtoken, 0); err != nil {
		ib.CancelInline(qtoken)
		s.Store.LogChat("warn", accountID, chatID, "memory review buttons failed, sending plain notice: "+err.Error())
		return false
	}
	return true
}

// memoryReviewButtonCommand extracts the operator command carried by a
// memory review button press ("[按鈕選擇] memreview:approve <id> ...").
func memoryReviewButtonCommand(msg core.IncomingMessage) (string, bool) {
	if !msg.IsButtonCallback || !strings.HasPrefix(msg.Text, "[按鈕選擇]") {
		return "", false
	}
	v := strings.TrimSpace(strings.TrimPrefix(msg.Text, "[按鈕選擇]"))
	if !memoryReviewButtonRe.MatchString(v) {
		return "", false
	}
	return strings.TrimPrefix(v, MemoryReviewButtonPrefix), true
}

// handleMemoryReviewButton runs a memory review button press as the
// equivalent typed operator command. Returns true when the press was a
// memory review button (consumed), including presses that are ignored
// because they did not come from the operator in the operator DM.
func (s *Service) handleMemoryReviewButton(msg core.IncomingMessage) bool {
	cmd, ok := memoryReviewButtonCommand(msg)
	if !ok {
		return false
	}
	if !msg.IsOperator || msg.ChatType != "private" {
		s.Store.LogChat("warn", msg.AccountID, msg.ChatID,
			fmt.Sprintf("memory review button ignored: pressed by non-operator sender=%d chat_type=%s", msg.SenderID, msg.ChatType))
		return true
	}
	op := msg
	op.Text = cmd
	s.handleOperatorCommand(op)
	return true
}
