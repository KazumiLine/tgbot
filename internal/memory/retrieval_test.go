package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"tgagent/internal/store"
)

func openTest(t *testing.T) (*store.Store, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "t.db")
	st, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, p
}

func TestRetrievalMigrationIdempotentAndPinsOperatorMemories(t *testing.T) {
	st, p := openTest(t)
	_ = New(st)
	// Simulate a pre-existing DB without the new columns.
	for _, c := range []string{"pinned", "replaces_id", "superseded_by"} {
		if _, err := st.DB().Exec(`ALTER TABLE memories DROP COLUMN ` + c); err != nil {
			t.Fatal(err)
		}
	}
	now := store.Now()
	_, _ = st.DB().Exec(`INSERT INTO memories(id,account_id,scope,content,status,source,created_at) VALUES
		('m1','a1','private','記住的規則','approved','operator:7',?),('m2','a1','private','學到的事','approved','learning:operator:7',?)`, now, now)
	st.Close()

	st2, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	s := New(st2)
	m1, _ := s.GetFull("m1")
	m2, _ := s.GetFull("m2")
	if !m1.Pinned || m2.Pinned {
		t.Fatalf("pinned m1=%v m2=%v", m1.Pinned, m2.Pinned)
	}
	// Unpin, then re-run migrations: must not re-pin.
	_ = s.SetPinned("m1", false)
	_ = New(st2)
	if err := st2.DB().QueryRow(`SELECT 1`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	m1, _ = s.GetFull("m1")
	if m1.Pinned {
		t.Fatal("migration re-pinned an unpinned memory")
	}
	var n int
	_ = st2.DB().QueryRow(`SELECT COUNT(*) FROM memory_vectors`).Scan(&n)
}

func TestApproveSupersedeAndStaleTarget(t *testing.T) {
	st, _ := openTest(t)
	s := New(st)
	old, _ := s.AddApproved("a1", "private", 7, "部署在舊主機", "operator:7")
	p, _ := s.ProposeReplacing("a1", "private", 7, "部署在新主機", "learning:operator:7", old.ID)
	sup, err := s.ApproveMemory(p.ID)
	if err != nil || !sup {
		t.Fatalf("approve supersede: %v %v", sup, err)
	}
	o, _ := s.GetFull(old.ID)
	n, _ := s.GetFull(p.ID)
	if o.Status != "superseded" || o.SupersededBy != p.ID || n.Status != "approved" {
		t.Fatalf("old=%+v new=%+v", o, n)
	}
	for _, m := range s.ApprovedFor("a1", 7, "private") {
		if m == "部署在舊主機" {
			t.Fatal("superseded memory still injected")
		}
	}
	// Reject path: old stays approved.
	old2, _ := s.AddApproved("a1", "private", 7, "A", "operator:7")
	p2, _ := s.ProposeReplacing("a1", "private", 7, "B", "learning:operator:7", old2.ID)
	_ = s.SetStatus(p2.ID, "rejected")
	if o2, _ := s.GetFull(old2.ID); o2.Status != "approved" {
		t.Fatal("reject changed old memory")
	}
	// Stale target: old already rejected -> new approved, nothing superseded.
	old3, _ := s.AddApproved("a1", "private", 7, "C", "operator:7")
	p3, _ := s.ProposeReplacing("a1", "private", 7, "D", "learning:operator:7", old3.ID)
	_ = s.SetStatus(old3.ID, "rejected")
	sup, err = s.ApproveMemory(p3.ID)
	if err != nil || sup {
		t.Fatalf("stale target: sup=%v err=%v", sup, err)
	}
	if n3, _ := s.GetFull(p3.ID); n3.Status != "approved" {
		t.Fatal("new not approved")
	}
}

func TestKeywordTwoCharChineseAndScope(t *testing.T) {
	st, _ := openTest(t)
	s := New(st)
	_ = st.SetSetting("memory_embedding_provider", "off")
	_, _ = s.AddApproved("a1", "global", 0, "C005 桌台限紅已同步", "learning:operator:7")
	_, _ = s.AddApproved("a1", "private", 7, "部署前要先備份", "learning:operator:7")
	_, _ = s.AddApproved("a1", "group", -1, "群組一的部署流程", "learning:operator:7")
	ctx := context.Background()
	hits, used := s.Retrieve(ctx, "a1", 7, "private", "部署好了嗎", 6, nil)
	if used || len(hits) != 1 || hits[0].Content != "部署前要先備份" {
		t.Fatalf("private 部署 hits=%+v used=%v", hits, used)
	}
	hits, _ = s.Retrieve(ctx, "a1", -2, "supergroup", "限紅多少", 6, nil)
	if len(hits) != 1 || hits[0].Content != "C005 桌台限紅已同步" {
		t.Fatalf("group 限紅 hits=%+v", hits)
	}
	hits, _ = s.Retrieve(ctx, "a1", -2, "supergroup", "部署", 6, nil)
	for _, h := range hits {
		if h.Scope == "private" {
			t.Fatal("private memory leaked into group")
		}
	}
}

func TestEmbeddingOpenAIAndFallback(t *testing.T) {
	st, _ := openTest(t)
	s := New(st)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var in struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Model != DefaultEmbeddingModel {
			t.Errorf("model=%s", in.Model)
		}
		type d struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		var data []d
		for i, txt := range in.Input {
			v := []float32{0, 1}
			if len([]rune(txt)) > 0 && ([]rune(txt)[0] == '貓' || []rune(txt)[0] == '寵') {
				v = []float32{1, 0}
			}
			data = append(data, d{i, v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	_ = st.SetSetting("memory_embedding_base_url", srv.URL+"/v1")
	m, _ := s.AddApproved("a1", "private", 7, "貓每天要餵兩次", "learning:operator:7")
	_, _ = s.AddApproved("a1", "private", 7, "伺服器在東京", "learning:operator:7")
	if n, err := s.Backfill(context.Background()); err != nil || n != 2 {
		t.Fatalf("backfill n=%d err=%v", n, err)
	}
	if n, _ := s.Backfill(context.Background()); n != 0 {
		t.Fatalf("second backfill re-embedded %d", n)
	}
	_ = m
	hits, used := s.Retrieve(context.Background(), "a1", 7, "private", "寵物", 6, nil)
	if !used || len(hits) == 0 || hits[0].Content != "貓每天要餵兩次" {
		t.Fatalf("vector hits=%+v used=%v", hits, used)
	}

	// Failing endpoint -> keyword fallback.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	_ = st.SetSetting("memory_embedding_base_url", bad.URL)
	hits, used = s.Retrieve(context.Background(), "a1", 7, "private", "伺服器", 6, nil)
	if used || len(hits) != 1 || hits[0].Content != "伺服器在東京" {
		t.Fatalf("fallback hits=%+v used=%v", hits, used)
	}

	// Slow endpoint with deadline -> fallback.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
	}))
	defer slow.Close()
	_ = st.SetSetting("memory_embedding_base_url", slow.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	hits, used = s.Retrieve(ctx, "a1", 7, "private", "伺服器", 6, nil)
	if used || len(hits) != 1 {
		t.Fatalf("timeout fallback hits=%+v used=%v", hits, used)
	}
}

func TestOllamaEmbed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{{1, 2, 3}}})
	}))
	defer srv.Close()
	e := &httpEmbedder{provider: "ollama", base: srv.URL, model: "bge-m3", client: srv.Client()}
	v, err := e.Embed(context.Background(), []string{"x"})
	if err != nil || len(v) != 1 || len(v[0]) != 3 {
		t.Fatalf("ollama embed %v %v", v, err)
	}
	if got := decodeVec(encodeVec(v[0])); Cosine(got, v[0]) < 0.999 {
		t.Fatal("blob roundtrip")
	}
}

func TestCoreForCap(t *testing.T) {
	st, _ := openTest(t)
	s := New(st)
	for i := 0; i < 5; i++ {
		m, _ := s.AddApproved("a1", "global", 0, "核心"+string(rune('A'+i)), "operator:7")
		_ = s.SetPinned(m.ID, true)
	}
	core, over := s.CoreFor("a1", 7, "private", 3, 1500)
	if len(core) != 3 || len(over) != 2 {
		t.Fatalf("core=%d overflow=%d", len(core), len(over))
	}
}
