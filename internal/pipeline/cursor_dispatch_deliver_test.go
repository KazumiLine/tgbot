package pipeline

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

// Background Cursor full-result delivery (b9302de behavior restored
// for the dispatcher path).

func mkDoneCursorTask(t *testing.T, svc *Service, title, full string) *dispatch.Task {
	t.Helper()
	reg := svc.dispatchRegistry()
	stored, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindCursor, Title: title,
		Brief:        dispatch.Brief{Goal: title, DoneCriteria: "done"},
		DeliveryMode: "wake", MaxAttempts: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := reg.ClaimTask(stored.ID, 10, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	ref := svc.persistCursorFullResult(stored, full)
	done, err := reg.Transition(stored.ID, dispatch.StatusDone, dispatch.TransitionOpts{
		LeaseOwner:    claimed.LeaseOwner,
		ResultSummary: dispatch.TruncateRunes(full, dispatch.HandoffSummaryMaxRunes),
		ResultRef:     ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func cursorDeliverySvc(t *testing.T) (*Service, *fakeBridge) {
	t.Helper()
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "relayed"}, nil
	}}
	return phase2Svc(t, fr)
}

func countContainingSub(list []string, sub string) int {
	n := 0
	for _, s := range list {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func (b *fakeBridge) snapshot() ([]string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.sent...), append([]string(nil), b.docs...)
}

func TestBackgroundCursorShortResultSentInline(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	full := "短結果開始\n" + strings.Repeat("項目內容。", 500) + "\n短結果結尾標記"
	if n := len([]rune(full)); n > cursorInlineResultLimit || n < 2000 {
		t.Fatalf("fixture length %d", n)
	}
	task := mkDoneCursorTask(t, svc, "短結果", full)
	if !svc.deliverDispatchTask(task) {
		t.Fatal("deliver failed")
	}
	sent, docs := bridge.snapshot()
	if countContainingSub(sent, "短結果結尾標記") != 1 {
		t.Fatalf("full short result not sent exactly once: %d sends", countContainingSub(sent, "短結果結尾標記"))
	}
	if len(docs) != 0 {
		t.Fatalf("short result must not send a document: %v", docs)
	}
	if !svc.cursorFullResultDelivered(task.ID) {
		t.Fatal("delivery not recorded")
	}
}

func TestBackgroundCursorLongResultSentAsDocument(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	full := "長結果開始\n" + strings.Repeat("這是一段很長的分析內容。", 400) + "\n長結果結尾標記"
	if n := len([]rune(full)); n <= cursorInlineResultLimit {
		t.Fatalf("fixture length %d", n)
	}
	task := mkDoneCursorTask(t, svc, "長結果", full)
	svc.deliverDispatchTask(task)
	sent, docs := bridge.snapshot()
	if len(docs) != 1 {
		t.Fatalf("documents sent=%d want 1 (texts=%d)", len(docs), len(sent))
	}
	body, err := os.ReadFile(docs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "長結果結尾標記") || !strings.HasSuffix(docs[0], ".md") {
		t.Fatalf("document does not hold the full result: %s", docs[0])
	}
	if countContainingSub(sent, "長結果結尾標記") != 0 {
		t.Fatal("long result should go as document, not inline text")
	}
}

func TestBackgroundCursorResultFollowsMergeWindow(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "30")
	reg := svc.dispatchRegistry()
	// A running sibling keeps the merge window open.
	if _, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "兄弟任務",
		Brief: dispatch.Brief{Goal: "兄弟任務", DoneCriteria: "done"}, DeliveryMode: "wake", MaxAttempts: 2,
	}); err != nil {
		t.Fatal(err)
	}
	full := "合併結果\n" + strings.Repeat("合併內容。", 800) + "\n合併結尾標記"
	task := mkDoneCursorTask(t, svc, "合併 Cursor", full)
	svc.deliverDispatchTask(task)
	if _, docs := bridge.snapshot(); len(docs) != 0 {
		t.Fatalf("document sent before the merged report: %v", docs)
	}
	if cur, _ := reg.GetTask(task.ID); cur.DeliveredAt != "" {
		t.Fatal("task delivered inside merge window unexpectedly")
	}
	// Window elapses: heartbeat flush delivers the report and the document.
	svc.flushReportTasks([]*dispatch.Task{task})
	_, docs := bridge.snapshot()
	if len(docs) != 1 {
		t.Fatalf("documents after merge flush=%d want 1", len(docs))
	}
	// Other task joins the same batch: merged digest path.
	full2 := "第二份\n" + strings.Repeat("第二份內容。", 800) + "\n第二份結尾"
	t2 := mkDoneCursorTask(t, svc, "合併 Cursor 2", full2)
	other := mkDoneTask(t, svc, "另一件", "完成", nil)
	svc.flushReportTasks([]*dispatch.Task{t2, other})
	if _, docs = bridge.snapshot(); len(docs) != 2 {
		t.Fatalf("documents after merged digest=%d want 2", len(docs))
	}
}

func TestBackgroundCursorResultDeferredThenDelivered(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	full := "延後結果\n" + strings.Repeat("延後內容。", 800) + "\n延後結尾標記"
	task := mkDoneCursorTask(t, svc, "延後 Cursor", full)
	// Quiet hours all day: defer.
	_ = svc.Store.SetSetting("dispatch_quiet_start", "0")
	_ = svc.Store.SetSetting("dispatch_quiet_end", "24")
	svc.deliverDispatchTask(task)
	if _, docs := bridge.snapshot(); len(docs) != 0 {
		t.Fatalf("document sent while deferred: %v", docs)
	}
	svc.sweepBackgroundCursorResults()
	if _, docs := bridge.snapshot(); len(docs) != 0 {
		t.Fatalf("sweep sent document for an undelivered deferred report: %v", docs)
	}
	// Quiet hours end and the user interacts: deferred flush.
	_ = svc.Store.SetSetting("dispatch_quiet_start", "0")
	_ = svc.Store.SetSetting("dispatch_quiet_end", "0")
	svc.flushDeferredForChat("a1", 100)
	if _, docs := bridge.snapshot(); len(docs) != 1 {
		t.Fatalf("document not delivered with deferred report: %v", docs)
	}
}

func TestBackgroundCursorResultNoDuplicateAfterRecovery(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	full := "恢復結果\n" + strings.Repeat("恢復內容。", 800) + "\n恢復結尾標記"
	task := mkDoneCursorTask(t, svc, "恢復 Cursor", full)
	svc.deliverDispatchTask(task)
	if _, docs := bridge.snapshot(); len(docs) != 1 {
		t.Fatalf("initial documents=%d want 1", len(docs))
	}
	reg := svc.dispatchRegistry()
	cur, _ := reg.GetTask(task.ID)
	// Recovery / redelivery paths replay the report.
	svc.deliverDispatchTask(cur)
	svc.flushReportTasks([]*dispatch.Task{cur})
	svc.injectDispatchNotice(cur)
	svc.deliverBackgroundCursorResult(cur)
	svc.sweepBackgroundCursorResults()
	svc.ensureCursorAttachmentForHandoff(
		core.IncomingMessage{AccountID: "a1", ChatID: 100, SenderName: "subagent:" + task.ID},
		"完整結果在附件檔案裡。")
	if _, docs := bridge.snapshot(); len(docs) != 1 {
		t.Fatalf("duplicate document after recovery: %d", len(docs))
	}

	// Crash between report delivery and full-result send: the sweep
	// delivers it once, and never again.
	full2 := "補送結果\n" + strings.Repeat("補送內容。", 800) + "\n補送結尾標記"
	t2 := mkDoneCursorTask(t, svc, "補送 Cursor", full2)
	reg.MarkDelivered(t2.ID)
	svc.sweepBackgroundCursorResults()
	svc.sweepBackgroundCursorResults()
	if _, docs := bridge.snapshot(); len(docs) != 2 {
		t.Fatalf("sweep documents=%d want 2", len(docs))
	}
}

func TestBackgroundCursorAttachmentClaimDeliversMissingResult(t *testing.T) {
	svc, bridge := cursorDeliverySvc(t)
	full := "宣稱結果\n" + strings.Repeat("宣稱內容。", 800) + "\n宣稱結尾標記"
	task := mkDoneCursorTask(t, svc, "宣稱 Cursor", full)
	reg := svc.dispatchRegistry()
	reg.MarkDelivered(task.ID)
	svc.ensureCursorAttachmentForHandoff(
		core.IncomingMessage{AccountID: "a1", ChatID: 100, SenderName: "subagent:" + task.ID},
		"結果如下")
	if _, docs := bridge.snapshot(); len(docs) != 1 {
		t.Fatalf("claimed attachment not delivered: %d", len(docs))
	}
}
