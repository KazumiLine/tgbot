package core

import "testing"

func TestSanitizeOutgoingText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "改好了，還沒部署", "改好了，還沒部署"},
		{"paired think", "<think>let me check</think>好，我看一下", "好，我看一下"},
		{"paired multiline", "<think>\nline 1\nline 2\n</think>\n\n部署好了", "部署好了"},
		{"multiple blocks", "<think>a</think>第一段<THINK>b</THINK>\n第二段", "第一段\n第二段"},
		{"unclosed think", "查完了<think>forgot to close this reasoning", "查完了"},
		{"only unclosed think", "<think>pure reasoning never closed", ""},
		{"thinking tag", "<thinking>internal plan</thinking>處理完成", "處理完成"},
		{"unclosed thinking", "結果如下\n<THINKING>secret chain", "結果如下"},
		{"stray close tag", "已完成</think>", "已完成"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeOutgoingText(tc.in); got != tc.want {
				t.Fatalf("SanitizeOutgoingText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestExtractInnerThoughts(t *testing.T) {
	r, c := ExtractInnerThoughts("<think>step 1</think>回覆內容<think>unclosed step 2", "provider thought")
	if c != "回覆內容" {
		t.Fatalf("cleaned = %q, want 回覆內容", c)
	}
	wantR := "provider thought\n\nstep 1\n\nunclosed step 2"
	if r != wantR {
		t.Fatalf("reasoning = %q, want %q", r, wantR)
	}
}
