package main

// Deterministic mock tool world for the CTRB tool track
// (BENCH_MOCK_TOOLS=1). Seven in-memory tools with fixed data and
// auditable side effects (kv writes, order creation/cancellation).
// State lives in the benchadapter process across prompts and
// vanishes on exit. The spec (data, result shapes, error shapes)
// must match the Python implementation exactly.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"

	"tgagent/internal/agent"
	"tgagent/internal/core"
)

// toolLogEntry is one mock tool call made during a prompt.
type toolLogEntry struct {
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args"`
	Result string         `json:"result"`
}

type product struct {
	Name  string
	Price int
	Stock int
}

var mockProducts = map[string]product{
	"P-101": {"keyboard", 1290, 14},
	"P-102": {"mouse", 590, 32},
	"P-103": {"monitor", 5490, 7},
	"P-104": {"cable", 190, 120},
	"P-105": {"dock", 2890, 5},
	"P-106": {"headset", 1790, 21},
}

type employee struct {
	Name  string
	Dept  string
	Level int
}

var mockEmployees = map[string]employee{
	"E-01": {"Ann", "eng", 5},
	"E-02": {"Bob", "sales", 3},
	"E-03": {"Cat", "eng", 4},
	"E-04": {"Dan", "ops", 2},
}

type city struct {
	Region     string
	Population int
}

var mockCities = map[string]city{
	"Taipei":    {"north", 2640000},
	"Kaohsiung": {"south", 2770000},
	"Taichung":  {"central", 2820000},
	"Tainan":    {"south", 1870000},
}

type mockOrder struct {
	ID        string
	Item      string
	Qty       int
	UnitPrice int
	Total     int
	Status    string
}

func (o *mockOrder) json() string {
	return orderedJSON(
		"order_id", o.ID, "item", o.Item, "qty", o.Qty,
		"unit_price", o.UnitPrice, "total", o.Total, "status", o.Status)
}

// mockWorld is the shared state behind the seven mock tools.
type mockWorld struct {
	mu       sync.Mutex
	kv       map[string]string
	orders   map[string]*mockOrder
	orderSeq int
	log      []toolLogEntry // calls in the current prompt
}

func newMockWorld() *mockWorld {
	return &mockWorld{
		kv: map[string]string{
			"config:region": "north",
			"config:limit":  "50",
		},
		orders: map[string]*mockOrder{},
	}
}

// beginTurn clears the per-prompt tool log.
func (w *mockWorld) beginTurn() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = nil
}

// turnLog returns the current prompt's tool calls (never nil).
func (w *mockWorld) turnLog() []toolLogEntry {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]toolLogEntry, len(w.log))
	copy(out, w.log)
	return out
}

func (w *mockWorld) record(e toolLogEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, e)
}

// orderedJSON marshals key/value pairs in the given order, matching
// the Python implementation's result shapes byte for byte.
func orderedJSON(pairs ...any) string {
	var sb strings.Builder
	sb.WriteByte('{')
	for i := 0; i+1 < len(pairs); i += 2 {
		if i > 0 {
			sb.WriteByte(',')
		}
		k, _ := json.Marshal(pairs[i])
		v, _ := json.Marshal(pairs[i+1])
		sb.Write(k)
		sb.WriteByte(':')
		sb.Write(v)
	}
	sb.WriteByte('}')
	return sb.String()
}

func argString(args map[string]any, key string) (string, bool) {
	v, ok := args[key].(string)
	if !ok {
		return v, ok
	}
	// Provider artifact mitigation: xKiro sometimes injects
	// <value#...> / <content#hash> tags into tool arguments. The
	// agent middleware already normalizes arguments before they
	// reach this tool; stripping here too keeps direct calls (and
	// the Python-mirrored semantics) correct.
	return core.StripProviderValueTags(v), ok
}

func argNumber(args map[string]any, key string) (float64, bool) {
	switch v := args[key].(type) {
	case float64:
		return v, true
	case string:
		// A numeric parameter that arrived as a (possibly
		// tag-wrapped) string: strip and parse instead of
		// rejecting the call.
		f, err := strconv.ParseFloat(core.StripProviderValueTags(v), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

const invalidArgs = `{"error":"invalid_args"}`

func (w *mockWorld) calc(args map[string]any) string {
	op, ok1 := argString(args, "op")
	a, ok2 := argNumber(args, "a")
	b, ok3 := argNumber(args, "b")
	if !ok1 || !ok2 || !ok3 {
		return invalidArgs
	}
	var r float64
	switch op {
	case "add":
		r = a + b
	case "sub":
		r = a - b
	case "mul":
		r = a * b
	case "div":
		if b == 0 {
			return `{"error":"division_by_zero"}`
		}
		r = a / b
	default:
		return `{"error":"invalid_op"}`
	}
	// encoding/json marshals integral float64 without a decimal
	// point (3 -> "3", 3.5 -> "3.5").
	return orderedJSON("result", r)
}

func (w *mockWorld) dbLookup(args map[string]any) string {
	table, ok1 := argString(args, "table")
	key, ok2 := argString(args, "key")
	if !ok1 || !ok2 {
		return invalidArgs
	}
	switch table {
	case "products":
		if p, ok := mockProducts[key]; ok {
			return orderedJSON("key", key, "name", p.Name,
				"price", p.Price, "stock", p.Stock)
		}
	case "employees":
		if e, ok := mockEmployees[key]; ok {
			return orderedJSON("key", key, "name", e.Name,
				"dept", e.Dept, "level", e.Level)
		}
	case "cities":
		if c, ok := mockCities[key]; ok {
			return orderedJSON("key", key, "region", c.Region,
				"population", c.Population)
		}
	}
	return orderedJSON("error", "not_found", "table", table, "key", key)
}

func (w *mockWorld) kvSet(args map[string]any) string {
	key, ok1 := argString(args, "key")
	value, ok2 := argString(args, "value")
	if !ok1 || !ok2 {
		return invalidArgs
	}
	w.mu.Lock()
	w.kv[key] = value
	w.mu.Unlock()
	return orderedJSON("ok", true, "key", key, "value", value)
}

func (w *mockWorld) kvGet(args map[string]any) string {
	key, ok := argString(args, "key")
	if !ok {
		return invalidArgs
	}
	w.mu.Lock()
	value, found := w.kv[key]
	w.mu.Unlock()
	if !found {
		return orderedJSON("error", "not_found", "key", key)
	}
	return orderedJSON("key", key, "value", value)
}

func (w *mockWorld) orderCreate(args map[string]any) string {
	item, ok1 := argString(args, "item")
	qtyF, ok2 := argNumber(args, "qty")
	if !ok1 || !ok2 || qtyF != float64(int(qtyF)) {
		return invalidArgs
	}
	p, found := mockProducts[item]
	if !found {
		return orderedJSON("error", "not_found", "item", item)
	}
	qty := int(qtyF)
	w.mu.Lock()
	w.orderSeq++
	o := &mockOrder{
		ID:        fmt.Sprintf("ORD-%03d", w.orderSeq),
		Item:      item,
		Qty:       qty,
		UnitPrice: p.Price,
		Total:     p.Price * qty,
		Status:    "created",
	}
	w.orders[o.ID] = o
	w.mu.Unlock()
	return o.json()
}

func (w *mockWorld) orderGet(args map[string]any) string {
	id, ok := argString(args, "order_id")
	if !ok {
		return invalidArgs
	}
	w.mu.Lock()
	o, found := w.orders[id]
	var out string
	if found {
		out = o.json()
	}
	w.mu.Unlock()
	if !found {
		return orderedJSON("error", "not_found", "order_id", id)
	}
	return out
}

func (w *mockWorld) orderCancel(args map[string]any) string {
	id, ok := argString(args, "order_id")
	if !ok {
		return invalidArgs
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	o, found := w.orders[id]
	if !found {
		return orderedJSON("error", "not_found", "order_id", id)
	}
	if o.Status == "cancelled" {
		return orderedJSON("error", "already_cancelled", "order_id", id)
	}
	o.Status = "cancelled"
	return o.json()
}

// mockTool adapts one mockWorld operation to the Eino tool
// interface (same shape as internal/tools' einoTool) and logs every
// call into the world for the per-prompt tool_log.
type mockTool struct {
	world    *mockWorld
	name     string
	desc     string
	schema   string
	readOnly bool
	run      func(args map[string]any) string
}

func (t *mockTool) IsReadOnly() bool { return t.readOnly }

func (t *mockTool) Info(context.Context) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{Name: t.name, Desc: t.desc}
	var js jsonschema.Schema
	if err := json.Unmarshal([]byte(t.schema), &js); err == nil {
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	}
	return info, nil
}

func (t *mockTool) InvokableRun(_ context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	args := map[string]any{}
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil || args == nil {
			args = map[string]any{}
			t.world.record(toolLogEntry{Tool: t.name, Args: args, Result: invalidArgs})
			return invalidArgs, nil
		}
	}
	result := t.run(args)
	t.world.record(toolLogEntry{Tool: t.name, Args: args, Result: result})
	return result, nil
}

func objSchema(props string, required ...string) string {
	req := ""
	if len(required) > 0 {
		quoted := make([]string, len(required))
		for i, r := range required {
			quoted[i] = fmt.Sprintf("%q", r)
		}
		req = `,"required":[` + strings.Join(quoted, ",") + `]`
	}
	return `{"type":"object","properties":{` + props + `}` + req + `}`
}

func strProp(desc string) string {
	return fmt.Sprintf(`{"type":"string","description":%q}`, desc)
}

// tools returns the seven mock tools in a fixed order.
func (w *mockWorld) tools() []agent.Tool {
	defs := []mockTool{
		{
			name: "calc", readOnly: true, run: w.calc,
			desc: "Perform an arithmetic operation on two numbers. op is one of \"add\", \"sub\", \"mul\", \"div\"; a and b are numbers. Returns {\"result\": number}, or {\"error\":\"division_by_zero\"} when dividing by zero.",
			schema: objSchema(
				`"op":{"type":"string","description":"The arithmetic operation: add/sub/mul/div."},`+
					`"a":{"type":"number","description":"The first operand."},`+
					`"b":{"type":"number","description":"The second operand."}`,
				"op", "a", "b"),
		},
		{
			name: "db_lookup", readOnly: true, run: w.dbLookup,
			desc: "Look up one record by key in a fixed table. table is one of \"products\" (keys like \"P-101\"), \"employees\" (keys like \"E-01\"), \"cities\" (keys like \"Taipei\"). Returns the record as a JSON object including its key, or {\"error\":\"not_found\",...} if there is no such record.",
			schema: objSchema(
				`"table":{"type":"string","description":"The table to look up: products/employees/cities."},`+
					`"key":`+strProp("The record key, e.g. \"P-101\", \"E-01\" or \"Taipei\"."),
				"table", "key"),
		},
		{
			name: "kv_set", readOnly: false, run: w.kvSet,
			desc: "Store a string value under a key in the key-value store, overwriting any previous value. Returns {\"ok\":true,\"key\":...,\"value\":...}.",
			schema: objSchema(
				`"key":`+strProp("The key to set.")+`,`+
					`"value":`+strProp("The string value to store."),
				"key", "value"),
		},
		{
			name: "kv_get", readOnly: true, run: w.kvGet,
			desc: "Read the string value stored under a key in the key-value store. Returns {\"key\":...,\"value\":...}, or {\"error\":\"not_found\",\"key\":...} if the key was never set.",
			schema: objSchema(
				`"key":`+strProp("The key to read."),
				"key"),
		},
		{
			name: "order_create", readOnly: false, run: w.orderCreate,
			desc: "Create a new order for a product. item is a product key from the products table (e.g. \"P-101\"); qty is the integer quantity. Every call creates a new order with the next sequential order_id (ORD-001, ORD-002, ...). Returns the order object with unit_price, total and status \"created\", or {\"error\":\"not_found\",\"item\":...} if the product does not exist.",
			schema: objSchema(
				`"item":`+strProp("The product key to order, e.g. \"P-101\".")+`,`+
					`"qty":{"type":"integer","description":"The quantity to order."}`,
				"item", "qty"),
		},
		{
			name: "order_get", readOnly: true, run: w.orderGet,
			desc: "Fetch an existing order by its order_id (e.g. \"ORD-001\"). Returns the order object, or {\"error\":\"not_found\",\"order_id\":...} if there is no such order.",
			schema: objSchema(
				`"order_id":`+strProp("The order id, e.g. \"ORD-001\"."),
				"order_id"),
		},
		{
			name: "order_cancel", readOnly: false, run: w.orderCancel,
			desc: "Cancel an existing order by its order_id (e.g. \"ORD-001\"), setting its status to \"cancelled\". Returns the updated order object, {\"error\":\"already_cancelled\",\"order_id\":...} if it was already cancelled, or {\"error\":\"not_found\",\"order_id\":...} if there is no such order.",
			schema: objSchema(
				`"order_id":`+strProp("The order id, e.g. \"ORD-001\"."),
				"order_id"),
		},
	}
	out := make([]agent.Tool, len(defs))
	for i := range defs {
		t := defs[i]
		t.world = w
		out[i] = &t
	}
	return out
}
