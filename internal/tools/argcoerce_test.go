package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"tgagent/internal/core"
)

func TestNormalizeToolArgsCoercesTypesAndUnwrapsStrings(t *testing.T) {
	spec := Spec{Name: "tg_history", Schema: objSchema(`"chat_id":`+intProp("chat id")+`,"limit":`+intProp("max")+`,"query":`+strProp("q"), "chat_id")}

	out, changed := normalizeToolArgs(spec, json.RawMessage(`{"chat_id":"-5147910407","limit":"20","query":123}`))
	if !changed {
		t.Fatal("expected coercion")
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	if _, ok := m["chat_id"].(float64); !ok || m["chat_id"].(float64) != -5147910407 {
		t.Fatalf("chat_id not coerced: %s", out)
	}
	if _, ok := m["query"].(string); !ok {
		t.Fatalf("query not coerced to string: %s", out)
	}
	if err := validateToolArgs(spec, out); err != nil {
		t.Fatalf("validation failed after coercion: %v", err)
	}
	if got := argInt(out, "chat_id"); got != -5147910407 {
		t.Fatalf("argInt=%d", got)
	}

	wrapped, _ := json.Marshal(`{"chat_id": "-5147910407", "limit": 5}`)
	out, changed = normalizeToolArgs(spec, wrapped)
	if !changed {
		t.Fatal("expected string-encoded arguments to be unwrapped")
	}
	if err := validateToolArgs(spec, out); err != nil {
		t.Fatalf("unwrapped arguments invalid: %v (%s)", err, out)
	}
	if got := argInt(out, "chat_id"); got != -5147910407 {
		t.Fatalf("unwrapped argInt=%d out=%s", got, out)
	}

	if got := argInt(json.RawMessage(`{"chat_id":"42"}`), "chat_id"); got != 42 {
		t.Fatalf("argInt string=%d", got)
	}
	if _, changed := normalizeToolArgs(spec, json.RawMessage(`{"chat_id":7}`)); changed {
		t.Fatal("valid arguments should not change")
	}
}

func TestLenientAdvertisedSchemaRelaxesScalars(t *testing.T) {
	in := `{"type":"object","properties":{"chat_id":{"type":"integer"},"text":{"type":"string"},"flag":{"type":"boolean"},"items":{"type":"array","items":{"type":"integer"}}},"required":["chat_id"]}`
	out := lenientAdvertisedSchema(in)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err)
	}
	props := m["properties"].(map[string]any)
	types := func(p any) []string {
		var s []string
		for _, x := range p.(map[string]any)["type"].([]any) {
			s = append(s, x.(string))
		}
		return s
	}
	if got := types(props["chat_id"]); len(got) != 2 || got[0] != "integer" || got[1] != "string" {
		t.Fatalf("chat_id types=%v", got)
	}
	if got := types(props["text"]); got[0] != "string" || len(got) != 4 {
		t.Fatalf("text types=%v", got)
	}
	item := props["items"].(map[string]any)["items"]
	if got := types(item); got[0] != "integer" {
		t.Fatalf("array item types=%v", got)
	}
	if m["type"] != "object" {
		t.Fatalf("object type changed: %v", m["type"])
	}
	// Internal schema used for coercion still reports integer.
	if schemaPropertyTypes(in)["chat_id"] != "integer" {
		t.Fatal("stored schema must stay strict")
	}
}

func TestExecuteCoercesStringChatIDAndStringEncodedArgs(t *testing.T) {
	var got int64
	spec := Spec{Name: "probe_chat", ReadOnly: true, Schema: objSchema(`"chat_id":`+intProp("chat id"), "chat_id"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			got = argInt(args, "chat_id")
			return "ok", nil
		}}
	d := &Deps{}
	wrapped, _ := json.Marshal(`{"chat_id": "-5147910407"}`)
	for _, raw := range []string{`{"chat_id":"-5147910407"}`, string(wrapped)} {
		got = 0
		out, err := Execute(context.Background(), d, core.ToolContext{FullAccess: true}, spec, json.RawMessage(raw))
		if err != nil || !strings.HasPrefix(out, "ok") || got != -5147910407 {
			t.Fatalf("raw=%s out=%q err=%v got=%d", raw, out, err, got)
		}
	}
}
