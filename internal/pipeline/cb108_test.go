package pipeline

import "testing"

func TestParseAddresseeLabelsLenient(t *testing.T) {
	out := "```json\n{\"messages\":[{\"id\":\"1066\",\"label\":\"Discussion\",\"in_scope\":\"true\",\"already_handled\":true,\"reason\":\"x\"},{\"id\":1059,\"label\":\"open-question\",\"in_scope\":true,\"already_handled\":false}]}\n```"
	m, ok := parseAddresseeLabels(out)
	if !ok || len(m) != 2 {
		t.Fatalf("parse failed: %v %v", ok, m)
	}
	if m[1066].Label != labelDiscussion || !m[1066].InScope {
		t.Fatalf("1066: %+v", m[1066])
	}
	if !m[1059].qualifies() {
		t.Fatalf("1059 should qualify: %+v", m[1059])
	}
	if m[1066].qualifies() {
		t.Fatal("discussion must not qualify")
	}
	if _, ok := parseAddresseeLabels("reply"); ok {
		t.Fatal("garbage should not parse")
	}
	l := addresseeLabel{Label: labelOpenQuestion, InScope: true, AlreadyHandled: true}
	if l.qualifies() {
		t.Fatal("already handled open question must not qualify")
	}
}

func TestOpenQuestionOutOfScopeDoesNotQualify(t *testing.T) {
	// 922 「請問這個可以嗎?需要捲舌嗎？」: an open question, but not about the system.
	m, ok := parseAddresseeLabels(`{"messages":[{"id":922,"label":"open_question","in_scope":false,"already_handled":false,"reason":"語音錄音的提問，與系統無關"}]}`)
	if !ok {
		t.Fatal("parse failed")
	}
	if m[922].Label != labelOpenQuestion || m[922].InScope {
		t.Fatalf("922 label=%s in_scope=%v", m[922].Label, m[922].InScope)
	}
	if m[922].qualifies() {
		t.Fatal("out-of-scope open question must not be replied to")
	}
}
