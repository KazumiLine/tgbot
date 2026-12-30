package core

import (
	"encoding/json"
	"testing"
)

// Regression for the 2026-12-30 16:44 group job: coercible container
// arguments (stringified JSON objects/arrays, scalar where a list is
// expected) must be parsed before schema validation.
func TestNormalizeStringifiedContainers(t *testing.T) {
	cursorSchema := `{"type":"object","properties":{"workspace":{"type":"string"},"prompt":{"type":"string"},"attachments":{"type":"array","items":{"type":"string"}},"msg_ids":{"type":"array","items":{"type":"integer"}},"resume":{"type":"boolean"}}}`
	callToolSchema := `{"type":"object","properties":{"name":{"type":"string"},"arguments":{"type":"object"}}}`
	cases := []struct {
		name, raw, schema, want string
	}{
		{"msg_ids stringified array", `{"prompt":"p","msg_ids":"[1009, 1010]"}`, cursorSchema, `{"msg_ids":[1009,1010],"prompt":"p"}`},
		{"msg_ids stringified array of numeric strings", `{"prompt":"p","msg_ids":"[\"1011\",\"1012\"]"}`, cursorSchema, `{"msg_ids":[1011,1012],"prompt":"p"}`},
		{"msg_ids single number", `{"prompt":"p","msg_ids":1012}`, cursorSchema, `{"msg_ids":[1012],"prompt":"p"}`},
		{"msg_ids single numeric string", `{"prompt":"p","msg_ids":"1012"}`, cursorSchema, `{"msg_ids":[1012],"prompt":"p"}`},
		{"attachments single path", `{"prompt":"p","attachments":"/tmp/a.docx"}`, cursorSchema, `{"attachments":["/tmp/a.docx"],"prompt":"p"}`},
		{"call_tool stringified arguments", `{"name":"tg_history","arguments":"{\"chat_id\":\"-5147910407\"}"}`, callToolSchema, `{"arguments":{"chat_id":"-5147910407"},"name":"tg_history"}`},
		{"numeric string chat_id still coerced", `{"chat_id":"-5147910407"}`, `{"type":"object","properties":{"chat_id":{"type":"integer"}}}`, `{"chat_id":-5147910407}`},
		{"plain string param untouched", `{"query":"[not json"}`, `{"type":"object","properties":{"query":{"type":"string"}}}`, `{"query":"[not json"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := NormalizeToolArgsJSON(c.raw, c.schema)
			var a, b any
			if err := json.Unmarshal([]byte(got), &a); err != nil {
				t.Fatalf("bad json %s: %v", got, err)
			}
			_ = json.Unmarshal([]byte(c.want), &b)
			ab, _ := json.Marshal(a)
			bb, _ := json.Marshal(b)
			if string(ab) != string(bb) {
				t.Fatalf("got %s want %s", ab, bb)
			}
		})
	}
}
