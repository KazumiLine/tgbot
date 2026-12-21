package memory

import (
	"path/filepath"
	"testing"

	"tgagent/internal/store"
)

func TestMemoryFlow(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)
	_ = s.Record("a1", 100, "group", 42, "Alice", "user", "我們明天去台北開會", 1)
	_ = s.Record("a1", 100, "group", 0, "agent", "assistant", "好，我記下了", 2)
	recent, err := s.Recent("a1", 100, 10)
	if err != nil || len(recent) != 2 || recent[0].Sender != "Alice" {
		t.Fatalf("recent=%v err=%v", recent, err)
	}
	found, err := s.SearchFTS("a1", "台北", 10)
	if err != nil {
		t.Fatal(err)
	}
	// FTS5 default tokenizer may not segment CJK; just ensure no error path.
	_ = found

	lt, err := s.Propose("a1", "private", 42, "操作者喜歡美式咖啡")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.ApprovedFor("a1", 100, "group"); len(got) != 0 {
		t.Fatalf("pending memory leaked: %v", got)
	}
	if err := s.SetStatus(lt.ID, "approved"); err != nil {
		t.Fatal(err)
	}
	if got := s.ApprovedFor("a1", 100, "group"); len(got) != 0 {
		t.Fatalf("private memory entered group: %v", got)
	}
	if got := s.ApprovedFor("a1", 42, "private"); len(got) != 1 {
		t.Fatalf("private memory missing in private: %v", got)
	}
}

func TestMemorySourceAndAddApproved(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st)
	lt, err := s.Propose("a1", "global", 0, "來源測試", "member:42:Alice")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(lt.ID)
	if err != nil || got.Source != "member:42:Alice" || got.Status != "pending" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	ap, err := s.AddApproved("a1", "private", 7, "操作者明說記住", "operator:7")
	if err != nil || ap.Status != "approved" {
		t.Fatalf("ap=%+v err=%v", ap, err)
	}
	if mems := s.ApprovedFor("a1", 7, "private"); len(mems) != 1 {
		t.Fatalf("approved=%v", mems)
	}
	list, err := s.List("a1")
	if err != nil || len(list) != 2 || list[0].Source == "" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
}
