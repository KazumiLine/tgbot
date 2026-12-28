package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"tgagent/internal/core"
)

func TestMaskResultUTF8ChineseAndJSONSummary(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st}

	// 5000 multi-byte Chinese runes (> maskThreshold 4000).
	chinese := strings.Repeat("繁體中文測試資料一二", 500)
	if utf8.RuneCountInString(chinese) != 5000 {
		t.Fatalf("unexpected rune count: %d", utf8.RuneCountInString(chinese))
	}
	spec := Spec{Name: "cjk_tool", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return chinese, nil
	}}
	out, err := Execute(context.Background(), d, operatorTC, spec, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(out) {
		t.Fatal("masked Chinese output contains invalid UTF-8 bytes")
	}
	if !strings.Contains(out, "result_id=") || !strings.Contains(out, "pattern=") || !strings.Contains(out, "offset/limit") {
		t.Fatalf("masked footer missing slicing/grep guidance: %s", out[len(out)-250:])
	}
	if !strings.Contains(out, "共 5000 字元") {
		t.Fatalf("expected rune count summary, got: %s", out[len(out)-250:])
	}

	// Verify JSON object structural summary.
	bigObj := fmt.Sprintf("{\"alpha\":%q,\"beta\":123,\"gamma\":true}", strings.Repeat("a", 4500))
	specJSON := Spec{Name: "json_obj_tool", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return bigObj, nil
	}}
	outObj, err := Execute(context.Background(), d, operatorTC, specJSON, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outObj, "JSON object(3 keys: alpha, beta, gamma)") {
		t.Fatalf("expected JSON object summary, got tail: %s", outObj[len(outObj)-250:])
	}

	// Verify JSON array structural summary.
	items := make([]string, 300)
	for i := range items {
		items[i] = fmt.Sprintf("{\"id\":%d,\"msg\":\"row-%03d-padding\"}", i, i)
	}
	bigArr := "[" + strings.Join(items, ",") + "]"
	specArr := Spec{Name: "json_arr_tool", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return bigArr, nil
	}}
	outArr, err := Execute(context.Background(), d, operatorTC, specArr, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outArr, "JSON array(300 items)") {
		t.Fatalf("expected JSON array summary, got tail: %s", outArr[len(outArr)-250:])
	}
}

func TestToolResultReadGrepAndPagination(t *testing.T) {
	st := testStore(t)
	d := &Deps{Store: st}

	var lines []string
	for i := 1; i <= 300; i++ {
		if i == 120 {
			lines = append(lines, "第120行：CRITICAL 資料庫連線逾時 timeout=30s")
		} else if i == 250 {
			lines = append(lines, "第250行：critical worker restarted")
		} else {
			lines = append(lines, fmt.Sprintf("第%03d行：正常運作紀錄 padding-content-abcdefg", i))
		}
	}
	full := strings.Join(lines, "\n")
	spec := Spec{Name: "log_dump", Category: CatChat, Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
		return full, nil
	}}
	masked, err := Execute(context.Background(), d, operatorTC, spec, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("result_id=(\\d+)").FindStringSubmatch(masked)
	if m == nil {
		t.Fatalf("no result_id in masked output: %s", masked)
	}
	id, _ := strconv.ParseInt(m[1], 10, 64)

	// 1. Pattern grep (case-insensitive) with 1-based line numbers & context.
	grepped, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"pattern\":\"critical\"}", id)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(grepped, "120: 第120行：CRITICAL") || !strings.Contains(grepped, "250: 第250行：critical") {
		t.Fatalf("grep missing expected matching lines: %s", grepped)
	}
	if !strings.Contains(grepped, "119- ") || !strings.Contains(grepped, "121- ") {
		t.Fatalf("grep missing context lines: %s", grepped)
	}

	// 2. Invalid regex falls back to literal substring without error.
	badRe, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"pattern\":\"[unclosed\"}", id)))
	if err != nil || !strings.Contains(badRe, "matched 0 lines") {
		t.Fatalf("expected graceful 0-match on invalid regex, got err=%v out=%q", err, badRe)
	}

	// 3. Rune-safe offset/limit pagination.
	page1, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"offset\":0,\"limit\":1000}", id)))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(page1) || !strings.Contains(page1, "offset=1000") {
		t.Fatalf("page1 invalid or missing next offset hint: %s", page1[len(page1)-150:])
	}

	page2, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"offset\":1000,\"limit\":1000}", id)))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(page2) || !strings.Contains(page2, "第 1000-2000 字元") {
		t.Fatalf("page2 invalid or wrong range: %s", page2[len(page2)-150:])
	}

	// 4. Out-of-bounds offset.
	oob, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"offset\":999999}", id)))
	if err != nil || !strings.Contains(oob, "超出結果長度") {
		t.Fatalf("expected out-of-bounds message, got err=%v out=%q", err, oob)
	}

	// 5. Hard cap at toolResultMaxLimit (16000) when caller requests huge limit.
	huge := strings.Repeat("字", 20000)
	res, err := st.DB().Exec("INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at) VALUES(?,?,?,?,?,?)",
		operatorTC.AccountID, operatorTC.RunID, "huge", "{}", huge, "2026-12-28T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	hugeID, _ := res.LastInsertId()
	capped, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d,\"limit\":50000}", hugeID)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capped, "第 0-16000 字元（共 20000 字元）") {
		t.Fatalf("expected hard cap at 16000 runes, got tail: %s", capped[len(capped)-150:])
	}

	// 6. Small stored result (<= default limit) returns exact text with no footer.
	small := "短結果測試內容"
	res2, err := st.DB().Exec("INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at) VALUES(?,?,?,?,?,?)",
		operatorTC.AccountID, operatorTC.RunID, "small", "{}", small, "2026-12-28T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	smallID, _ := res2.LastInsertId()
	gotSmall, err := Execute(context.Background(), d, operatorTC, specByName(t, "tool_result_read"),
		json.RawMessage(fmt.Sprintf("{\"result_id\":%d}", smallID)))
	if err != nil || gotSmall != small {
		t.Fatalf("expected exact small result %q, got %q (err=%v)", small, gotSmall, err)
	}
}
