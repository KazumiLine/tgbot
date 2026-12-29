package pipeline

import (
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/tools"
)

// browserHandoffContinuationTTL is how long a pending browser handoff makes
// the next message in that chat a continuation of the original task.
const browserHandoffContinuationTTL = 6 * time.Hour

// browserHandoffContinuationHint consumes a pending browser handoff marker
// for this chat and returns a context hint telling the model that this
// message continues the task that was blocked on a human-only browser step.
func (s *Service) browserHandoffContinuationHint(accountID string, msg core.IncomingMessage, initiator string, opts runOptions) string {
	if s.Store == nil || msg.ChatID == 0 || isUnattended(initiator) || opts.suppressSend {
		return ""
	}
	p, ok := tools.TakeBrowserHandoffPending(s.Store, accountID, msg.ChatID, browserHandoffContinuationTTL)
	if !ok {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("[接續先前的瀏覽器任務]\n")
	sb.WriteString("先前你在這個聊天室操作瀏覽器時，遇到只有人能完成的步驟")
	if p.Reason != "" {
		sb.WriteString(fmt.Sprintf("（%s）", p.Reason))
	}
	sb.WriteString("，已經把遠端瀏覽器交給對方接手。")
	if p.Message != "" {
		sb.WriteString("當時請對方做的事：" + p.Message + "。")
	}
	sb.WriteString("對方這則訊息很可能是在告訴你他已經處理完（例如「好了」「登入進去了」）。" +
		"請把它當成原本任務的延續：先用 browser_read 或截圖確認瀏覽器目前的狀態，再接著把原本的任務做完，不要當成無關的新問題，也不要重新從頭開始。" +
		"如果對方其實是在講別的事，就照那件事正常處理。")
	if s.Store != nil {
		s.Store.LogChat("info", accountID, msg.ChatID, "browser handoff continuation: routing message into the original browser task")
	}
	return sb.String()
}
