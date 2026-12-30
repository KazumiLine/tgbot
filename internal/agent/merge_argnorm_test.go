package agent

import (
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
)

// Merge of main into the feature branch: the single normalization path
// (core.NormalizeToolArgsJSON, run in the tool middleware before G3
// field validation) must keep the feature branch guarantees that
// string-encoded argument objects are unwrapped and that a number sent
// for a string parameter is rendered as a string.
func TestToolArgsStringEncodedAndNumberForStringNormalized(t *testing.T) {
	cases := []struct {
		name string
		args string
		want []string
	}{
		{"string-encoded object", "\"{\\\"a\\\": \\\"3\\\", \\\"key\\\": \\\"x\\\"}\"", []string{"\"a\":3", "\"key\":\"x\""}},
		{"number for string param", "{\"a\":3,\"key\":42}", []string{"\"a\":3", "\"key\":\"42\""}},
		{"tagged numeric string inside string-encoded object", "\"{\\\"a\\\":\\\"<3#abcd1234>\\\",\\\"key\\\":\\\"k\\\"}\"", []string{"\"a\":3"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calc := &calcTool{}
			fake := &fakeModel{script: func(call int, w http.ResponseWriter) {
				if call == 1 {
					writeCalcCall(w, c.args)
					return
				}
				writeAssistantText(w, "done")
			}}
			res, err := runWithFake(t, fake.server(t), []tool.BaseTool{calc})
			if err != nil {
				t.Fatal(err)
			}
			if res.Text != "done" {
				t.Fatalf("text=%q", res.Text)
			}
			if len(calc.received) != 1 {
				t.Fatalf("calc received %v", calc.received)
			}
			got := calc.received[0]
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Fatalf("args not normalized: %s (want %s)", got, w)
				}
			}
		})
	}
}
