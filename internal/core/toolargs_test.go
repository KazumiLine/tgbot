package core

import "testing"

// Tag shapes observed in CTRB formal1 (xKiro qwen3.8-max).
func TestStripProviderValueTagsObserved(t *testing.T) {
	cases := []struct{ in, want string }{
		{`<value#eacf6cf6>project:owner</value#eacf6cf6>`, "project:owner"},
		{`<value#eacf6cf6>team-alpha</value#eacf6cf6>`, "team-alpha"},
		{`<P-106#873222df>`, "P-106"},
		{`<products#873222df>`, "products"},
		{`<project:owner#3a1d13bd>`, "project:owner"},
		{`<task_L1#5924864d>`, "task_L1"},
		{`<{"status":"進行中","items":["蘋果","香蕉"]}#5924864d>`,
			`{"status":"進行中","items":["蘋果","香蕉"]}`},
		// Plain angle wrap without hash (f4/f5).
		{`<P-104>`, "P-104"},
		{`<products>`, "products"},
		{`<project:owner>`, "project:owner"},
		{`<config:region>`, "config:region"},
		// Numeric values wrapped as strings.
		{`<3#abcd1234>`, "3"},
		{`<value#abcd1234>2.5</value#abcd1234>`, "2.5"},
		// Nested / double wrap.
		{`<value#abcd1234><P-106#873222df></value#abcd1234>`, "P-106"},
		// Padding around a wrapped value.
		{`  <P-106#873222df>  `, "P-106"},
		// Unmatched value tag.
		{`<value#abcd1234>hello world`, "hello world"},
		// Value-tag wrapper around text with spaces.
		{`<value#abcd1234>hello world</value#abcd1234>`, "hello world"},
	}
	for _, c := range cases {
		if got := StripProviderValueTags(c.in); got != c.want {
			t.Errorf("StripProviderValueTags(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Normal content containing '#' or '<>' must survive untouched.
func TestStripProviderValueTagsPreservesNormalContent(t *testing.T) {
	cases := []string{
		"C#",
		"a < b",
		"a<b>c",
		"<3",
		`<div class="x">`,
		"</div>",
		"see <P-106#873222df> for details",
		"price #1234 today",
		"#hashtag",
		"config:region",
		"P-106",
		"<hello world>",
		"a # b < c > d",
		"<value>plain</value>",
		"<ab>", // too short to be an identifier wrap artifact
		"",
		"  padded  ",
	}
	for _, in := range cases {
		if got := StripProviderValueTags(in); got != in {
			t.Errorf("StripProviderValueTags(%q) = %q, want unchanged", in, got)
		}
	}
}

const calcSchema = `{"type":"object","properties":{` +
	`"op":{"type":"string"},"a":{"type":"number"},"b":{"type":"number"},` +
	`"qty":{"type":"integer"},"flag":{"type":"boolean"},` +
	`"key":{"type":"string"},"nested":{"type":"object","properties":{"n":{"type":"integer"}}},` +
	`"nums":{"type":"array","items":{"type":"number"}}}}`

func TestNormalizeToolArgsJSON(t *testing.T) {
	cases := []struct{ name, raw, schema, want string }{
		{
			"tagged numeric coerced",
			`{"op":"add","a":"<3#abcd1234>","b":"<value#abcd1234>4</value#abcd1234>"}`,
			calcSchema,
			`{"a":3,"b":4,"op":"add"}`,
		},
		{
			"plain numeric string coerced for integer",
			`{"qty":"3"}`,
			calcSchema,
			`{"qty":3}`,
		},
		{
			"tagged string key stripped",
			`{"key":"<project:owner#3a1d13bd>"}`,
			calcSchema,
			`{"key":"project:owner"}`,
		},
		{
			"boolean string coerced",
			`{"flag":"<true#abcd1234>"}`,
			calcSchema,
			`{"flag":true}`,
		},
		{
			"nested and array coercion",
			`{"nested":{"n":"<7#abcd1234>"},"nums":["<1.5#abcd1234>",2]}`,
			calcSchema,
			`{"nested":{"n":7},"nums":[1.5,2]}`,
		},
		{
			"well-formed args unchanged byte for byte",
			`{"op": "add", "a": 2, "b": 3}`,
			calcSchema,
			`{"op": "add", "a": 2, "b": 3}`,
		},
		{
			"non-numeric string for numeric prop left for tool validation",
			`{"a":"hello"}`,
			calcSchema,
			`{"a":"hello"}`,
		},
		{
			"fractional string for integer prop not coerced",
			`{"qty":"3.5"}`,
			calcSchema,
			`{"qty":"3.5"}`,
		},
		{
			"no schema: tags stripped, no coercion",
			`{"a":"<3#abcd1234>","key":"<P-106#873222df>"}`,
			"",
			`{"a":"3","key":"P-106"}`,
		},
		{
			"normal hash/angle content preserved",
			`{"key":"C# <3"}`,
			calcSchema,
			`{"key":"C# <3"}`,
		},
		{
			"invalid JSON unchanged",
			`{"a":`,
			calcSchema,
			`{"a":`,
		},
		{
			"non-object unchanged",
			`[1,2]`,
			calcSchema,
			`[1,2]`,
		},
		{
			"empty unchanged",
			``,
			calcSchema,
			``,
		},
	}
	for _, c := range cases {
		if got := NormalizeToolArgsJSON(c.raw, c.schema); got != c.want {
			t.Errorf("%s: NormalizeToolArgsJSON(%q) = %q, want %q", c.name, c.raw, got, c.want)
		}
	}
}
