package adminapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"tgagent/internal/letta"
)

func loginTestAdmin(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec, _ := doReq(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "test-password-123"}, nil)
	for _, c := range rec.Result().Cookies() {
		if c.Name == "tgagent_session" {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

func TestBlockSoftDeletePreservesVersionsAndRestore(t *testing.T) {
	srv, h := testServer(t)
	cookie := loginTestAdmin(t, h)
	srv.ensureLettaStores()

	// Create block
	b, err := srv.LettaBlocks.CreateBy(letta.Block{
		Label: "temp_notes", Value: "v1 text",
	}, "account", "acct1", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// Update once so we have 2 versions
	_, _ = srv.LettaBlocks.UpdateAdmin(b.ID, letta.Block{Label: "temp_notes", Value: "v2 text"}, "admin")

	// Delete via API
	rec, _ := doReq(t, h, "DELETE", "/api/letta/blocks/"+b.ID, nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete block status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Block should be absent from active list
	if _, err := srv.LettaBlocks.GetByID(b.ID); err != letta.ErrBlockNotFound {
		t.Fatalf("expected ErrBlockNotFound after soft delete, got %v", err)
	}
	// Versions must be preserved (v1, v2, v3 tombstone)
	vers, err := srv.LettaBlocks.ListVersions(b.ID)
	if err != nil || len(vers) < 3 {
		t.Fatalf("expected >=3 preserved versions after delete, got %d err=%v", len(vers), err)
	}
	// Edit log must contain block_delete
	logs, _ := srv.LettaBlocks.ListEditLog("", 50)
	hasDel := false
	for _, l := range logs {
		if l.BlockID == b.ID && l.Op == "block_delete" {
			hasDel = true
		}
	}
	if !hasDel {
		t.Fatalf("expected block_delete in edit log, got %+v", logs)
	}
	// Deleted list should include b.ID
	rec, _ = doReq(t, h, "GET", "/api/letta/blocks/deleted", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("list deleted status=%d", rec.Code)
	}
	var deleted []letta.Block
	_ = json.Unmarshal(rec.Body.Bytes(), &deleted)
	if len(deleted) != 1 || deleted[0].ID != b.ID {
		t.Fatalf("unexpected deleted list: %+v", deleted)
	}
	// Restore via API
	rec, _ = doReq(t, h, "POST", "/api/letta/blocks/"+b.ID+"/restore", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore block status=%d body=%s", rec.Code, rec.Body.String())
	}
	restored, err := srv.LettaBlocks.GetByID(b.ID)
	if err != nil || restored.Value != "v2 text" || len(restored.Links) != 1 {
		t.Fatalf("restored block mismatch: %+v err=%v", restored, err)
	}
}

func TestAdminMemoryEditDeleteRestoreAndSupersedeAudit(t *testing.T) {
	srv, h := testServer(t)
	cookie := loginTestAdmin(t, h)
	srv.ensureLettaStores()

	m1, err := srv.Memory.AddApproved("a1", "private", 7, "舊分支記憶", "test")
	if err != nil {
		t.Fatal(err)
	}
	m2, err := srv.Memory.AddApproved("a1", "private", 7, "新分支記憶", "test")
	if err != nil {
		t.Fatal(err)
	}

	// Update m2 via admin API
	rec, _ := doReq(t, h, "PUT", "/api/memories/"+m2.ID, map[string]any{"content": "合併後的分支記憶"}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("update memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Supersede m1 by m2 via admin API
	rec, _ = doReq(t, h, "POST", "/api/memories/"+m1.ID+"/supersede", map[string]any{"superseded_by": m2.ID}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("supersede memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	oldCheck, _ := srv.Memory.GetFull(m1.ID)
	if oldCheck.Status != "superseded" || oldCheck.SupersededBy != m2.ID {
		t.Fatalf("m1 not superseded: %+v", oldCheck)
	}
	// Delete m2 via admin API, then restore it from memory_versions!
	rec, _ = doReq(t, h, "DELETE", "/api/memories/"+m2.ID, nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete memory status=%d", rec.Code)
	}
	if _, err := srv.Memory.GetFull(m2.ID); err == nil {
		t.Fatal("m2 should be deleted")
	}
	vers, err := srv.Memory.ListMemoryVersions(m2.ID, 20)
	if err != nil || len(vers) < 3 {
		t.Fatalf("expected >=3 memory versions for m2, got %d err=%v", len(vers), err)
	}
	// Restore the deleted snapshot (vers[0] is admin_delete with "合併後的分支記憶")
	rec, _ = doReq(t, h, "POST", "/api/memories/"+m2.ID+"/restore", map[string]any{"version_id": vers[0].ID}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore memory status=%d body=%s", rec.Code, rec.Body.String())
	}
	restored, err := srv.Memory.GetFull(m2.ID)
	if err != nil || restored.Content != "合併後的分支記憶" || restored.Status != "approved" {
		t.Fatalf("restored memory mismatch: %+v err=%v", restored, err)
	}
	// Check edit log has update, supersede, delete, restore
	logs, _ := srv.LettaBlocks.ListEditLog("", 50)
	ops := map[string]bool{}
	for _, l := range logs {
		ops[l.Op] = true
	}
	for _, want := range []string{"admin_memory_update", "admin_memory_supersede", "admin_memory_delete", "admin_memory_restore"} {
		if !ops[want] {
			t.Fatalf("missing %s in edit log: %+v", want, ops)
		}
	}
}
