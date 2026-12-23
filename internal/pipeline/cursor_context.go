package pipeline

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

const (
	// cursorContextMaxMessages caps how many earlier chat messages are
	// considered for the organized context handed to Cursor.
	cursorContextMaxMessages = 40
	// cursorContextMaxRunes bounds the organized context block.
	cursorContextMaxRunes = 6000
	// cursorContextLineMaxRunes bounds one context message.
	cursorContextLineMaxRunes = 600
)

// cursorContextTZ is the Taipei zone used to label context messages.
var cursorContextTZ = time.FixedZone("Asia/Taipei", 8*3600)

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// cursorChatContext returns recent messages of the same chat before the
// current turn, organized as "誰：說了什麼" lines in time order, oldest
// first. The current turn's own message(s) and the replied-to message
// (already attached separately) are left out. Only the stored chat
// history is read; no files or repositories are touched.
func (s *Service) cursorChatContext(msg core.IncomingMessage, opts runOptions, ref string) string {
	if s.Memory == nil {
		return ""
	}
	entries, err := s.Memory.Recent(msg.AccountID, msg.ChatID, cursorContextMaxMessages+len(opts.batch)+2)
	if err != nil || len(entries) == 0 {
		return ""
	}
	turnIDs := map[int]bool{}
	if msg.MsgID > 0 {
		turnIDs[msg.MsgID] = true
	}
	for _, m := range opts.batch {
		if m.MsgID > 0 {
			turnIDs[m.MsgID] = true
		}
	}
	turnText := strings.TrimSpace(turnUserText(msg, opts))
	ref = strings.TrimSpace(ref)

	// Cut off everything from the current turn onwards.
	end := len(entries)
	for i, e := range entries {
		if e.TGMsgID > 0 && turnIDs[e.TGMsgID] {
			end = i
			break
		}
	}
	if end == len(entries) && len(turnIDs) == 0 {
		// No message ids: drop a trailing copy of the turn text itself.
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Role == "user" && strings.TrimSpace(entries[i].Content) == turnText {
				end = i
				break
			}
		}
	}
	prior := entries[:end]
	if len(prior) > cursorContextMaxMessages {
		prior = prior[len(prior)-cursorContextMaxMessages:]
	}

	var lines []string
	for _, e := range prior {
		if line := s.cursorContextLine(msg.AccountID, e, ref); line != "" {
			lines = append(lines, line)
		}
	}
	// Keep the newest lines within the budget.
	total := 0
	start := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		n := utf8.RuneCountInString(lines[i]) + 1
		if total+n > cursorContextMaxRunes && start < len(lines) {
			break
		}
		total += n
		start = i
	}
	kept := lines[start:]
	if len(kept) == 0 {
		return ""
	}
	if start > 0 {
		kept = append([]string{"（更早的訊息已省略）"}, kept...)
	}
	return strings.Join(kept, "\n")
}

func (s *Service) cursorContextLine(accountID string, e memory.Entry, ref string) string {
	content := strings.TrimSpace(e.Content)
	if content == "" && e.MediaPath != "" {
		content = "[圖片]"
	}
	if content == "" {
		return ""
	}
	if ref != "" && content == ref {
		return ""
	}
	who := "助理"
	if e.Role != "assistant" {
		who = s.speakerName(accountID, e.SenderID, e.Sender)
		if strings.TrimSpace(who) == "" {
			who = "成員"
		}
	} else if n := strings.TrimSpace(e.Sender); n != "" {
		who = n + "（助理）"
	}
	content = clipRunes(content, cursorContextLineMaxRunes)
	content = strings.ReplaceAll(content, "\n", "\n    ")
	when := ""
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(e.CreatedAt)); err == nil {
		when = "[" + t.In(cursorContextTZ).Format("01-02 15:04") + "] "
	}
	return fmt.Sprintf("- %s%s：%s", when, who, content)
}
