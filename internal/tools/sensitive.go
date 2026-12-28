package tools

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Sensitive-path policy (audit gap A1): the agent must never read,
// write, list or send the platform's own secrets — master key,
// admin credentials, database files, private keys, .env files —
// through file/telegram/browser/cursor tools or bash. This applies
// to EVERY initiator, including the operator: an operator-triggered
// run is still an LLM choosing paths, so 主金鑰/DB/憑證 stay blocked
// even with FullAccess. The operator manages those files directly
// on the host, not through the bot.

// sensitiveWords is the shared vocabulary for IsSensitivePath and
// bash risk classification. A path segment (or bash command)
// containing any of these (case-insensitive) is sensitive.
var sensitiveWords = []string{
	"master.key",
	"admin-credentials",
	"privkey",
	"private_key",
	"privatekey",
	"mnemonic",
	"credentials",
	"id_rsa",
	"id_ed25519",
	"id_ecdsa",
	"id_dsa",
}

// sensitiveExts are file extensions that are always sensitive:
// key material and SQLite database files (incl. WAL/SHM sidecars).
var sensitiveExts = []string{".key", ".pem", ".db", ".sqlite", ".sqlite3"}

// IsSensitivePath reports whether path must be blocked. dataDir
// (Deps.DataDir, filled by main) blocks the whole data directory;
// independently, path-fragment rules block data/master.key and
// admin-credentials anywhere, plus key/credential/DB patterns.
// Callers should pass a resolved absolute path (see resolvePath);
// relative paths are still checked segment-wise.
func IsSensitivePath(path, dataDir string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	clean := filepath.Clean(path)
	if dataDir != "" {
		absPath := absEval(clean)
		absData := absEval(filepath.Clean(dataDir))
		if absPath == absData || strings.HasPrefix(absPath, absData+string(filepath.Separator)) {
			return true
		}
	}
	segments := strings.Split(filepath.ToSlash(clean), "/")
	for i, seg := range segments {
		lower := strings.ToLower(seg)
		if lower == ".ssh" {
			return true
		}
		// data/master.key fragment (when DataDir is not configured).
		if lower == "data" && i+1 < len(segments) {
			next := strings.ToLower(segments[i+1])
			if next == "master.key" || strings.HasPrefix(next, "admin-credentials") {
				return true
			}
		}
		for _, w := range sensitiveWords {
			if strings.Contains(lower, w) {
				return true
			}
		}
		if lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".env") {
			return true
		}
		for _, ext := range sensitiveExts {
			if strings.HasSuffix(lower, ext) {
				return true
			}
		}
		if strings.HasSuffix(lower, "-wal") || strings.HasSuffix(lower, "-shm") {
			return true
		}
	}
	return false
}

// absEval returns an absolute, symlink-resolved path when possible;
// on failure (e.g. file does not exist yet) it resolves the parent
// directory, and failing that returns the absolute cleaned path.
func absEval(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	// Resolve the deepest existing ancestor (a symlinked
	// intermediate dir must not smuggle the tail into a sensitive
	// location), then re-append the non-existent remainder.
	rest := ""
	for cur := abs; ; cur = filepath.Dir(cur) {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// resolvePath resolves a tool-supplied path for checking AND use:
// relative paths are taken against the workspace, symlinks are
// resolved (parent dir when the target does not exist yet).
func (d *Deps) resolvePath(p string) string {
	if !filepath.IsAbs(p) && d.Workspace != "" {
		p = filepath.Join(d.Workspace, p)
	}
	return absEval(p)
}

// checkPath resolves p and rejects sensitive paths. The returned
// path is the one the tool should actually operate on, so a
// symlink cannot smuggle a sensitive target past the check.
//
// Workspace carve-out: the default workspace lives inside the data
// directory (data/workspace), so paths inside Deps.Workspace skip
// the whole-data-dir rule — but the word/extension/fragment rules
// still apply there (workspace/.env, workspace/x.db stay blocked),
// and anything resolving outside the workspace into the data dir
// (../master.key, symlinks) is blocked.
func (d *Deps) checkPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path is required")
	}
	resolved := d.resolvePath(p)
	dataDir := d.DataDir
	if d.Workspace != "" {
		ws := absEval(d.Workspace)
		if resolved == ws || strings.HasPrefix(resolved, ws+string(filepath.Separator)) {
			dataDir = ""
		}
	}
	if IsSensitivePath(resolved, dataDir) || IsSensitivePath(p, "") {
		return "", fmt.Errorf("敏感路徑封鎖（主金鑰/DB/憑證，操作者觸發亦封鎖）: %s", p)
	}
	return resolved, nil
}

// checkFileURL rejects file:// URLs pointing at sensitive paths
// (browser_navigate / browser_eval). Non-file URLs pass.
func (d *Deps) checkFileURL(raw string) error {
	lower := strings.ToLower(raw)
	idx := strings.Index(lower, "file://")
	if idx < 0 {
		return nil
	}
	rest := raw[idx+len("file://"):]
	// Strip authority (file://host/path -> /path; file:///path -> /path).
	if !strings.HasPrefix(rest, "/") {
		if slash := strings.Index(rest, "/"); slash >= 0 {
			rest = rest[slash:]
		} else {
			rest = "/" + rest
		}
	}
	// Cut at quote/space/paren delimiters (browser_eval scripts).
	if cut := strings.IndexAny(rest, " \t\n\"'`)<>"); cut >= 0 {
		rest = rest[:cut]
	}
	_, err := d.checkPath(rest)
	return err
}

// sensitiveBashPattern is built from the same sensitiveWords /
// sensitiveExts lists so bash cannot read what file tools cannot.
var sensitiveBashPattern = buildSensitiveBashPattern()

func buildSensitiveBashPattern() *regexp.Regexp {
	var parts []string
	for _, w := range sensitiveWords {
		parts = append(parts, regexp.QuoteMeta(w))
	}
	parts = append(parts,
		`\.ssh/`,
		`(^|[\s/'"=])\.env(\.[\w-]+)?\b`,
		`[\w./-]+\.env\b`,
		`[\w./*-]+\.(key|pem|db|sqlite3?)\b`,
		`[\w./*-]+-(wal|shm)\b`,
	)
	return regexp.MustCompile(`(?i)(` + strings.Join(parts, "|") + `)`)
}

// allowedImageMIME returns the MIME type for supported image extensions.
func allowedImageMIME(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	case ".gif":
		return "image/gif", true
	default:
		return "", false
	}
}

// checkImagePath validates a readable image path for view_image.
// It permits image files strictly inside <DataDir>/screenshots or <DataDir>/media
// (while still keeping all other DataDir files blocked) and falls back to d.checkPath
// for paths outside DataDir.
func (d *Deps) checkImagePath(p string) (string, string, error) {
	resolved := d.resolvePath(p)
	mime, ok := allowedImageMIME(resolved)
	if !ok {
		return "", "", fmt.Errorf("unsupported image format %q (supported: png, jpg, jpeg, webp, gif)", filepath.Ext(resolved))
	}
	if d.DataDir != "" {
		absData := absEval(filepath.Clean(d.DataDir))
		for _, sub := range []string{"screenshots", "media"} {
			allowedDir := filepath.Join(absData, sub)
			if strings.HasPrefix(resolved, allowedDir+string(filepath.Separator)) {
				// Double-check no sensitive filename patterns inside allowed subdirs.
				if IsSensitivePath(filepath.Base(resolved), "") {
					return "", "", fmt.Errorf("sensitive path blocked: %s", p)
				}
				return resolved, mime, nil
			}
		}
	}
	checked, err := d.checkPath(p)
	if err != nil {
		return "", "", err
	}
	return checked, mime, nil
}

// checkReadablePath validates a local path for file_read.
// In addition to normal checkPath rules, it permits files strictly inside
// <DataDir>/media (downloaded Telegram attachments) while keeping all other
// DataDir files and sensitive filename patterns blocked.
func (d *Deps) checkReadablePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path is required")
	}
	resolved := d.resolvePath(p)
	if d.DataDir != "" {
		absData := absEval(filepath.Clean(d.DataDir))
		mediaDir := filepath.Join(absData, "media")
		if strings.HasPrefix(resolved, mediaDir+string(filepath.Separator)) {
			if IsSensitivePath(filepath.Base(resolved), "") {
				return "", fmt.Errorf("敏感路徑封鎖（主金鑰/DB/憑證，操作者觸發亦封鎖）: %s", p)
			}
			return resolved, nil
		}
	}
	return d.checkPath(p)
}
