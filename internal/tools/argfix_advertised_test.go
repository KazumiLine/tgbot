package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// The relay validates tool-call arguments against the advertised schema
// before they reach us, so container parameters must also accept the
// stringified (or single-scalar) forms that normalization can repair.
func TestLenientAdvertisedSchemaRelaxesContainers(t *testing.T) {
	var cursor Spec
	for _, s := range Catalog() {
		if s.Name == "cursor_task" {
			cursor = s
		}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lenientAdvertisedSchema(cursor.Schema)), &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "object" {
		t.Fatalf("root type changed: %v", m["type"])
	}
	props := m["properties"].(map[string]any)
	has := func(p string, want string) bool {
		arr, ok := props[p].(map[string]any)["type"].([]any)
		if !ok {
			return false
		}
		for _, x := range arr {
			if x == want {
				return true
			}
		}
		return false
	}
	if !has("msg_ids", "array") || !has("msg_ids", "string") || !has("attachments", "string") {
		t.Fatalf("array params not relaxed: %v", props)
	}
	var ct Spec
	for _, s := range Catalog() {
		if s.Name == "call_tool" {
			ct = s
		}
	}
	out := lenientAdvertisedSchema(ct.Schema)
	if !strings.Contains(out, `"type":["object","string"]`) {
		t.Fatalf("call_tool arguments not relaxed: %s", out)
	}
}
