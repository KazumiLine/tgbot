package pipeline

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/memory"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// TestCB108Replay replays logged selective batches through the addressee
// judge with the real utility model. Enabled only with CB108_DB set.
func TestCB108Replay(t *testing.T) {
	dbPath := os.Getenv("CB108_DB")
	if dbPath == "" {
		t.Skip("CB108_DB not set")
	}
	keyRaw, err := os.ReadFile(os.Getenv("CB108_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(keyRaw)))
	if err != nil {
		t.Fatal("bad key")
	}
	sec, err := secrets.NewBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Secrets: sec, Memory: memory.New(st), Runner: &agent.Runner{}}
	acctID := "11c2d89768d97ff3de4732d1"
	chatID := int64(-5147910407)
	acct, err := svc.LoadAccount(acctID)
	if err != nil {
		t.Fatal(err)
	}
	pol := svc.policy(acctID, chatID)
	logRaw, _ := os.ReadFile(os.Getenv("CB108_LOGS"))
	re := (*regexp.Regexp)(nil)
	_ = re
	type batch struct {
		at, kind, ids, old string
	}
	var batches []batch
	seen := map[string]bool{}
	for _, line := range strings.Split(string(logRaw), "\n") {
		m := parseReplayLine(line)
		if m == nil {
			continue
		}
		k := m[3]
		if seen[m[1][:16]+k] {
			continue
		}
		seen[m[1][:16]+k] = true
		batches = append(batches, batch{m[1], m[2], m[3], m[4]})
	}
	type row struct {
		Batch, At, Sender, Text, Label, Reason, Old string
		ID                                          int
		InScope, Handled, Qualifies, Addressed      bool
	}
	var rows []row
	for _, b := range batches {
		var msgs []core.IncomingMessage
		for _, f := range strings.Fields(b.ids) {
			var id int
			fmt.Sscanf(f, "%d", &id)
			var sender int64
			var name, content, created, role string
			var reply int
			if err := st.DB().QueryRow("SELECT sender_id,sender_name,content,reply_to_id,created_at,role FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id=? AND role='user' ORDER BY id DESC LIMIT 1",
				acctID, chatID, id).Scan(&sender, &name, &content, &reply, &created, &role); err != nil {
				continue
			}
			msgs = append(msgs, core.IncomingMessage{AccountID: acctID, ChatID: chatID, ChatType: "group", SenderID: sender,
				SenderName: name, Text: content, MsgID: id, ReplyToID: reply, IsOperator: sender == acct.OperatorUserID})
		}
		if len(msgs) == 0 {
			continue
		}
		res := svc.judgeAddressees(context.Background(), acct, pol, msgs)
		for _, m := range msgs {
			l := res.Labels[m.MsgID]
			addressed := svc.addressesBot(m)
			q := l.qualifies() || addressed
			if res.Failed {
				q = addressed
			}
			rows = append(rows, row{Batch: b.ids, At: msgTime(st, acctID, chatID, m.MsgID), Sender: m.SenderName, Text: shortMsgText(m.Text),
				Label: l.Label, Reason: l.Reason, Old: b.old, ID: m.MsgID, InScope: l.InScope, Handled: l.AlreadyHandled, Qualifies: q, Addressed: addressed})
			if res.Failed {
				rows[len(rows)-1].Label = "FAILED"
			}
		}
	}
	out, _ := json.MarshalIndent(rows, "", " ")
	_ = os.WriteFile(os.Getenv("CB108_OUT"), out, 0o644)
}

func msgTime(st *store.Store, acct string, chat int64, id int) string {
	var c string
	_ = st.DB().QueryRow("SELECT created_at FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id=? AND role='user' ORDER BY id DESC LIMIT 1", acct, chat, id).Scan(&c)
	return c
}

func parseReplayLine(line string) []string {
	f := strings.Fields(line)
	if len(f) < 2 || (f[1] != "selective_decision" && f[1] != "session_route") {
		return nil
	}
	i := strings.Index(line, "msgs=[")
	if i < 0 {
		return nil
	}
	rest := line[i+6:]
	j := strings.Index(rest, "]")
	if j < 0 {
		return nil
	}
	ids := rest[:j]
	after := rest[j+1:]
	old := ""
	for _, key := range []string{"decision=", "action="} {
		if k := strings.Index(after, key); k >= 0 {
			old = strings.Fields(after[k+len(key):] + " ")[0]
			break
		}
	}
	return []string{line, f[0], f[1], ids, old}
}
