package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/memory"
)

func TestPersonToolsPermissionsAndPrivacy(t *testing.T) {
	st := testStore(t)
	mem := memory.New(st)
	d := &Deps{Store: st, Memory: mem}
	ctx := context.Background()
	run := func(name string, tc core.ToolContext, args string) (string, error) {
		return Execute(ctx, d, tc, specByName(t, name), json.RawMessage(args))
	}
	operatorDM := core.ToolContext{AccountID: "a1", ChatID: 999, ChatType: "private", Initiator: "operator", SenderID: 999, FullAccess: true, RunID: "opdm"}
	operatorGroup := core.ToolContext{AccountID: "a1", ChatID: -100, ChatType: "supergroup", Initiator: "operator", SenderID: 999, FullAccess: true, RunID: "opgrp"}
	memberDM := core.ToolContext{AccountID: "a1", ChatID: 42, ChatType: "private", Initiator: "member", SenderID: 42, RunID: "memdm"}
	memberFullDM := core.ToolContext{AccountID: "a1", ChatID: 42, ChatType: "private", Initiator: "member", SenderID: 42, FullAccess: true, RunID: "memfull"}
	routine := core.ToolContext{AccountID: "a1", ChatID: 999, ChatType: "private", Initiator: "routine", FullAccess: true, RunID: "routine"}

	const secret = "TOOL-PRIVATE-SECRET"
	out, err := run("person_upsert", operatorDM, `{"tg_user_id":42,"display_name":"Alice","username":"@alice","role":"代理","trust_level":"trusted","public_notes":"pub","private_notes":"`+secret+`"}`)
	if err != nil || !strings.Contains(out, secret) {
		t.Fatalf("operator upsert: %q err=%v", out, err)
	}
	p, _ := mem.GetPerson("a1", 42)
	if p.Source != "operator:999" || p.Username != "alice" {
		t.Fatalf("stored=%+v", p)
	}
	// non-operators cannot modify
	for _, tc := range []core.ToolContext{memberDM, memberFullDM, routine} {
		if _, err := run("person_upsert", tc, `{"tg_user_id":42,"role":"老闆"}`); err == nil {
			t.Errorf("initiator %s was allowed to upsert", tc.Initiator)
		}
		if _, err := run("person_delete", tc, `{"tg_user_id":42}`); err == nil {
			t.Errorf("initiator %s was allowed to delete", tc.Initiator)
		}
	}
	if p, _ := mem.GetPerson("a1", 42); p.Role != "代理" {
		t.Fatalf("role changed by non-operator: %+v", p)
	}
	// operator upsert in group: echo must not contain private notes
	if out, err := run("person_upsert", operatorGroup, `{"tg_user_id":42,"role":"代理"}`); err != nil || strings.Contains(out, secret) {
		t.Fatalf("group echo leaked: %q err=%v", out, err)
	}
	// reads
	for _, c := range []struct {
		name string
		tc   core.ToolContext
		want bool
	}{{"operatorDM", operatorDM, true}, {"operatorGroup", operatorGroup, false}, {"memberDM", memberDM, false},
		{"memberFullDM", memberFullDM, false}, {"routine", routine, false}} {
		for _, call := range [][2]string{{"person_get", `{"tg_user_id":42}`}, {"person_get", `{"query":"@alice"}`},
			{"person_list", `{}`}, {"person_list", `{"role":"代理"}`}} {
			out, err := run(call[0], c.tc, call[1])
			if err != nil || !strings.Contains(out, "代理") {
				t.Fatalf("%s %s: %q err=%v", c.name, call[0], out, err)
			}
			if strings.Contains(out, secret) != c.want {
				t.Errorf("%s %s %s: private visible=%v want %v: %q", c.name, call[0], call[1], !c.want, c.want, out)
			}
		}
	}
	// string id accepted
	if out, err := run("person_get", memberDM, `{"tg_user_id":"42"}`); err != nil || !strings.Contains(out, "Alice") {
		t.Fatalf("string id: %q err=%v", out, err)
	}
	if _, err := run("person_delete", operatorDM, `{"tg_user_id":42}`); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.GetPerson("a1", 42); err == nil {
		t.Fatal("not deleted")
	}
}
