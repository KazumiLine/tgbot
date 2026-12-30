package pipeline

import (
	"context"
	"os"
	"strings"
	"testing"

	"tgagent/internal/agent"
	"tgagent/internal/tools"
)

func TestCursorLongResultSentAsDocument(t *testing.T) {
	env := newTestEnv(t)
	deps := &tools.Deps{Store: env.st, Memory: env.svc.Memory, ToolThreshold: 1000, DataDir: t.TempDir() + "/data"}
	env.svc.ToolsDeps = func(string) *tools.Deps { return deps }
	long := "完整分析開始\n" + strings.Repeat("問題項目：這是一段很長的分析內容。\n", 300) + "完整分析結束 UNIQUE_END_MARKER\n需要我先把這些結果發給你確認嗎？"
	cursorOutcomeTestHook = func(runID string) { deps.NoteCursorOutcomeForTest(runID, long, "") }
	defer func() { cursorOutcomeTestHook = nil }()
	env.runner.genFunc = func(system, user string) (string, error) {
		if strings.Contains(system, "整理成簡短回覆") {
			return "分析完成：12 個問題。需要我先把這些結果發給你確認嗎？", nil
		}
		return "{}", nil
	}
	env.runner.runFunc = func(call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "模型摘要", ToolCalls: 1}, nil
	}
	acct, _ := env.svc.LoadAccount("a1")
	msg := operatorMsg("請幫我確認檔案")
	msg.MsgID = 11
	if _, err := env.svc.runAgent(context.Background(), acct, mustProfile(t, env), msg, chatPolicy{Found: true, Accepted: true}, runOptions{initiator: "operator"}); err != nil {
		t.Fatal(err)
	}
	j := env.bridge.joined()
	if strings.Contains(j, "發給你確認嗎") || strings.Contains(j, "需要我") {
		t.Fatalf("reply still asks whether to send: %q", j)
	}
	if !strings.Contains(j, "完整結果在附件檔案裡") {
		t.Fatalf("summary does not point at the attachment: %q", j)
	}
	env.bridge.mu.Lock()
	docs := append([]string(nil), env.bridge.docs...)
	env.bridge.mu.Unlock()
	if len(docs) != 1 {
		t.Fatalf("expected one result document, got %v", docs)
	}
	body, err := os.ReadFile(docs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "UNIQUE_END_MARKER") || !strings.HasSuffix(docs[0], ".md") {
		t.Fatalf("document does not contain the full result: %s", docs[0])
	}
}

func TestCursorAttachmentClaimWithoutDocumentSendsFull(t *testing.T) {
	d := &cursorDelivery{full: "完整內容 ABC", text: "結果如下", sendDoc: true, docSent: false}
	fixed, changed := enforceCursorAttachmentClaim(d.text, d)
	if !changed {
		t.Fatal("claim of attachment was not detected")
	}
	_ = fixed
	if got := cursorDeliveryFallbackText(d); !strings.Contains(got, "完整內容 ABC") {
		t.Fatalf("fallback missing full result: %q", got)
	}
	inline := &cursorDelivery{full: "完整內容 XYZ", text: "結果如下："}
	got, changed := enforceCursorAttachmentClaim(inline.text, inline)
	if !changed || !strings.Contains(got, "完整內容 XYZ") {
		t.Fatalf("inline claim not backed by full result: %q", got)
	}
}

func TestStripCursorSendQuestion(t *testing.T) {
	got := stripCursorSendQuestion("分析完成。需要我先把這些結果發給你確認嗎？")
	if strings.Contains(got, "嗎") || !strings.Contains(got, "分析完成") {
		t.Fatalf("question not stripped: %q", got)
	}
}
