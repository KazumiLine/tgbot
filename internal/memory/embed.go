package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"tgagent/internal/store"
)

// Embedder turns texts into vectors. Name identifies the model so vectors
// from different models are never compared.
type Embedder interface {
	Name() string
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// DecryptFunc decrypts a stored secret (secrets.Box.DecryptString).
type DecryptFunc func(string) (string, error)

// SetDecrypt installs the secret decryptor used for the embedding API key.
func (s *Service) SetDecrypt(fn DecryptFunc) { s.decrypt = fn }

type httpEmbedder struct {
	provider string
	base     string
	model    string
	key      string
	client   *http.Client
}

func (e *httpEmbedder) Name() string { return e.provider + ":" + e.model }

func (e *httpEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	var url string
	var body map[string]any
	if e.provider == "ollama" {
		url = strings.TrimRight(e.base, "/") + "/api/embed"
		body = map[string]any{"model": e.model, "input": texts}
	} else {
		base := strings.TrimRight(e.base, "/")
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		url = base + "/embeddings"
		body = map[string]any{"model": e.model, "input": texts}
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("embedding http %d", resp.StatusCode)
	}
	var out [][]float32
	if e.provider == "ollama" {
		var r struct {
			Embeddings [][]float32 `json:"embeddings"`
			Embedding  []float32   `json:"embedding"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		out = r.Embeddings
		if len(out) == 0 && len(r.Embedding) > 0 {
			out = [][]float32{r.Embedding}
		}
	} else {
		var r struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, err
		}
		out = make([][]float32, len(r.Data))
		for i, d := range r.Data {
			j := d.Index
			if j < 0 || j >= len(out) {
				j = i
			}
			out[j] = d.Embedding
		}
	}
	if len(out) != len(texts) {
		return nil, fmt.Errorf("embedding count %d != input %d", len(out), len(texts))
	}
	for _, v := range out {
		if len(v) == 0 {
			return nil, fmt.Errorf("empty embedding")
		}
	}
	return out, nil
}

// EmbeddingConfig describes the resolved embedding endpoint (no secrets).
type EmbeddingConfig struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Model    string `json:"model"`
	Source   string `json:"source"` // profile | settings | auto-profile | off
	HasKey   bool   `json:"has_key"`
}

const DefaultEmbeddingModel = "qwen3.7-text-embedding"

func isOpenAICompat(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "openai-compatible", "":
		return true
	}
	return false
}

// ResolveEmbedding builds the embedder from settings:
//
//	memory_embedding_provider: "" (auto) | openai | ollama | off
//	memory_embedding_profile_id: borrow base_url + key from a model profile
//	memory_embedding_base_url / memory_embedding_model / memory_embedding_api_key_enc
//
// Auto mode uses the explicit base URL if set, otherwise the model profile
// used as the utility (or main) model by an enabled account when that
// profile is OpenAI-compatible. Returns nil when disabled or unresolved.
func (s *Service) ResolveEmbedding() (Embedder, EmbeddingConfig) {
	get := func(k string) string { return strings.TrimSpace(s.st.GetSetting(k)) }
	prov := strings.ToLower(get("memory_embedding_provider"))
	cfg := EmbeddingConfig{Provider: prov, Model: get("memory_embedding_model")}
	if prov == "off" || prov == "none" || prov == "disabled" {
		cfg.Source = "off"
		return nil, cfg
	}
	base := get("memory_embedding_base_url")
	key := ""
	if enc := get("memory_embedding_api_key_enc"); enc != "" && s.decrypt != nil {
		key, _ = s.decrypt(enc)
	}
	profileID := get("memory_embedding_profile_id")
	source := "settings"
	loadProfile := func(id string) (provider, b, k string, ok bool) {
		var enc string
		if err := s.st.DB().QueryRow(`SELECT provider,base_url,api_key_enc FROM model_profiles WHERE id=?`, id).
			Scan(&provider, &b, &enc); err != nil {
			return "", "", "", false
		}
		if enc != "" && s.decrypt != nil {
			k, _ = s.decrypt(enc)
		}
		return provider, b, k, true
	}
	if profileID != "" {
		if p, b, k, ok := loadProfile(profileID); ok {
			source = "profile"
			if base == "" {
				base = b
			}
			if key == "" {
				key = k
			}
			if prov == "" {
				if strings.EqualFold(p, "ollama") {
					prov = "ollama"
				} else {
					prov = "openai"
				}
			}
		}
	}
	if prov == "" {
		prov = "openai"
	}
	if base == "" && profileID == "" && prov == "openai" {
		// Auto: borrow the endpoint of the utility/main profile in use.
		rows, err := s.st.DB().Query(`SELECT p.provider, p.base_url, p.api_key_enc FROM accounts a
			JOIN model_profiles p ON p.id = CASE WHEN a.utility_profile_id<>'' THEN a.utility_profile_id ELSE a.model_profile_id END
			WHERE a.enabled=1 ORDER BY a.created_at`)
		if err == nil {
			for rows.Next() {
				var p, b, enc string
				if rows.Scan(&p, &b, &enc) == nil && isOpenAICompat(p) && b != "" {
					base = b
					if key == "" && enc != "" && s.decrypt != nil {
						key, _ = s.decrypt(enc)
					}
					source = "auto-profile"
					break
				}
			}
			rows.Close()
		}
	}
	if base == "" && prov == "ollama" {
		base = "http://localhost:11434"
	}
	cfg.Provider, cfg.BaseURL, cfg.Source, cfg.HasKey = prov, base, source, key != ""
	if base == "" {
		cfg.Source = "off"
		return nil, cfg
	}
	if cfg.Model == "" {
		if prov == "ollama" {
			cfg.Source = "off"
			return nil, cfg // ollama needs an explicit embedding model
		}
		cfg.Model = DefaultEmbeddingModel
	}
	return &httpEmbedder{provider: prov, base: base, model: cfg.Model, key: key,
		client: &http.Client{Timeout: 30 * time.Second}}, cfg
}

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

// Cosine returns the cosine similarity of two vectors (0 when undefined).
func Cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func contentHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

func (s *Service) saveVector(id, model string, v []float32, content string) error {
	_, err := s.st.DB().Exec(`INSERT INTO memory_vectors(memory_id,model,dim,vector,content_hash,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(memory_id) DO UPDATE SET model=excluded.model,dim=excluded.dim,vector=excluded.vector,content_hash=excluded.content_hash,updated_at=excluded.updated_at`,
		id, model, len(v), encodeVec(v), contentHash(content), store.Now())
	return err
}

// EmbeddingStatus returns the resolved embedding endpoint without secrets.
func (s *Service) EmbeddingStatus() EmbeddingConfig {
	_, cfg := s.ResolveEmbedding()
	return cfg
}
