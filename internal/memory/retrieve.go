package memory

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"unicode"
)

// Scored is one retrieval candidate with its hybrid score.
type Scored struct {
	LongTerm
	Score   float64
	Keyword float64
	Vector  float64
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

// terms splits text into alphanumeric words (lowercased) and CJK
// character 2-grams, so 2-character Chinese words such as 部署 match.
func terms(s string) map[string]struct{} {
	out := map[string]struct{}{}
	var word []rune
	var cjk []rune
	flushWord := func() {
		if len(word) > 0 {
			out[string(word)] = struct{}{}
			word = word[:0]
		}
	}
	flushCJK := func() {
		if len(cjk) == 1 {
			out[string(cjk)] = struct{}{}
		}
		for i := 0; i+1 < len(cjk); i++ {
			out[string(cjk[i:i+2])] = struct{}{}
		}
		cjk = cjk[:0]
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			word = append(word, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

// KeywordScore is the fraction of query terms found in content.
func KeywordScore(query, content string) float64 {
	q := terms(query)
	if len(q) == 0 {
		return 0
	}
	c := terms(content)
	hit := 0
	for t := range q {
		if _, ok := c[t]; ok {
			hit++
		}
	}
	// Normalize by the smaller term set so a long query (for example a
	// handoff task description) still matches a short memory that shares
	// its distinctive terms.
	denom := len(q)
	if len(c) < denom {
		denom = len(c)
	}
	if denom == 0 {
		return 0
	}
	return float64(hit) / float64(denom)
}

const (
	minVectorScore  = 0.35
	minKeywordScore = 0.15
)

// RankSimilar scores candidates against query. When queryVec is non-nil,
// vectors of the same model are combined with the keyword score
// (0.7 vector + 0.3 keyword); otherwise only keywords are used.
func (s *Service) RankSimilar(cands []LongTerm, query string, queryVec []float32, model string) []Scored {
	vecs := map[string][]float32{}
	if len(queryVec) > 0 {
		rows, err := s.st.DB().Query(`SELECT memory_id, vector FROM memory_vectors WHERE model=?`, model)
		if err == nil {
			for rows.Next() {
				var id string
				var b []byte
				if rows.Scan(&id, &b) == nil {
					vecs[id] = decodeVec(b)
				}
			}
			rows.Close()
		}
	}
	var out []Scored
	for _, c := range cands {
		kw := KeywordScore(query, c.Content)
		sc := Scored{LongTerm: c, Keyword: kw}
		if v, ok := vecs[c.ID]; ok && len(queryVec) > 0 {
			sc.Vector = Cosine(queryVec, v)
			sc.Score = 0.7*sc.Vector + 0.3*kw
			if sc.Vector < minVectorScore && kw < minKeywordScore {
				continue
			}
		} else {
			sc.Score = kw
			if kw < minKeywordScore {
				continue
			}
		}
		out = append(out, sc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// embedQuery embeds the query when an embedder is configured. Any error
// returns nil so callers fall back to keywords.
func (s *Service) embedQuery(ctx context.Context, query string) ([]float32, string) {
	emb, _ := s.ResolveEmbedding()
	if emb == nil || strings.TrimSpace(query) == "" {
		return nil, ""
	}
	v, err := emb.Embed(ctx, []string{query})
	if err != nil || len(v) != 1 {
		return nil, ""
	}
	return v[0], emb.Name()
}

// Retrieve returns up to k approved memories visible in the chat that are

// relevant to query, excluding ids in exclude. usedVector reports whether
// embeddings contributed.
func (s *Service) Retrieve(ctx context.Context, accountID string, chatID int64, chatType, query string, k int, exclude map[string]bool) (res []Scored, usedVector bool) {
	if k <= 0 {
		k = 6
	}
	var cands []LongTerm
	for _, lt := range s.ApprovedVisible(accountID, chatID, chatType) {
		if !exclude[lt.ID] {
			cands = append(cands, lt)
		}
	}
	if len(cands) == 0 || strings.TrimSpace(query) == "" {
		return nil, false
	}
	qv, model := s.embedQuery(ctx, query)
	ranked := s.RankSimilar(cands, query, qv, model)
	if len(ranked) > k {
		ranked = ranked[:k]
	}
	return ranked, len(qv) > 0
}

// SearchArchival searches approved visible archival memories with optional
// tags and date range filters (Letta archival_memory_search).
func (s *Service) SearchArchival(ctx context.Context, accountID string, chatID int64, chatType, query string, tags []string, startDate, endDate string, limit int) []Scored {
	if limit <= 0 || limit > 30 {
		limit = 8
	}
	tagMap := map[string][]string{}
	if rows, err := s.st.DB().Query(`SELECT id, tags_json FROM memories WHERE account_id=? AND status='approved'`, accountID); err == nil {
		for rows.Next() {
			var id, tj string
			if rows.Scan(&id, &tj) == nil && tj != "" && tj != "[]" {
				var ts []string
				if json.Unmarshal([]byte(tj), &ts) == nil {
					tagMap[id] = ts
				}
			}
		}
		rows.Close()
	}
	needTags := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			needTags = append(needTags, t)
		}
	}
	sd := strings.TrimSpace(startDate)
	ed := strings.TrimSpace(endDate)
	if len(ed) == 10 {
		ed += "T23:59:59Z"
	}
	var cands []LongTerm
	for _, lt := range s.ApprovedVisible(accountID, chatID, chatType) {
		lt.Tags = tagMap[lt.ID]
		if sd != "" && lt.CreatedAt < sd {
			continue
		}
		if ed != "" && lt.CreatedAt > ed {
			continue
		}
		if len(needTags) > 0 {
			matched := false
			for _, nt := range needTags {
				for _, ht := range lt.Tags {
					if strings.ToLower(ht) == nt {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				continue
			}
		}
		cands = append(cands, lt)
	}
	if len(cands) == 0 {
		return nil
	}
	if strings.TrimSpace(query) == "" {
		var out []Scored
		for i := len(cands) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, Scored{LongTerm: cands[i], Score: 1})
		}
		return out
	}
	qv, model := s.embedQuery(ctx, query)
	ranked := s.RankSimilar(cands, query, qv, model)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked
}

// SimilarForLearning returns up to k visible approved memories most
// similar to text, used to let the learning model choose add / supersede
// / noop. Unlike Retrieve it keeps the best candidates even with low
// scores only when they share keywords or have a vector score.
func (s *Service) SimilarForLearning(ctx context.Context, accountID string, chatID int64, chatType, text string, k int) []Scored {
	res, _ := s.Retrieve(ctx, accountID, chatID, chatType, text, k, nil)
	return res
}
