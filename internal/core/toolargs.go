package core

import (
	"bytes"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Provider value-tag artifacts in tool arguments.
//
// Some OpenAI-compatible providers (observed: xKiro serving
// qwen3.8-max, CTRB formal1) inject angle-bracket tags around tool
// argument values before the call reaches us:
//
//	<value#eacf6cf6>project:owner</value#eacf6cf6>
//	<P-106#873222df>            <project:owner#3a1d13bd>
//	<{"status":"進行中"}#5924864d>
//	<P-104>                     <products>   (plain wrap, no hash)
//
// For string parameters the tag makes lookups miss (db not_found,
// kv written under the wrong key); for numeric parameters the value
// arrives as a tagged string and the provider rejects the whole tool
// call ("expected number, got string") before any tool runs.
//
// StripProviderValueTags removes only these known artifact shapes,
// conservatively:
//   - <value#hex> / </value#hex> tags are removed wherever they
//     appear (that shape is unmistakably an artifact);
//   - a whole-string <content#hex> wrap is unwrapped when content
//     contains no whitespace (identifiers, keys, compact JSON);
//   - a whole-string plain <identifier> wrap is unwrapped when the
//     inner text is identifier-like (letters/digits/-_.:/, >= 3
//     chars, no whitespace).
//
// Anything else is returned untouched: normal text containing '#'
// or '<>' ("C#", "a < b", "<div class=\"x\">", "see <P-106#873222df>
// for details", "<3") is preserved.
var (
	valueTagRe = regexp.MustCompile(`</?value#[0-9a-fA-F]{4,}>`)
	// Whole-string <content#hex>: content has no whitespace or angle
	// brackets. Greedy content lets a trailing '#' inside the value
	// (e.g. <C##abcd1234> -> "C#") survive.
	hashWrapRe = regexp.MustCompile(`^<([^\s<>]+)#[0-9a-fA-F]{4,}>$`)
	// Whole-string plain <identifier> wrap.
	identWrapRe = regexp.MustCompile(`^<([A-Za-z0-9][A-Za-z0-9\-_.:/]{2,})>$`)
)

// StripProviderValueTags removes known provider value-tag artifacts
// from one tool-argument string value. See the package comment above
// for the exact shapes; unrecognized content is returned unchanged.
func StripProviderValueTags(s string) string {
	orig := s
	// A few passes so nested/double-wrapped values
	// (<value#h><P-106#h></value#h>) fully unwrap.
	for pass := 0; pass < 3; pass++ {
		next := valueTagRe.ReplaceAllString(s, "")
		if m := hashWrapRe.FindStringSubmatch(strings.TrimSpace(next)); m != nil {
			next = m[1]
		} else if m := identWrapRe.FindStringSubmatch(strings.TrimSpace(next)); m != nil {
			next = m[1]
		}
		if next == s {
			break
		}
		s = next
	}
	if s != orig {
		// An artifact was present; surrounding padding was part of
		// the wrapped value, not meaningful content.
		s = strings.TrimSpace(s)
	}
	return s
}

// argSchema is the subset of JSON Schema NormalizeToolArgsJSON needs:
// property types for string->number/boolean coercion.
type argSchema struct {
	Type       json.RawMessage       `json:"type"`
	Properties map[string]*argSchema `json:"properties"`
	Items      *argSchema            `json:"items"`
}

func (s *argSchema) types() []string {
	if s == nil || len(s.Type) == 0 {
		return nil
	}
	var single string
	if err := json.Unmarshal(s.Type, &single); err == nil {
		return []string{single}
	}
	var multi []string
	if err := json.Unmarshal(s.Type, &multi); err == nil {
		return multi
	}
	return nil
}

func (s *argSchema) hasType(want string) bool {
	for _, t := range s.types() {
		if t == want {
			return true
		}
	}
	return false
}

// NormalizeToolArgsJSON cleans one tool-call arguments JSON object
// before the tool executes:
//   - every string value (recursively) goes through
//     StripProviderValueTags;
//   - when schemaJSON declares a property "number"/"integer" (or
//     "boolean") but the value arrived as a string — tagged or plain
//     — it is coerced to the declared JSON type if it parses.
//
// schemaJSON may be empty (tag stripping still applies; no coercion).
// Input that is not a JSON object, or that needs no change, is
// returned byte-for-byte unchanged so audit logs and loop detection
// see stable arguments for well-formed calls.
func NormalizeToolArgsJSON(raw, schemaJSON string) string {
	trimmed := strings.TrimSpace(raw)
	// Arguments delivered as a JSON string (possibly double-encoded)
	// that contains an object are unwrapped into that object.
	unwrapped := false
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
		unwrapped = true
	}
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return raw
	}
	if unwrapped {
		var probe map[string]any
		if json.Unmarshal([]byte(trimmed), &probe) != nil || probe == nil {
			return raw
		}
	}
	var schema *argSchema
	if strings.TrimSpace(schemaJSON) != "" {
		var sc argSchema
		if err := json.Unmarshal([]byte(schemaJSON), &sc); err == nil {
			schema = &sc
		}
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return raw
	}
	changed := false
	for k, v := range obj {
		var prop *argSchema
		if schema != nil {
			prop = schema.Properties[k]
		}
		nv, ch := normalizeArgValue(v, prop)
		if ch {
			obj[k] = nv
			changed = true
		}
	}
	if !changed && !unwrapped {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return string(out)
}

func normalizeArgValue(v any, schema *argSchema) (any, bool) {
	switch val := v.(type) {
	case string:
		stripped := StripProviderValueTags(val)
		if schema != nil {
			// A stringified JSON object/array (or a single scalar where an
			// array is declared) is parsed into the declared container.
			if nv, ok := coerceContainer(stripped, schema); ok {
				nv, _ = normalizeArgValue(nv, schema)
				return nv, true
			}
			if schema.hasType("integer") || schema.hasType("number") {
				if n, ok := coerceNumber(stripped, schema.hasType("integer")); ok {
					return n, true
				}
			}
			if schema.hasType("boolean") {
				if stripped == "true" {
					return true, true
				}
				if stripped == "false" {
					return false, true
				}
			}
		}
		if stripped != val {
			return stripped, true
		}
		return v, false
	case map[string]any:
		changed := false
		for k, sub := range val {
			var prop *argSchema
			if schema != nil {
				prop = schema.Properties[k]
			}
			if nv, ch := normalizeArgValue(sub, prop); ch {
				val[k] = nv
				changed = true
			}
		}
		return val, changed
	case []any:
		changed := false
		var item *argSchema
		if schema != nil {
			item = schema.Items
		}
		for i, sub := range val {
			if nv, ch := normalizeArgValue(sub, item); ch {
				val[i] = nv
				changed = true
			}
		}
		return val, changed
	case json.Number, float64, bool:
		// A single scalar where an array is declared becomes a
		// one-element array (msg_ids: 1009 -> [1009]).
		if schema != nil && schema.hasType("array") && !schema.hasType("integer") &&
			!schema.hasType("number") && !schema.hasType("string") && !schema.hasType("boolean") {
			nv, _ := normalizeArgValue([]any{val}, schema)
			return nv, true
		}
		// A string-typed property that arrived as a number or boolean
		// (the advertised schema is lenient, so providers let it
		// through) is rendered as a string for the tool. Only when the
		// declared type is string alone: the lenient advertised schema
		// adds "string" to numeric/boolean properties too.
		if schema != nil && schema.hasType("string") && len(schema.types()) == 1 {
			switch x := val.(type) {
			case json.Number:
				return x.String(), true
			case float64:
				return strconv.FormatFloat(x, 'f', -1, 64), true
			case bool:
				return strconv.FormatBool(x), true
			}
		}
		return v, false
	default:
		return v, false
	}
}

// coerceContainer parses a string that stands for a declared array or
// object parameter:
//   - object parameter: a JSON object encoded as a string;
//   - array parameter: a JSON array encoded as a string, a JSON scalar
//     encoded as a string, or a plain scalar, which becomes a
//     one-element array (unless the plain string is not usable as the
//     declared item type).
//
// ok is false when the schema does not declare a container type or the
// string cannot be interpreted as one.
func coerceContainer(s string, schema *argSchema) (any, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil, false
	}
	if schema.hasType("object") && !schema.hasType("string") && strings.HasPrefix(t, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(t), &obj) == nil && obj != nil {
			return obj, true
		}
		return nil, false
	}
	if !schema.hasType("array") || schema.hasType("string") {
		return nil, false
	}
	if strings.HasPrefix(t, "[") {
		var arr []any
		if json.Unmarshal([]byte(t), &arr) == nil && arr != nil {
			return arr, true
		}
		return nil, false
	}
	if strings.HasPrefix(t, "{") {
		return nil, false
	}
	// Scalar: decode JSON scalars ("1009" as string stays string).
	var scalar any = t
	if json.Valid([]byte(t)) && !strings.HasPrefix(t, "\"") {
		var v any
		if json.Unmarshal([]byte(t), &v) == nil {
			scalar = v
		}
	}
	if schema.Items != nil {
		if str, ok := scalar.(string); ok {
			items := schema.Items
			if (items.hasType("integer") || items.hasType("number")) && !items.hasType("string") {
				if _, ok := coerceNumber(str, items.hasType("integer")); !ok {
					return nil, false
				}
			}
			if items.hasType("boolean") && !items.hasType("string") && str != "true" && str != "false" {
				return nil, false
			}
		}
	}
	return []any{scalar}, true
}

// coerceNumber parses a (tag-stripped) string as a JSON number for a
// schema-declared numeric property. Integer properties only accept
// integral values.
func coerceNumber(s string, integer bool) (json.Number, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if integer {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return json.Number(strconv.FormatInt(i, 10)), true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f != float64(int64(f)) {
			return "", false
		}
		return json.Number(strconv.FormatInt(int64(f), 10)), true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return "", false
	}
	// Keep the model's own spelling when it is already a valid JSON
	// number ("2.50" stays "2.50"); ParseFloat also accepts forms
	// JSON does not ("+3", ".5", "1e999" -> +Inf), so validate.
	if !json.Valid([]byte(s)) {
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), true
	}
	return json.Number(s), true
}
