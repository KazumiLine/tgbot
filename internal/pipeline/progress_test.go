package pipeline

import (
	"strings"
	"testing"
	"time"
)

func TestProgressForwarderThrottle(t *testing.T) {
	now := time.Now()
	p := &progressForwarder{now: func() time.Time { return now }}
	if !p.accept("我幫你看一下 log 跟桌台狀態") {
		t.Fatal("opening ack should be sent immediately")
	}
	if p.accept("查服務狀態中") {
		t.Fatal("update too soon should be throttled")
	}
	now = now.Add(time.Minute)
	if p.accept("我幫你看一下 log 跟桌台狀態") {
		t.Fatal("duplicate should be dropped")
	}
	if !p.accept("找到一個關鍵點，再確認一下") {
		t.Fatal("spaced update should be sent")
	}
	now = now.Add(time.Minute)
	if !p.accept("快查完了") {
		t.Fatal("second update should be sent")
	}
	now = now.Add(time.Minute)
	if p.accept("還在查") {
		t.Fatal("more than 2 updates should be dropped")
	}
	for _, bad := range []string{"", "[NO_REPLY]", "<system-reminder>x</system-reminder>", "HEARTBEAT_OK"} {
		q := &progressForwarder{now: time.Now}
		if q.accept(bad) {
			t.Fatalf("internal text %q should be dropped", bad)
		}
	}
	if !p.alreadySent("我幫你看一下 log 跟桌台狀態") || p.alreadySent("根因是 X") {
		t.Fatal("alreadySent mismatch")
	}
}

func TestAutonomyRulesInInstruction(t *testing.T) {
	env := newTestEnv(t)
	acct, _ := env.svc.LoadAccount("a1")
	inst := env.svc.buildInstruction(acct, operatorMsg("hi"), chatPolicy{})
	for _, want := range []string{"查到底、直接解決", "先驗證再開口", "短問題與長任務"} {
		if !strings.Contains(inst, want) {
			t.Fatalf("instruction missing %q", want)
		}
	}
}
