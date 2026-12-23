package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAskPersonNaturalTextOptionsAndStoredIDs(t *testing.T) {
	st := testStore(t)
	var got struct {
		approval string
		text     string
		options  []string
	}
	d := &Deps{Store: st, askPoll: 10 * time.Millisecond,
		SendOperatorQuestion: func(ctx context.Context, accountID, approvalID, text string, options []string) (int64, int, error) {
			got.approval, got.text, got.options = approvalID, text, options
			go func() {
				time.Sleep(30 * time.Millisecond)
				_, _ = st.DB().Exec(`UPDATE approvals SET answer='用 Email 註冊', status='approved' WHERE id=?`, approvalID)
			}()
			return 7, 4242, nil
		}}
	tc := operatorTC
	tc.Initiator = "routine"
	tc.RunID = "nat1"
	out, err := Execute(context.Background(), d, tc, specByName(t, "ask_person"),
		json.RawMessage(`{"question":"要怎麼登入？","options":["用 Google 登入","用 Email 註冊","先取消"],"timeout_seconds":5}`))
	if err != nil || out != "用 Email 註冊" {
		t.Fatalf("ask_person = %q %v", out, err)
	}
	if got.text != "要怎麼登入？" || len(got.options) != 3 || got.approval == "" {
		t.Fatalf("delivered = %+v", got)
	}
	if strings.Contains(got.text, "id=") || strings.Contains(got.text, "❓") {
		t.Fatalf("boilerplate in question: %q", got.text)
	}
	var chatID int64
	var msgID int
	if err := st.DB().QueryRow(`SELECT chat_id, tg_msg_id FROM approvals WHERE id=?`, got.approval).Scan(&chatID, &msgID); err != nil || chatID != 7 || msgID != 4242 {
		t.Fatalf("stored ids = (%d,%d) %v", chatID, msgID, err)
	}
	desc := specByName(t, "ask_person").Desc
	if !strings.Contains(desc, "ONLY for unattended") || !strings.Contains(desc, "do NOT call ask_person") {
		t.Fatalf("description lacks unattended-only guidance: %q", desc)
	}
}

func TestAskPersonNotCoreInInteractiveRuns(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st, ToolThreshold: 11}
	names := toolNames(t, d, operatorTC, "")
	if names["ask_person"] {
		t.Errorf("ask_person should not be a core tool in interactive chats: %v", names)
	}
	tc := operatorTC
	tc.Initiator = "routine"
	if names := toolNames(t, d, tc, ""); !names["ask_person"] {
		t.Errorf("ask_person should stay core for unattended runs: %v", names)
	}
}
