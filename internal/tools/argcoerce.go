package tools

import (
	"encoding/json"
	"strconv"
	"strings"
)

// normalizeToolArgs makes model-produced tool arguments lenient before
// validation and execution:
//   - arguments delivered as a JSON string (possibly double-encoded) that
//     contains an object are unwrapped into that object;
//   - for each property declared in the tool schema, numeric strings are
//     coerced to integers/numbers, numbers/bools are coerced to strings,
//     and "true"/"false" strings are coerced to booleans.
//
// It returns the normalized JSON and whether anything changed.
func normalizeToolArgs(spec Spec, raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return raw, false
	}
	changed := false
	// Unwrap string-encoded arguments, up to 3 layers.
	for i := 0; i < 3 && strings.HasPrefix(trimmed, "\""); i++ {
		var inner string
		if json.Unmarshal([]byte(trimmed), &inner) != nil {
			break
		}
		inner = strings.TrimSpace(inner)
		if !strings.HasPrefix(inner, "{") && !strings.HasPrefix(inner, "\"") {
			break
		}
		trimmed = inner
		changed = true
	}
	var obj map[string]any
	if !strings.HasPrefix(trimmed, "{") || json.Unmarshal([]byte(trimmed), &obj) != nil || obj == nil {
		if changed {
			return json.RawMessage(trimmed), true
		}
		return raw, false
	}
	types := schemaPropertyTypes(spec.Schema)
	for k, want := range types {
		v, ok := obj[k]
		if !ok || v == nil {
			continue
		}
		if nv, did := coerceValue(v, want); did {
			obj[k] = nv
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return raw, false
	}
	return b, true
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

func coerceValue(v any, want string) (any, bool) {
	switch want {
	case "integer":
		if s, ok := v.(string); ok {
			t := strings.TrimSpace(s)
			if n, err := strconv.ParseInt(t, 10, 64); err == nil {
				return n, true
			}
			if f, err := strconv.ParseFloat(t, 64); err == nil && f == float64(int64(f)) {
				return int64(f), true
			}
		}
	case "number":
		if s, ok := v.(string); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return f, true
			}
		}
	case "string":
		switch x := v.(type) {
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64), true
		case bool:
			return strconv.FormatBool(x), true
		}
	case "boolean":
		if s, ok := v.(string); ok {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "true":
				return true, true
			case "false":
				return false, true
			}
		}
	}
	return v, false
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
