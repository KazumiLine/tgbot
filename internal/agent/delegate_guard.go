package agent

import (
	"regexp"

	"github.com/cloudwego/eino/schema"
)

// DelegateGuard configures the hard guard that keeps code-change requests
// from being investigated until the round or time limit without ever
// calling cursor_task.
type DelegateGuard struct {
	// Available is true when cursor_task is offered in this run.
	Available bool
	// Immediate: the user explicitly asked to hand the work to Cursor, or
	// confirmed a fix / handoff proposed in the previous turn. The first
	// model round is reminded to delegate now.
	Immediate bool
	// Candidate: the user asked for a fix or code change.
	Candidate bool
}

// DelegateRemindRound is the model round by which a delegation-type
// request that has not called cursor_task gets a must-delegate reminder.
const DelegateRemindRound = 4

var (
	delegatePromiseRe = regexp.MustCompile("(?i)(交給|交由|交去|轉交|丟給|給|請|讓|叫)\\s*cursor|cursor_task|cursor\\s*(來|去)?\\s*(修|處理|改)")
	delegateNegateRe  = regexp.MustCompile("(沒有|尚未|還沒|並未|不會|不要|不用|不必|無法|未能)[^。！？\\n]{0,6}(交給|交由|轉交|給)\\s*(?i:cursor)")
)

// SaysWillDelegate reports whether assistant text promises or claims a
// handoff to Cursor (ignoring negated phrases such as 「還沒交給 Cursor」).
func SaysWillDelegate(text string) bool {
	if text == "" {
		return false
	}
	cleaned := delegateNegateRe.ReplaceAllString(text, "")
	return delegatePromiseRe.MatchString(cleaned)
}

func cursorCalledIn(msgs []*schema.Message) bool {
	for _, m := range msgs {
		if m == nil {
			continue
		}
		for _, tc := range m.ToolCalls {
			if tc.Function.Name == "cursor_task" {
				return true
			}
		}
		if m.Role == schema.Tool && m.ToolName == "cursor_task" {
			return true
		}
	}
	return false
}

func modelSaidDelegateIn(msgs []*schema.Message) bool {
	for _, m := range msgs {
		if m != nil && m.Role == schema.Assistant && SaysWillDelegate(m.Content) {
			return true
		}
	}
	return false
}

func hasToolInfo(infos []*schema.ToolInfo, name string) bool {
	for _, ti := range infos {
		if ti != nil && ti.Name == name {
			return true
		}
	}
	return false
}

const delegateNowReminder = "<system-reminder>Cursor delegation: the user explicitly asked to hand this to Cursor, or confirmed the fix proposed in the previous turn. " +
	"Call cursor_task NOW in this round. Put the previous turn's conclusions, root cause and file paths into the prompt. " +
	"Do not investigate further first, and do not reply that you will hand it to Cursor without actually calling cursor_task. " +
	"Approval rules still apply: commit, push, DB writes, deploys and restarts need 毛毛's explicit approval (frontend exception unchanged).</system-reminder>"

const delegateDueReminder = "<system-reminder>Cursor delegation is due: this request is about fixing or changing code, but cursor_task has not been called yet. " +
	"Stop investigating on your own and call cursor_task NOW with what you have found so far (conclusions, suspected root cause, file paths). " +
	"Do not end the turn by saying you will hand it to Cursor unless cursor_task was actually called. " +
	"Approval rules still apply: commit, push, DB writes, deploys and restarts need 毛毛's explicit approval (frontend exception unchanged).</system-reminder>"

const delegateWrapUpReminder = "<system-reminder>You are near this turn's limit (reason: %s) and cursor_task has not been called for this code-change request. " +
	"Only cursor_task is still available, for one final call: call cursor_task NOW with the findings so far (conclusions, root cause, file paths). " +
	"If you do not call it, reply honestly that the work has NOT been handed to Cursor yet; never claim it was or will be handed off.</system-reminder>"
