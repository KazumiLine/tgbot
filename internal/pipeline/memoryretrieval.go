package pipeline

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/decision"
	"tgagent/internal/memory"
)

// retrievalTimeout bounds the per-turn embedding call for query retrieval.
const (
	retrievalTimeout       = 3 * time.Second
	retrievalRerankTimeout = 5 * time.Second
)

type retrievalCacheEntry struct {
	block string
	at    time.Time
}

var (
	retrievalCacheMu sync.Mutex
	retrievalCache   = map[string]retrievalCacheEntry{}
)

// prefixMemories returns the approved long-term memories placed in the
// stable prefix as the current-rules block. Legacy mode: every approved
// visible memory. Retrieval mode: only pinned core memories, capped.
// Only status='approved' (active) rows are returned; superseded values
// never enter the block.
func (s *Service) prefixMemories(acct *Account, chatID int64, chatType string) []memory.LongTerm {
	if s.Memory == nil {
		return nil
	}
	if !s.Memory.RetrievalEnabled() {
		return s.Memory.ApprovedVisible(acct.ID, chatID, chatType)
	}
	cfg := s.Memory.RetrievalConfig()
	core, _ := s.Memory.CoreFor(acct.ID, chatID, chatType, cfg.CoreMaxItems, cfg.CoreMaxRunes)
	return core
}

func turnQueryText(msg core.IncomingMessage, batch []core.IncomingMessage) string {
	var parts []string
	for _, m := range batch {
		if t := strings.TrimSpace(m.Text); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return strings.TrimSpace(msg.Text)
	}
	return strings.Join(parts, "\n")
}

// retrievedMemoryBlock renders the Top-K relevant memories for this turn.
// It is computed once per turn (cached briefly per chat+query) so a
// rebuilt history within the same turn stays identical. Empty in legacy
// mode or when nothing relevant is found.
func (s *Service) retrievedMemoryBlock(ctx context.Context, acct *Account, chatID int64, chatType, query string) string {
	return s.retrievedMemoryBlockPlan(ctx, acct, chatID, chatType, query, classifyTask(query))
}

// retrievedMemoryBlockPlan is retrievedMemoryBlock under a G5
// injection plan: when the plan omits the format section, retrieved
// format-class memories are filtered out too, so retrieval cannot
// re-inject what the current-rules block omitted. The cache key
// carries the plan bit so an omission turn never serves a cached
// full block (or vice versa).
func (s *Service) retrievedMemoryBlockPlan(ctx context.Context, acct *Account, chatID int64, chatType, query string, plan injectionPlan) string {
	if s.Memory == nil || !s.Memory.RetrievalEnabled() || strings.TrimSpace(query) == "" {
		return ""
	}
	dec := s.decisionService()
	var dcfg decision.Config
	rerankOn := false
	if dec != nil {
		dcfg = dec.Config()
		if dec.Override != nil {
			rerankOn = dcfg.MemoryRerank
		} else {
			rerankOn = dcfg.Provider != decision.ProviderOff && dcfg.MemoryRerank
		}
	}
	cacheTag := "hybrid"
	if rerankOn {
		cacheTag = dcfg.Provider
	}
	// Mutation version in the key: any approve/supersede/restore
	// invalidates cached blocks immediately (no stale-value window).
	key := acct.ID + "|" + chatType + "|" + cacheTag + "|" + query + "|" + itoa64(chatID) +
		"|mv" + itoa64(s.Memory.MutationVersion())
	if !plan.injectFormat {
		key += "|noformat"
	}
	retrievalCacheMu.Lock()
	if e, ok := retrievalCache[key]; ok && time.Since(e.at) < 2*time.Minute {
		retrievalCacheMu.Unlock()
		return e.block
	}
	retrievalCacheMu.Unlock()

	cfg := s.Memory.RetrievalConfig()
	core, _ := s.Memory.CoreFor(acct.ID, chatID, chatType, cfg.CoreMaxItems, cfg.CoreMaxRunes)
	exclude := map[string]bool{}
	for _, m := range core {
		exclude[m.ID] = true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := retrievalTimeout
	candK := cfg.TopK
	if rerankOn {
		timeout = retrievalRerankTimeout
		if dcfg.MemoryCandidates > candK {
			candK = dcfg.MemoryCandidates
		}
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	hits, _ := s.Memory.Retrieve(rctx, acct.ID, chatID, chatType, query, candK, exclude)
	if rerankOn && len(hits) > 0 {
		hits = s.rerankMemoriesDecision(rctx, acct.ID, chatID, query, hits, cfg.TopK, dcfg)
	}
	if !plan.injectFormat {
		kept := hits[:0]
		for _, h := range hits {
			if !classifyRule(h.LongTerm).format {
				kept = append(kept, h)
			}
		}
		hits = kept
	}
	block := retrievedMemoryMessage(hits, cfg.MaxTailRunes)

	retrievalCacheMu.Lock()
	if len(retrievalCache) > 512 {
		retrievalCache = map[string]retrievalCacheEntry{}
	}
	retrievalCache[key] = retrievalCacheEntry{block: block, at: time.Now()}
	retrievalCacheMu.Unlock()
	return block
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// retrievedMemoryMessage renders retrieved memories as tail context data.
func retrievedMemoryMessage(hits []memory.Scored, maxRunes int) string {
	if len(hits) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("[現行記憶（檢索）] scope內以現行值為準、舊值失效；擷取/逐字保留原文：\n")
	total := 0
	n := 0
	for _, h := range hits {
		c := strings.TrimSpace(h.Content)
		l := len([]rune(c))
		if maxRunes > 0 && total+l > maxRunes && n > 0 {
			break
		}
		sb.WriteString("- " + memoryLine(h.LongTerm) + "\n")
		total += l
		n++
	}
	if n == 0 {
		return ""
	}
	return strings.TrimRight(sb.String(), "\n")
}

// rerankMemoriesDecision scores hybrid retrieval candidates with the active
// decision model. On error it falls back to the hybrid Top-K.
func (s *Service) rerankMemoriesDecision(ctx context.Context, accountID string, chatID int64, query string, cands []memory.Scored, topK int, dcfg decision.Config) []memory.Scored {
	fallback := func() []memory.Scored {
		if topK > 0 && len(cands) > topK {
			return cands[:topK]
		}
		return cands
	}
	dec := s.decisionService()
	if dec == nil || len(cands) == 0 {
		return fallback()
	}
	qs := make(map[string]decision.Question, len(cands))
	for i, h := range cands {
		qs[fmt.Sprintf("m_%d", i)] = decision.Question{
			Type:         "noul",
			Instructions: fmt.Sprintf("這條長期記憶對回答本輪使用者訊息是否相關且有幫助？\n記憶內容：%s", h.Content),
			NoulCriteria: &decision.NoulCriteria{
				True:  "與本輪問題直接相關，載入後有助於正確回答",
				False: "與本輪問題無關，或不需要載入",
			},
		}
	}
	resp, err := dec.Decide(ctx, decision.Request{
		State:     "本輪使用者訊息：\n" + query,
		Questions: qs,
	})
	if err != nil {
		if s.Store != nil {
			s.Store.LogChat("warn", accountID, chatID, fmt.Sprintf("memory rerank: decision provider=%s failed (%v), falling back to hybrid top-k", dcfg.Provider, err))
		}
		return fallback()
	}
	type rankedMem struct {
		hit  memory.Scored
		prob float64
	}
	var kept []rankedMem
	for i, h := range cands {
		if ans, ok := resp.Answers[fmt.Sprintf("m_%d", i)]; ok && ans.Noul >= dcfg.MemoryThreshold {
			kept = append(kept, rankedMem{hit: h, prob: ans.Noul})
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].prob != kept[j].prob {
			return kept[i].prob > kept[j].prob
		}
		return kept[i].hit.Score > kept[j].hit.Score
	})
	if topK > 0 && len(kept) > topK {
		kept = kept[:topK]
	}
	out := make([]memory.Scored, len(kept))
	for i, k := range kept {
		out[i] = k.hit
		out[i].Score = k.prob
	}
	return out
}
