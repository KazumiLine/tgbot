package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

// Per-person identity memory tools (people table).

func argMap(args json.RawMessage) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	return m
}

// argOptStr returns a pointer when key is present (and not null).
func argOptStr(args json.RawMessage, key string) *string {
	m := argMap(args)
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		return &x
	case float64:
		s := strconv.FormatFloat(x, 'f', -1, 64)
		return &s
	}
	return nil
}

// argID reads an integer id that may be sent as a number or a string.
func argID(args json.RawMessage, key string) int64 {
	if n := argInt(args, key); n != 0 {
		return n
	}
	if s := strings.TrimSpace(argStr(args, key)); s != "" {
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	return 0
}

// personWriterAllowed: only the operator may curate identity records.
// Full-access chats of other people and unattended runs cannot.
func personWriterAllowed(tc core.ToolContext) bool {
	return tc.Initiator == "operator" && !tc.ReadOnly
}

// personPrivateVisible: private_notes only in the operator's private chat.
func personPrivateVisible(tc core.ToolContext) bool {
	return tc.Initiator == "operator" && tc.ChatType == "private"
}

func redactPeople(ps []memory.Person, includePrivate bool) []memory.Person {
	out := make([]memory.Person, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Redact(includePrivate))
	}
	return out
}

func peopleSpecs() []Spec {
	return []Spec{
		{Name: "person_upsert", Category: CatChat, Desc: "Create or update a person's identity memory (role e.g. 老闆/工程師/代理/客戶/財務, trust_level owner|trusted|normal|restricted, public_notes, private_notes). Operator only. Only provided fields change.",
			Schema: objSchema(`"tg_user_id":`+intProp("Telegram user id of the person")+
				`,"display_name":`+strProp("display name")+
				`,"username":`+strProp("Telegram @username (optional)")+
				`,"role":`+strProp("identity/role, e.g. 老闆, 工程師, 代理, 客戶, 財務")+
				`,"trust_level":`+strProp("owner|trusted|normal|restricted")+
				`,"public_notes":`+strProp("notes usable in any chat")+
				`,"private_notes":`+strProp("operator-only internal notes; never revealed in groups or to non-operators"),
				"tg_user_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				if !personWriterAllowed(tc) {
					return "", fmt.Errorf("person_upsert 僅限操作者使用")
				}
				id := argID(args, "tg_user_id")
				if id == 0 {
					return "", fmt.Errorf("tg_user_id is required")
				}
				p, err := d.Memory.UpsertPerson(tc.AccountID, id, memory.PersonPatch{
					DisplayName: argOptStr(args, "display_name"), Username: argOptStr(args, "username"),
					Role: argOptStr(args, "role"), TrustLevel: argOptStr(args, "trust_level"),
					PublicNotes: argOptStr(args, "public_notes"), PrivateNotes: argOptStr(args, "private_notes"),
				}, fmt.Sprintf("operator:%d", tc.SenderID))
				if err != nil {
					return "", err
				}
				// Echo: operator in a group must not see private notes echoed
				// into a group reply either.
				return jsonOut(p.Redact(personPrivateVisible(tc)))
			}},
		{Name: "person_get", Category: CatChat, ReadOnly: true, Desc: "Look up a person's identity memory by tg_user_id, @username or display name (role, trust_level, public_notes).",
			Schema: objSchema(`"tg_user_id":` + intProp("Telegram user id") + `,"query":` + strProp("@username or display name (used when tg_user_id is empty)")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				priv := personPrivateVisible(tc)
				if id := argID(args, "tg_user_id"); id != 0 {
					p, err := d.Memory.GetPerson(tc.AccountID, id)
					if err != nil {
						return "", err
					}
					return jsonOut(p.Redact(priv))
				}
				q := argStr(args, "query")
				if q == "" {
					q = argStr(args, "username")
				}
				if strings.TrimSpace(q) == "" {
					return "", fmt.Errorf("tg_user_id or query is required")
				}
				ps, err := d.Memory.FindPeople(tc.AccountID, q)
				if err != nil {
					return "", err
				}
				return jsonOut(redactPeople(ps, priv))
			}},
		{Name: "person_list", Category: CatChat, ReadOnly: true, Desc: "List known people identity records for this account, optionally filtered by role or query.",
			Schema: objSchema(`"role":` + strProp("exact role filter, e.g. 代理") + `,"query":` + strProp("keyword matching name/username/role/notes")),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				priv := personPrivateVisible(tc)
				ps, err := d.Memory.ListPeople(tc.AccountID, argStr(args, "role"), argStr(args, "query"), priv)
				if err != nil {
					return "", err
				}
				return jsonOut(redactPeople(ps, priv))
			}},
		{Name: "person_delete", Category: CatChat, Desc: "Delete a person's identity memory by tg_user_id. Operator only.",
			Schema: objSchema(`"tg_user_id":`+intProp("Telegram user id"), "tg_user_id"),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.Memory == nil {
					return "", fmt.Errorf("memory unavailable")
				}
				if !personWriterAllowed(tc) {
					return "", fmt.Errorf("person_delete 僅限操作者使用")
				}
				id := argID(args, "tg_user_id")
				if id == 0 {
					return "", fmt.Errorf("tg_user_id is required")
				}
				if err := d.Memory.DeletePerson(tc.AccountID, id); err != nil {
					return "", err
				}
				return fmt.Sprintf("deleted person tg_user_id=%d", id), nil
			}},
	}
}
