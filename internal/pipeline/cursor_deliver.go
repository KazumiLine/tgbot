package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"tgagent/internal/tools"
)

// cursorInlineResultLimit is the largest Cursor result (in runes) that is
// sent to the chat as text. Longer results go out as a .md document.
const cursorInlineResultLimit = 3500

// cursorDelivery describes how a finished cursor_task result reaches the chat.
type cursorDelivery struct {
	text    string // text message to send
	docPath string // saved full result (.md), empty when sent inline
	full    string // full result text
	sendDoc bool
	docSent bool
}

func cursorResultsDir(deps *tools.Deps) string {
	if deps != nil && strings.TrimSpace(deps.DataDir) != "" {
		return filepath.Join(filepath.Dir(strings.TrimRight(deps.DataDir, "/")), "cursor-results")
	}
	return filepath.Join(os.TempDir(), "tgagent-cursor-results")
}

// saveCursorResult writes the full Cursor output to a .md file.
func saveCursorResult(deps *tools.Deps, runID, full string) (string, error) {
	dir := cursorResultsDir(deps)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := "cursor-result-" + time.Now().Format("20060102-150405")
	if id := strings.TrimSpace(runID); id != "" {
		if len(id) > 12 {
			id = id[:12]
		}
		name += "-" + id
	}
	path := filepath.Join(dir, name+".md")
	if err := os.WriteFile(path, []byte(strings.TrimSpace(full)+"\n"), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

var cursorSendQuestionRe = regexp.MustCompile(`(需要|要不要|是否需要|要我|需不需要)[^。！？!?\n]{0,20}(發給你|傳給你|給你確認|整理給你|列出|貼出|傳送)[^。！？!?\n]{0,10}[嗎么]?[？?]`)

// stripCursorSendQuestion removes "需要我把結果發給你嗎？" style questions:
// the full result is always delivered, so the bot must never ask.
func stripCursorSendQuestion(s string) string {
	out := strings.TrimSpace(cursorSendQuestionRe.ReplaceAllString(s, ""))
	return out
}

var cursorClaimsAttachmentRe = regexp.MustCompile(`(結果|內容|清單|報告|整理)[^。\n]{0,12}(在下面|如下|附上|附件|附在|已附)|如下|在下面|附件`)

// prepareCursorDelivery saves the full Cursor result and decides the text
// message. Short results are sent inline in full; long results are saved as
// a document and accompanied by a short summary.
func (s *Service) prepareCursorDelivery(ctx context.Context, acct *Account, deps *tools.Deps, runID string, co tools.CursorOutcome) *cursorDelivery {
	full := strings.TrimSpace(cursorOutcomeText(co))
	if full == "" {
		return nil
	}
	d := &cursorDelivery{full: full}
	if utf8.RuneCountInString(full) <= cursorInlineResultLimit {
		d.text = full
		return d
	}
	summary := stripCursorSendQuestion(s.summarizeCursorOutcome(ctx, acct, co))
	if summary == "" {
		summary = "Cursor 做完了。"
	}
	path, err := saveCursorResult(deps, runID, full)
	if err != nil {
		if s.Store != nil {
			s.Store.Log("warn", "save cursor result failed, sending full text: "+err.Error())
		}
		d.text = summary + "\n\n" + full
		return d
	}
	d.docPath = path
	d.sendDoc = true
	d.text = summary + "\n\n完整結果在附件檔案裡。"
	return d
}

// sendCursorDocument sends the saved result document to the chat.
func (s *Service) sendCursorDocument(ctx context.Context, acct *Account, chatID int64, d *cursorDelivery) bool {
	if d == nil || !d.sendDoc || d.docPath == "" || s.BridgeFor == nil {
		return false
	}
	b, ok := s.BridgeFor(acct.ID)
	if !ok || b == nil {
		return false
	}
	if err := b.SendDocument(ctx, chatID, d.docPath, "Cursor 完整結果"); err != nil {
		if s.Store != nil {
			s.Store.LogChat("error", acct.ID, chatID, "send cursor result document: "+err.Error())
		}
		return false
	}
	d.docSent = true
	return true
}

// cursorDeliveryFallbackText is used when the document could not be sent:
// the full result is sent as text instead, so nothing is lost.
func cursorDeliveryFallbackText(d *cursorDelivery) string {
	return strings.TrimSpace(stripCursorSendQuestion(d.text)) + "\n\n（附件傳送失敗，完整結果如下）\n\n" + d.full
}

// enforceCursorAttachmentClaim makes sure a reply that says the result is
// attached or below is backed by an actual delivery.
func enforceCursorAttachmentClaim(text string, d *cursorDelivery) (string, bool) {
	if d == nil || !cursorClaimsAttachmentRe.MatchString(text) {
		return text, false
	}
	if d.sendDoc {
		return text, !d.docSent
	}
	if !strings.Contains(text, d.full) {
		return strings.TrimSpace(text) + "\n\n" + d.full, true
	}
	return text, false
}
