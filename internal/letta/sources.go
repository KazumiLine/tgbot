package letta

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"tgagent/internal/store"
)

const (
	defaultChunkRunes   = 1200
	defaultChunkOverlap = 150
	maxOpenFilesWindow  = 5
)

// Folder is a Letta Source / Knowledge Base Folder scoped to an account.
type Folder struct {
	ID          string `json:"id"`
	AccountID   string `json:"account_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	FileCount   int    `json:"file_count"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// FolderFile is a document imported into a knowledge-base folder.
type FolderFile struct {
	ID        string `json:"id"`
	FolderID  string `json:"folder_id"`
	Name      string `json:"name"`
	Content   string `json:"content,omitempty"`
	MimeType  string `json:"mime_type"`
	CharCount int    `json:"char_count"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// FileSearchHit is a single grep or semantic search result over folder files.
type FileSearchHit struct {
	FolderName string  `json:"folder_name"`
	FileName   string  `json:"file_name"`
	Line       int     `json:"line,omitempty"`
	Score      float64 `json:"score,omitempty"`
	Excerpt    string  `json:"excerpt"`
}

// EmbedFunc embeds a slice of texts and returns vectors + model name.
type EmbedFunc func(ctx context.Context, texts []string) ([][]float32, string, error)

const sourceSchema = `
CREATE TABLE IF NOT EXISTS letta_folders(
 id TEXT PRIMARY KEY,
 account_id TEXT NOT NULL,
 name TEXT NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_letta_folders_acct ON letta_folders(account_id);
CREATE TABLE IF NOT EXISTS letta_folder_files(
 id TEXT PRIMARY KEY,
 folder_id TEXT NOT NULL,
 name TEXT NOT NULL,
 content TEXT NOT NULL DEFAULT '',
 mime_type TEXT NOT NULL DEFAULT 'text/plain',
 char_count INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_letta_folder_files_folder ON letta_folder_files(folder_id);
CREATE TABLE IF NOT EXISTS letta_file_chunks(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 file_id TEXT NOT NULL,
 folder_id TEXT NOT NULL,
 chunk_index INTEGER NOT NULL,
 content TEXT NOT NULL,
 model TEXT NOT NULL DEFAULT '',
 dim INTEGER NOT NULL DEFAULT 0,
 vector BLOB,
 updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_letta_file_chunks_folder ON letta_file_chunks(folder_id);
CREATE INDEX IF NOT EXISTS idx_letta_file_chunks_file ON letta_file_chunks(file_id);
`

// SourceStore manages Letta knowledge-base folders, files, and chunks.
type SourceStore struct {
	st *store.Store
}

func NewSourceStore(st *store.Store) (*SourceStore, error) {
	if _, err := st.DB().Exec(sourceSchema); err != nil {
		return nil, err
	}
	return &SourceStore{st: st}, nil
}

func newSourceID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

// CreateFolder creates a new knowledge-base folder for an account.
func (ss *SourceStore) CreateFolder(accountID, name, description string) (*Folder, error) {
	name = strings.TrimSpace(name)
	if accountID == "" || name == "" {
		return nil, errors.New("account_id and folder name are required")
	}
	now := store.Now()
	f := &Folder{
		ID:          newSourceID("folder"),
		AccountID:   accountID,
		Name:        name,
		Description: strings.TrimSpace(description),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	_, err := ss.st.DB().Exec(
		`INSERT INTO letta_folders(id,account_id,name,description,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
		f.ID, f.AccountID, f.Name, f.Description, f.CreatedAt, f.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ListFolders lists all folders for accountID (or all accounts when empty).
func (ss *SourceStore) ListFolders(accountID string) ([]Folder, error) {
	var rows *sql.Rows
	var err error
	if accountID != "" {
		rows, err = ss.st.DB().Query(`
			SELECT f.id, f.account_id, f.name, f.description, COUNT(ff.id), f.created_at, f.updated_at
			FROM letta_folders f LEFT JOIN letta_folder_files ff ON ff.folder_id = f.id
			WHERE f.account_id=? GROUP BY f.id ORDER BY f.name ASC`, accountID)
	} else {
		rows, err = ss.st.DB().Query(`
			SELECT f.id, f.account_id, f.name, f.description, COUNT(ff.id), f.created_at, f.updated_at
			FROM letta_folders f LEFT JOIN letta_folder_files ff ON ff.folder_id = f.id
			GROUP BY f.id ORDER BY f.name ASC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Folder{}
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.AccountID, &f.Name, &f.Description, &f.FileCount, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFolder removes a folder and all its files and chunks.
func (ss *SourceStore) DeleteFolder(folderID string) error {
	_, _ = ss.st.DB().Exec(`DELETE FROM letta_file_chunks WHERE folder_id=?`, folderID)
	_, _ = ss.st.DB().Exec(`DELETE FROM letta_folder_files WHERE folder_id=?`, folderID)
	_, err := ss.st.DB().Exec(`DELETE FROM letta_folders WHERE id=?`, folderID)
	return err
}

// ImportFile imports (or replaces by name) a file into folderID, chunks it,
// and optionally embeds chunks via embedFn.
func (ss *SourceStore) ImportFile(ctx context.Context, folderID, name, content, mimeType string, embedFn EmbedFunc) (*FolderFile, error) {
	name = strings.TrimSpace(name)
	if folderID == "" || name == "" {
		return nil, errors.New("folder_id and file name are required")
	}
	if mimeType == "" {
		mimeType = "text/plain"
	}
	content = sanitizeValue(content)
	now := store.Now()
	ff := &FolderFile{
		ID:        newSourceID("file"),
		FolderID:  folderID,
		Name:      name,
		Content:   content,
		MimeType:  mimeType,
		CharCount: utf8.RuneCountInString(content),
		CreatedAt: now,
		UpdatedAt: now,
	}
	_, err := ss.st.DB().Exec(
		`INSERT INTO letta_folder_files(id,folder_id,name,content,mime_type,char_count,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		ff.ID, ff.FolderID, ff.Name, ff.Content, ff.MimeType, ff.CharCount, ff.CreatedAt, ff.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	chunks := chunkText(content, defaultChunkRunes, defaultChunkOverlap)
	var vecs [][]float32
	var model string
	if embedFn != nil && len(chunks) > 0 {
		if v, m, eerr := embedFn(ctx, chunks); eerr == nil && len(v) == len(chunks) {
			vecs = v
			model = m
		}
	}
	for i, ch := range chunks {
		var blob []byte
		dim := 0
		if i < len(vecs) && len(vecs[i]) > 0 {
			blob = encodeVec(vecs[i])
			dim = len(vecs[i])
		}
		_, _ = ss.st.DB().Exec(
			`INSERT INTO letta_file_chunks(file_id,folder_id,chunk_index,content,model,dim,vector,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			ff.ID, ff.FolderID, i, ch, model, dim, blob, now,
		)
	}
	return ff, nil
}

// ListFiles returns metadata for all files in folderID.
func (ss *SourceStore) ListFiles(folderID string, includeContent bool) ([]FolderFile, error) {
	cols := `id,folder_id,name,mime_type,char_count,created_at,updated_at`
	if includeContent {
		cols = `id,folder_id,name,content,mime_type,char_count,created_at,updated_at`
	}
	rows, err := ss.st.DB().Query(`SELECT `+cols+` FROM letta_folder_files WHERE folder_id=? ORDER BY name ASC`, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FolderFile{}
	for rows.Next() {
		var f FolderFile
		if includeContent {
			if err := rows.Scan(&f.ID, &f.FolderID, &f.Name, &f.Content, &f.MimeType, &f.CharCount, &f.CreatedAt, &f.UpdatedAt); err != nil {
				return nil, err
			}
		} else {
			if err := rows.Scan(&f.ID, &f.FolderID, &f.Name, &f.MimeType, &f.CharCount, &f.CreatedAt, &f.UpdatedAt); err != nil {
				return nil, err
			}
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFile deletes a single file and its chunks.
func (ss *SourceStore) DeleteFile(fileID string) error {
	_, _ = ss.st.DB().Exec(`DELETE FROM letta_file_chunks WHERE file_id=?`, fileID)
	_, err := ss.st.DB().Exec(`DELETE FROM letta_folder_files WHERE id=?`, fileID)
	return err
}

// CountFilesForAccount returns total imported knowledge-base files for accountID.
func (ss *SourceStore) CountFilesForAccount(accountID string) int {
	if ss == nil || ss.st == nil {
		return 0
	}
	var n int
	_ = ss.st.DB().QueryRow(`
		SELECT COUNT(ff.id) FROM letta_folder_files ff
		JOIN letta_folders f ON f.id = ff.folder_id WHERE f.account_id=?`, accountID).Scan(&n)
	return n
}

// OpenFiles implements Letta's open_files tool: returns line-numbered slices
// of up to maxOpenFilesWindow matching files for accountID.
func (ss *SourceStore) OpenFiles(accountID string, names []string, offset, limit int) (string, error) {
	if len(names) == 0 {
		return "", errors.New("at least one file name is required")
	}
	if len(names) > maxOpenFilesWindow {
		names = names[:maxOpenFilesWindow]
	}
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 || limit > 300 {
		limit = 120
	}
	var sb strings.Builder
	found := 0
	for _, nm := range names {
		nm = strings.TrimSpace(nm)
		if nm == "" {
			continue
		}
		var folderName, fileName, content string
		err := ss.st.DB().QueryRow(`
			SELECT f.name, ff.name, ff.content FROM letta_folder_files ff
			JOIN letta_folders f ON f.id = ff.folder_id
			WHERE f.account_id=? AND (ff.name=? OR ff.name LIKE ?) LIMIT 1`, accountID, nm, "%"+nm+"%").Scan(&folderName, &fileName, &content)
		if err != nil {
			fmt.Fprintf(&sb, "[%s] not found\n", nm)
			continue
		}
		found++
		lines := strings.Split(content, "\n")
		startIdx := offset - 1
		if startIdx > len(lines) {
			startIdx = len(lines)
		}
		endIdx := startIdx + limit
		if endIdx > len(lines) {
			endIdx = len(lines)
		}
		fmt.Fprintf(&sb, "=== %s/%s (lines %d-%d of %d) ===\n", folderName, fileName, startIdx+1, endIdx, len(lines))
		for i := startIdx; i < endIdx; i++ {
			fmt.Fprintf(&sb, "%d→ %s\n", i+1, lines[i])
		}
	}
	if found == 0 {
		return sb.String(), errors.New("no matching files found in knowledge base")
	}
	return sb.String(), nil
}

// GrepFiles implements Letta's grep_files tool over an account's knowledge base.
func (ss *SourceStore) GrepFiles(accountID, pattern, folderName string, limit int) ([]FileSearchHit, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, errors.New("pattern is required")
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	re, err := regexp.Compile("(?i)" + pattern)
	useSubstr := err != nil
	lowerPat := strings.ToLower(pattern)
	var rows *sql.Rows
	if strings.TrimSpace(folderName) != "" {
		rows, err = ss.st.DB().Query(`
			SELECT f.name, ff.name, ff.content FROM letta_folder_files ff
			JOIN letta_folders f ON f.id = ff.folder_id
			WHERE f.account_id=? AND f.name=? ORDER BY ff.name ASC`, accountID, folderName)
	} else {
		rows, err = ss.st.DB().Query(`
			SELECT f.name, ff.name, ff.content FROM letta_folder_files ff
			JOIN letta_folders f ON f.id = ff.folder_id
			WHERE f.account_id=? ORDER BY f.name ASC, ff.name ASC`, accountID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []FileSearchHit
	for rows.Next() && len(hits) < limit {
		var fn, name, content string
		if err := rows.Scan(&fn, &name, &content); err != nil {
			continue
		}
		for idx, line := range strings.Split(content, "\n") {
			matched := false
			if useSubstr {
				matched = strings.Contains(strings.ToLower(line), lowerPat)
			} else {
				matched = re.MatchString(line)
			}
			if matched {
				ex := strings.TrimSpace(line)
				if r := []rune(ex); len(r) > 240 {
					ex = string(r[:240]) + "..."
				}
				hits = append(hits, FileSearchHit{FolderName: fn, FileName: name, Line: idx + 1, Excerpt: ex})
				if len(hits) >= limit {
					break
				}
			}
		}
	}
	return hits, nil
}

// SemanticSearchFiles performs hybrid vector + keyword search across file chunks.
func (ss *SourceStore) SemanticSearchFiles(ctx context.Context, accountID, query, folderName string, limit int, embedFn EmbedFunc) ([]FileSearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	if limit <= 0 || limit > 30 {
		limit = 8
	}
	var qvec []float32
	var qmodel string
	if embedFn != nil {
		if v, m, err := embedFn(ctx, []string{query}); err == nil && len(v) == 1 {
			qvec = v[0]
			qmodel = m
		}
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(folderName) != "" {
		rows, err = ss.st.DB().Query(`
			SELECT f.name, ff.name, c.content, c.model, c.vector
			FROM letta_file_chunks c
			JOIN letta_folder_files ff ON ff.id = c.file_id
			JOIN letta_folders f ON f.id = c.folder_id
			WHERE f.account_id=? AND f.name=?`, accountID, folderName)
	} else {
		rows, err = ss.st.DB().Query(`
			SELECT f.name, ff.name, c.content, c.model, c.vector
			FROM letta_file_chunks c
			JOIN letta_folder_files ff ON ff.id = c.file_id
			JOIN letta_folders f ON f.id = c.folder_id
			WHERE f.account_id=?`, accountID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	qTerms := strings.Fields(strings.ToLower(query))
	var hits []FileSearchHit
	for rows.Next() {
		var fn, name, content, model string
		var blob []byte
		if err := rows.Scan(&fn, &name, &content, &model, &blob); err != nil {
			continue
		}
		kw := keywordOverlap(content, qTerms)
		score := kw
		if len(qvec) > 0 && len(blob) > 0 && (qmodel == "" || model == "" || model == qmodel) {
			if v := decodeVec(blob); len(v) == len(qvec) {
				cos := cosineSim(qvec, v)
				score = 0.7*cos + 0.3*kw
			}
		}
		if score < 0.15 {
			continue
		}
		ex := strings.TrimSpace(content)
		if r := []rune(ex); len(r) > 400 {
			ex = string(r[:400]) + "..."
		}
		hits = append(hits, FileSearchHit{FolderName: fn, FileName: name, Score: score, Excerpt: ex})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func chunkText(s string, size, overlap int) []string {
	r := []rune(strings.TrimSpace(s))
	if len(r) == 0 {
		return nil
	}
	if len(r) <= size {
		return []string{string(r)}
	}
	step := size - overlap
	if step <= 0 {
		step = size
	}
	var out []string
	for i := 0; i < len(r); i += step {
		end := i + size
		if end > len(r) {
			end = len(r)
		}
		out = append(out, string(r[i:end]))
		if end == len(r) {
			break
		}
	}
	return out
}

func keywordOverlap(text string, terms []string) float64 {
	if len(terms) == 0 {
		return 0
	}
	low := strings.ToLower(text)
	matched := 0
	for _, t := range terms {
		if strings.Contains(low, t) {
			matched++
		}
	}
	return float64(matched) / float64(len(terms))
}

func encodeVec(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	if len(b)%4 != 0 {
		return nil
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}

func cosineSim(a, b []float32) float64 {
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
