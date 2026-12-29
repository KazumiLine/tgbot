package agent

import "testing"

func TestSaysWillDelegate(t *testing.T) {
	for _, s := range []string{"我準備把這段交給 Cursor 修改。", "再交給 Cursor 修", "我要給cursor修", "已經交給 Cursor 了"} {
		if !SaysWillDelegate(s) {
			t.Errorf("want delegate: %q", s)
		}
	}
	for _, s := range []string{"這次還沒交給 Cursor", "沒有交給 Cursor", "今天天氣不錯", "我查了 log"} {
		if SaysWillDelegate(s) {
			t.Errorf("want no delegate: %q", s)
		}
	}
}
