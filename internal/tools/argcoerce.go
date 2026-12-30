package tools

import (
	"encoding/json"
	"strings"

	"tgagent/internal/core"
)

// normalizeToolArgs makes model-produced tool arguments lenient before
// validation and execution. It delegates to the single normalization
// path, core.NormalizeToolArgsJSON, which:
//   - unwraps arguments delivered as a JSON string (possibly
//     double-encoded) that contains an object;
//   - strips provider value-tag artifacts from string values;
//   - for each property declared in the tool schema, coerces numeric
//     strings to integers/numbers, numbers/bools to strings, and
//     "true"/"false" strings to booleans.
//
// It returns the normalized JSON and whether anything changed.
func normalizeToolArgs(spec Spec, raw json.RawMessage) (json.RawMessage, bool) {
	norm := core.NormalizeToolArgsJSON(string(raw), spec.Schema)
	if norm == string(raw) {
		return raw, false
	}
	return json.RawMessage(norm), true
}

// lenientAdvertisedSchema returns the tool schema as advertised to the model
// with scalar type constraints relaxed: integer/number/boolean properties also
// accept strings, and string properties also accept numbers and booleans.
// Some OpenAI-compatible relays/providers validate tool-call arguments against
// the advertised schema themselves and, on a type mismatch, drop the call and
// return the validation error as assistant text ("Could not execute tool(s): ...").
// Relaxing the advertised types lets those calls reach this gateway, where
// normalizeToolArgs coerces them to the declared type before validation.
// The stored spec.Schema is unchanged.
func lenientAdvertisedSchema(schemaJSON string) string {
	if strings.TrimSpace(schemaJSON) == "" {
		return schemaJSON
	}
	var root any
	if json.Unmarshal([]byte(schemaJSON), &root) != nil {
		return schemaJSON
	}
	if !relaxSchemaTypes(root) {
		return schemaJSON
	}
	// The root is the arguments object itself; keep it strict.
	if m, ok := root.(map[string]any); ok {
		if _, isArr := m["type"].([]any); isArr {
			m["type"] = "object"
		}
	}
	b, err := json.Marshal(root)
	if err != nil {
		return schemaJSON
	}
	return string(b)
}

func relaxSchemaTypes(node any) bool {
	changed := false
	switch n := node.(type) {
	case map[string]any:
		if t, ok := n["type"].(string); ok {
			switch t {
			case "integer", "number", "boolean":
				n["type"] = []any{t, "string"}
				changed = true
			case "string":
				n["type"] = []any{"string", "number", "integer", "boolean"}
				changed = true
			case "array":
				// Stringified arrays ("[1009,1010]"), and a single scalar
				// where a list is expected, are parsed by normalization.
				n["type"] = []any{"array", "string", "integer", "number"}
				changed = true
			case "object":
				// Stringified objects (call_tool "arguments": "{...}")
				// are parsed by normalization.
				n["type"] = []any{"object", "string"}
				changed = true
			}
		}
		for k, v := range n {
			if k == "type" {
				continue
			}
			if relaxSchemaTypes(v) {
				changed = true
			}
		}
	case []any:
		for _, v := range n {
			if relaxSchemaTypes(v) {
				changed = true
			}
		}
	}
	return changed
}

func schemaPropertyTypes(schemaJSON string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(schemaJSON) == "" {
		return out
	}
	var s struct {
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
	}
	if json.Unmarshal([]byte(schemaJSON), &s) != nil {
		return out
	}
	for k, p := range s.Properties {
		switch t := p.Type.(type) {
		case string:
			out[k] = t
		case []any:
			for _, x := range t {
				if xs, ok := x.(string); ok && xs != "null" {
					out[k] = xs
					break
				}
			}
		}
	}
	return out
}
