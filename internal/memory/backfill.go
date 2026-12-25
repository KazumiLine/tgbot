package memory

import (
	"context"
	"log"
	"time"
)

// EmbedMemory embeds one memory and stores its vector. No-op when no
// embedder is configured.
func (s *Service) EmbedMemory(ctx context.Context, id string) error {
	emb, _ := s.ResolveEmbedding()
	if emb == nil {
		return nil
	}
	var content, status string
	if err := s.st.DB().QueryRow(`SELECT content,status FROM memories WHERE id=?`, id).Scan(&content, &status); err != nil {
		return err
	}
	if status != "approved" {
		s.DeleteVector(id)
		return nil
	}
	v, err := emb.Embed(ctx, []string{content})
	if err != nil {
		return err
	}
	return s.saveVector(id, emb.Name(), v[0], content)
}

// EmbedMemoryAsync embeds in the background with a timeout.
func (s *Service) EmbedMemoryAsync(id string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.EmbedMemory(ctx, id); err != nil {
			log.Printf("memory embed %s failed: %v", id, err)
		}
	}()
}

// Backfill embeds approved memories that have no vector for the current
// model or whose content changed. Returns the number embedded.
func (s *Service) Backfill(ctx context.Context) (int, error) {
	emb, _ := s.ResolveEmbedding()
	if emb == nil {
		return 0, nil
	}
	_, _ = s.st.DB().Exec(`DELETE FROM memory_vectors WHERE memory_id NOT IN (SELECT id FROM memories WHERE status='approved')`)
	rows, err := s.st.DB().Query(`SELECT m.id, m.content, COALESCE(v.model,''), COALESCE(v.content_hash,'')
		FROM memories m LEFT JOIN memory_vectors v ON v.memory_id=m.id WHERE m.status='approved'`)
	if err != nil {
		return 0, err
	}
	type item struct{ id, content string }
	var todo []item
	for rows.Next() {
		var id, content, model, hash string
		if rows.Scan(&id, &content, &model, &hash) == nil && (model != emb.Name() || hash != contentHash(content)) {
			todo = append(todo, item{id, content})
		}
	}
	rows.Close()
	done := 0
	for i := 0; i < len(todo); i += 16 {
		end := i + 16
		if end > len(todo) {
			end = len(todo)
		}
		batch := todo[i:end]
		texts := make([]string, len(batch))
		for j, it := range batch {
			texts[j] = it.content
		}
		vecs, err := emb.Embed(ctx, texts)
		if err != nil {
			return done, err
		}
		for j, it := range batch {
			if s.saveVector(it.id, emb.Name(), vecs[j], it.content) == nil {
				done++
			}
		}
	}
	return done, nil
}

// StartBackfill runs Backfill at startup and every 10 minutes, so
// memories approved while the embedding endpoint was down catch up.
func (s *Service) StartBackfill(ctx context.Context) {
	go func() {
		for {
			bctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			if n, err := s.Backfill(bctx); err != nil {
				log.Printf("memory vector backfill: %v (embedded %d)", err, n)
			} else if n > 0 {
				log.Printf("memory vector backfill: embedded %d memories", n)
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Minute):
			}
		}
	}()
}
