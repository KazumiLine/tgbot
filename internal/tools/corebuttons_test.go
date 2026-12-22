package tools

import (
	"testing"

	"tgagent/internal/core"
)

func TestSendButtonsAlwaysLoadedWhenNarrowed(t *testing.T) {
	st := testStore(t)
	tc := core.ToolContext{AccountID: "acct1", ChatID: 1, Initiator: "operator", FullAccess: true}
	for _, d := range []*Deps{
		{Store: st, ToolThreshold: 10, ToolSelector: func(string, []Spec) []string { return []string{"bash"} }},
		{Store: st}, // default threshold 40, empty query
	} {
		names := toolNames(t, d, tc, "今天天氣如何")
		if !names["send_buttons"] {
			t.Errorf("send_buttons missing from narrowed tool set: %v", names)
		}
		if !names["call_tool"] {
			t.Errorf("expected narrowing to be active: %v", names)
		}
	}
}
