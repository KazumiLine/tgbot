package memory

import (
	"errors"
	"path/filepath"
	"testing"

	"tgagent/internal/store"
)

func newTestMemory(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st)
}

func sp(s string) *string { return &s }

func TestPeopleCRUD(t *testing.T) {
	s := newTestMemory(t)
	p, err := s.UpsertPerson("a1", 42, PersonPatch{DisplayName: sp("Alice"), Username: sp("@Alice_TG"),
		Role: sp("代理"), TrustLevel: sp("trusted"), PublicNotes: sp("台北代理"), PrivateNotes: sp("SECRET-欠款")}, "operator:1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Username != "Alice_TG" || p.Role != "代理" || p.TrustLevel != "trusted" || p.Source != "operator:1" {
		t.Fatalf("created=%+v", p)
	}
	// partial update keeps other curated fields
	p, err = s.UpsertPerson("a1", 42, PersonPatch{Role: sp("客戶")}, "admin_ui")
	if err != nil || p.Role != "客戶" || p.PrivateNotes != "SECRET-欠款" || p.DisplayName != "Alice" || p.Source != "admin_ui" {
		t.Fatalf("partial=%+v err=%v", p, err)
	}
	if _, err := s.UpsertPerson("a1", 42, PersonPatch{TrustLevel: sp("root")}, "x"); err == nil {
		t.Fatal("invalid trust level accepted")
	}
	if _, err := s.UpsertPerson("a1", 0, PersonPatch{}, "x"); err == nil {
		t.Fatal("zero id accepted")
	}
	// defaults
	p, _ = s.UpsertPerson("a1", 43, PersonPatch{DisplayName: sp("Bob")}, "admin_ui")
	if p.TrustLevel != "normal" {
		t.Fatalf("default trust=%q", p.TrustLevel)
	}
	// account isolation
	if _, err := s.GetPerson("a2", 42); !errors.Is(err, ErrPersonNotFound) {
		t.Fatalf("cross-account leak err=%v", err)
	}
	// find by username / name
	if got, _ := s.FindPeople("a1", "@alice_tg"); len(got) != 1 || got[0].TGUserID != 42 {
		t.Fatalf("find username=%+v", got)
	}
	if got, _ := s.FindPeople("a1", "Bo"); len(got) != 1 || got[0].TGUserID != 43 {
		t.Fatalf("find name=%+v", got)
	}
	// list filters
	if got, _ := s.ListPeople("a1", "客戶", "", false); len(got) != 1 || got[0].TGUserID != 42 {
		t.Fatalf("role filter=%+v", got)
	}
	if got, _ := s.ListPeople("a1", "", "SECRET", false); len(got) != 0 {
		t.Fatalf("private notes searchable without permission: %+v", got)
	}
	if got, _ := s.ListPeople("a1", "", "SECRET", true); len(got) != 1 {
		t.Fatalf("private search=%+v", got)
	}
	if got, _ := s.ListPeople("a1", "", "台北", false); len(got) != 1 {
		t.Fatalf("public search=%+v", got)
	}
	if got, _ := s.ListPeople("a1", "", "", false); len(got) != 2 {
		t.Fatalf("list all=%+v", got)
	}
	if err := s.DeletePerson("a1", 42); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePerson("a1", 42); !errors.Is(err, ErrPersonNotFound) {
		t.Fatalf("second delete err=%v", err)
	}
}

func TestTouchPersonSeenNonDestructive(t *testing.T) {
	s := newTestMemory(t)
	if _, err := s.UpsertPerson("a1", 7, PersonPatch{DisplayName: sp("Old"), Role: sp("老闆"),
		TrustLevel: sp("owner"), PublicNotes: sp("pub"), PrivateNotes: sp("priv")}, "operator:7"); err != nil {
		t.Fatal(err)
	}
	before, _ := s.GetPerson("a1", 7)
	if err := s.TouchPersonSeen("a1", 7, "New Name", "newuser"); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetPerson("a1", 7)
	if after.Role != "老闆" || after.TrustLevel != "owner" || after.PublicNotes != "pub" ||
		after.PrivateNotes != "priv" || after.Source != "operator:7" || after.FirstSeenAt != before.FirstSeenAt {
		t.Fatalf("touch overwrote curated fields: before=%+v after=%+v", before, after)
	}
	if after.DisplayName != "New Name" || after.Username != "newuser" || after.LastSeenAt == "" {
		t.Fatalf("touch did not refresh seen fields: %+v", after)
	}
	// empty name/username must not blank existing values
	_ = s.TouchPersonSeen("a1", 7, "", "")
	after, _ = s.GetPerson("a1", 7)
	if after.DisplayName != "New Name" || after.Username != "newuser" {
		t.Fatalf("empty touch blanked fields: %+v", after)
	}
	// first sight creates auto_seen row
	_ = s.TouchPersonSeen("a1", 8, "Carol", "")
	c, err := s.GetPerson("a1", 8)
	if err != nil || c.Source != "auto_seen" || c.TrustLevel != "normal" || c.FirstSeenAt == "" {
		t.Fatalf("auto=%+v err=%v", c, err)
	}
	// zero id ignored
	_ = s.TouchPersonSeen("a1", 0, "x", "")
	if got, _ := s.ListPeople("a1", "", "", false); len(got) != 2 {
		t.Fatalf("unexpected rows=%+v", got)
	}
}

func TestPersonRedact(t *testing.T) {
	p := Person{PrivateNotes: "x", PublicNotes: "y"}
	if p.Redact(false).PrivateNotes != "" || p.Redact(true).PrivateNotes != "x" || p.PrivateNotes != "x" {
		t.Fatal("redact broken")
	}
}
