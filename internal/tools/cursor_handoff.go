package tools

import (
	"strings"

	"tgagent/internal/core"
)

// CursorOutcome is the last cursor_task result of one agent run.
type CursorOutcome struct {
	// Reply is Cursor's own final answer text (stream-json result event).
	Reply string
	// Err is the error cursor_task returned, if any.
	Err string
	// Prompt is the prompt actually passed to Cursor.
	Prompt string
}

func (d *Deps) noteCursorOutcome(runID string, o CursorOutcome) {
	if d == nil || runID == "" {
		return
	}
	d.cursorOutMu.Lock()
	defer d.cursorOutMu.Unlock()
	if d.cursorOut == nil {
		d.cursorOut = map[string]CursorOutcome{}
	}
	d.cursorOut[runID] = o
}

// HasCursorOutcome reports whether runID has recorded a cursor_task outcome
// without clearing it.
func (d *Deps) HasCursorOutcome(runID string) bool {
	if d == nil || runID == "" {
		return false
	}
	d.cursorOutMu.Lock()
	defer d.cursorOutMu.Unlock()
	_, ok := d.cursorOut[runID]
	return ok
}

// TakeCursorOutcome returns and clears the cursor_task outcome recorded
// for runID during this run.
func (d *Deps) TakeCursorOutcome(runID string) (CursorOutcome, bool) {
	if d == nil || runID == "" {
		return CursorOutcome{}, false
	}
	d.cursorOutMu.Lock()
	defer d.cursorOutMu.Unlock()
	o, ok := d.cursorOut[runID]
	if ok {
		delete(d.cursorOut, runID)
	}
	return o, ok
}

// cursorModelDescMaxRunes bounds the chat model's own task description
// appended to the Cursor prompt.
const cursorModelDescMaxRunes = 2000

// cursorPromptFor chooses the prompt handed to Cursor. For interactive
// turns (operator or member in a chat) the base is tc.UserText: the
// person's own words, verbatim, followed by the replied-to message and
// the organized recent chat context (built by the pipeline). The chat
// model's own cursor_task prompt is appended after that as a
// supplementary task description, only when the base carries context;
// it never replaces or precedes the person's words. Unattended runs
// (routine, heartbeat, handoff, subagent) keep the model-written prompt
// because there is no person message to forward.
func cursorPromptFor(tc core.ToolContext, modelPrompt string) string {
	if tc.Initiator != "operator" && tc.Initiator != "member" {
		return modelPrompt
	}
	base := tc.UserText
	if strings.TrimSpace(base) == "" {
		return modelPrompt
	}
	desc := strings.TrimSpace(modelPrompt)
	if !strings.HasPrefix(base, "【對方原話】") || desc == "" || strings.Contains(base, desc) {
		return base
	}
	if r := []rune(desc); len(r) > cursorModelDescMaxRunes {
		desc = string(r[:cursorModelDescMaxRunes]) + "…"
	}
	return base + "\n\n【助理整理的任務說明（僅供參考，以對方原話為準）】\n" + desc
}

// NoteCursorOutcomeForTest records an outcome for tests in other packages.
func (d *Deps) NoteCursorOutcomeForTest(runID, reply, errText string) {
	d.noteCursorOutcome(runID, CursorOutcome{Reply: reply, Err: errText})
}
