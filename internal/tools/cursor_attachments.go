package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"tgagent/internal/core"
	"tgagent/internal/secrets"
)

const (
	cursorMaxImages           = 5
	cursorMaxImageBytes       = 15 * 1024 * 1024 // Cursor API v1 limit: 15 MB per image
	cursorMaxInlineFileBytes  = 32 * 1024        // 32 KB per inlined text file
	cursorMaxTotalInlineBytes = 64 * 1024        // 64 KB total inline text budget
	cursorReplyChainMaxHops   = 6
)

type cursorAttachmentBundle struct {
	Images       []CursorPromptImage
	TextAppendix string
	FileCount    int
	Warnings     []string
}

type rawAttachment struct {
	Path     string
	Filename string
	MIME     string
	Source   string // "arg" | "msg" | "reply" | "turn"
}

func (d *Deps) cursorAttachmentDir() string {
	if d != nil && strings.TrimSpace(d.CursorAttachmentDir) != "" {
		return strings.TrimSpace(d.CursorAttachmentDir)
	}
	if d != nil && strings.TrimSpace(d.DataDir) != "" {
		// Sibling to DataDir (e.g. /opt/tgagent/cursor-attachments) so it is
		// outside DataDir (never exposing master.key/DB) and visible on the host
		// to a self-hosted Cursor worker even when tgagent uses PrivateTmp=true.
		return filepath.Join(filepath.Dir(strings.TrimRight(d.DataDir, "/")), "cursor-attachments")
	}
	return filepath.Join(os.TempDir(), "tgagent-cursor-attachments")
}

func collectCursorAttachments(ctx context.Context, d *Deps, tc core.ToolContext, explicitPaths []string, explicitMsgIDs []int, envType string) cursorAttachmentBundle {
	var out cursorAttachmentBundle
	var items []rawAttachment
	seenPaths := map[string]bool{}
	seenMsgs := map[int]bool{}

	addItem := func(item rawAttachment) {
		p := strings.TrimSpace(item.Path)
		if p == "" || seenPaths[p] {
			return
		}
		seenPaths[p] = true
		if item.Filename == "" {
			item.Filename = filepath.Base(p)
		}
		items = append(items, item)
	}

	// 1. Explicit local file paths passed by the model (must pass checkPath).
	//    Telegram media saved under <DataDir>/media is allowed and staged.
	for _, p := range explicitPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		resolved, err := d.checkPath(p)
		if err != nil {
			if mp, ok := d.cursorMediaPath(p); ok {
				addItem(rawAttachment{Path: mp, Source: "arg"})
				continue
			}
			out.Warnings = append(out.Warnings, fmt.Sprintf("略過不允許的路徑 %s：%v", p, err))
			continue
		}
		addItem(rawAttachment{Path: resolved, Source: "arg"})
	}

	downloadMsg := func(msgID int, source string, strict bool) {
		if msgID <= 0 || seenMsgs[msgID] {
			return
		}
		seenMsgs[msgID] = true
		// Check stored media_path first if it exists on disk.
		if d.Memory != nil {
			if entry, err := d.Memory.FindByTGMsgID(tc.AccountID, tc.ChatID, msgID); err == nil && entry != nil && entry.MediaPath != "" {
				if _, statErr := os.Stat(entry.MediaPath); statErr == nil {
					addItem(rawAttachment{Path: entry.MediaPath, MIME: entry.MediaMIME, Source: source})
					return
				}
			}
		}
		if d.Bridge == nil || !d.Bridge.Connected() || tc.ChatID == 0 {
			if strict {
				out.Warnings = append(out.Warnings, fmt.Sprintf("msg_id=%d 無法下載附件（Telegram 未連線）", msgID))
			}
			return
		}
		dm, err := d.Bridge.DownloadMedia(ctx, tc.ChatID, msgID)
		if err != nil {
			if strict {
				out.Warnings = append(out.Warnings, fmt.Sprintf("msg_id=%d 下載附件失敗：%v", msgID, err))
			}
			return
		}
		if dm != nil && dm.Path != "" {
			addItem(rawAttachment{
				Path:     dm.Path,
				Filename: dm.Filename,
				MIME:     dm.MIME,
				Source:   source,
			})
		}
	}

	// 2. Explicit Telegram msg_ids passed by the model.
	for _, mid := range explicitMsgIDs {
		downloadMsg(mid, "msg", true)
	}

	// 2b. Every message of the triggering batch (e.g. files sent right
	//     before or after the request), even when the model gave no msg_ids.
	for _, mid := range tc.BatchMsgIDs {
		downloadMsg(mid, "batch", false)
	}
	downloadMsg(tc.TriggerMsgID, "batch", false)

	// 3. Current turn's own media (if any).
	if strings.TrimSpace(tc.MediaPath) != "" {
		if _, err := os.Stat(tc.MediaPath); err == nil {
			addItem(rawAttachment{Path: tc.MediaPath, MIME: tc.MediaMIME, Source: "turn"})
		}
	}

	// 4. Replied-to message and its reply chain (up to cursorReplyChainMaxHops).
	if tc.ReplyToID > 0 {
		curID := tc.ReplyToID
		walked := map[int]bool{}
		for hop := 0; hop < cursorReplyChainMaxHops && curID > 0 && !walked[curID]; hop++ {
			walked[curID] = true
			var nextID int
			shouldTry := hop == 0
			if d.Memory != nil {
				if entry, err := d.Memory.FindByTGMsgID(tc.AccountID, tc.ChatID, curID); err == nil && entry != nil {
					nextID = entry.ReplyToID
					if entry.MediaPath != "" || entry.MediaMIME != "" ||
						strings.Contains(entry.Content, "[檔案") ||
						strings.Contains(entry.Content, "[圖片") ||
						strings.Contains(entry.Content, "[附件") {
						shouldTry = true
					}
				}
			}
			if shouldTry {
				downloadMsg(curID, "reply", false)
			}
			curID = nextID
		}
	}

	// Process collected attachments into prompt.images and text blocks.
	var textBlocks []string
	totalInline := 0
	for _, item := range items {
		fi, err := os.Stat(item.Path)
		if err != nil || fi.IsDir() {
			out.Warnings = append(out.Warnings, fmt.Sprintf("無法讀取附件 %s", item.Filename))
			continue
		}
		mimeType := detectAttachmentMIME(item.Path, item.MIME)
		if isCursorSupportedImageMIME(mimeType) {
			if len(out.Images) >= cursorMaxImages {
				out.Warnings = append(out.Warnings, fmt.Sprintf("圖片超過上限（最多 %d 張），略過 %s", cursorMaxImages, item.Filename))
				continue
			}
			if fi.Size() <= 0 || fi.Size() > cursorMaxImageBytes {
				out.Warnings = append(out.Warnings, fmt.Sprintf("圖片 %s 大小超過 15MB 上限，略過", item.Filename))
				continue
			}
			raw, err := os.ReadFile(item.Path)
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("讀取圖片 %s 失敗：%v", item.Filename, err))
				continue
			}
			out.Images = append(out.Images, CursorPromptImage{
				Data:     base64.StdEncoding.EncodeToString(raw),
				MIMEType: mimeType,
			})
			continue
		}

		// Non-image file: inline small UTF-8 text files, otherwise stage on host path.
		out.FileCount++
		if fi.Size() > 0 && fi.Size() <= cursorMaxInlineFileBytes && totalInline+int(fi.Size()) <= cursorMaxTotalInlineBytes {
			if raw, err := os.ReadFile(item.Path); err == nil && isPrintableUTF8Text(raw) {
				totalInline += len(raw)
				textBlocks = append(textBlocks, fmt.Sprintf("【附件檔案：%s（%s，%d bytes）】\n%s\n【附件結束】",
					item.Filename, mimeType, len(raw), strings.TrimRight(string(raw), "\n")))
				continue
			}
		}

		stagedPath, stageErr := stageCursorAttachmentFile(d.cursorAttachmentDir(), item.Path, item.Filename)
		if stageErr != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("暫存附件 %s 失敗：%v", item.Filename, stageErr))
			continue
		}
		note := fmt.Sprintf("【附件檔案：%s（%s，%d bytes）】\n檔案已放在本機路徑：%s（可直接讀取）",
			item.Filename, mimeType, fi.Size(), stagedPath)
		if strings.EqualFold(envType, "cloud") {
			note += "\n（注意：目前為 Cursor 雲端 VM 環境，無法直接存取本機路徑，若需要完整內容請縮小檔案或改用自架 worker）"
		}
		textBlocks = append(textBlocks, note)
	}

	if len(textBlocks) > 0 {
		out.TextAppendix = "【轉送的附件檔案】\n" + strings.Join(textBlocks, "\n\n")
	}
	return out
}

func isCursorSupportedImageMIME(m string) bool {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func detectAttachmentMIME(path, hint string) string {
	h := strings.ToLower(strings.TrimSpace(hint))
	if idx := strings.IndexByte(h, ';'); idx >= 0 {
		h = strings.TrimSpace(h[:idx])
	}
	if h == "image/jpg" {
		h = "image/jpeg"
	}
	if h != "" && h != "application/octet-stream" {
		return h
	}
	if ext := strings.ToLower(filepath.Ext(path)); ext != "" {
		if m := mime.TypeByExtension(ext); m != "" {
			if idx := strings.IndexByte(m, ';'); idx >= 0 {
				m = strings.TrimSpace(m[:idx])
			}
			if m == "image/jpg" {
				return "image/jpeg"
			}
			return strings.ToLower(m)
		}
	}
	f, err := os.Open(path)
	if err == nil {
		defer f.Close()
		buf := make([]byte, 512)
		n, _ := f.Read(buf)
		if n > 0 {
			m := http.DetectContentType(buf[:n])
			if idx := strings.IndexByte(m, ';'); idx >= 0 {
				m = strings.TrimSpace(m[:idx])
			}
			return strings.ToLower(m)
		}
	}
	return "application/octet-stream"
}

func isPrintableUTF8Text(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	return utf8.Valid(b)
}

func stageCursorAttachmentFile(dir, srcPath, filename string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	safeName := sanitizeAttachmentFilename(filename)
	dst := filepath.Join(dir, secrets.NewID()[:12]+"-"+safeName)
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

func sanitizeAttachmentFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == "/" {
		return "attachment.bin"
	}
	var sb strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	out := strings.Trim(sb.String(), "._")
	if out == "" {
		return "attachment.bin"
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

// cursorMediaPath returns the resolved path when p is an existing regular
// file under <DataDir>/media (Telegram downloads). Other data-dir files
// (master key, DB, credentials) stay blocked.
func (d *Deps) cursorMediaPath(p string) (string, bool) {
	if d == nil || strings.TrimSpace(d.DataDir) == "" || strings.TrimSpace(p) == "" {
		return "", false
	}
	resolved := d.resolvePath(strings.TrimSpace(p))
	root := absEval(filepath.Join(d.DataDir, "media"))
	if !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return "", false
	}
	if IsSensitivePath(resolved, "") {
		return "", false
	}
	fi, err := os.Stat(resolved)
	if err != nil || fi.IsDir() {
		return "", false
	}
	return resolved, true
}

var cursorMediaPathRe = regexp.MustCompile(`(/[^\s"'「」（）()，,。；;：:]*?/media/[^\s"'「」（）()，,。；;：:]+)`)

// stageCursorPromptMediaPaths finds <DataDir>/media paths written into the
// Cursor prompt, stages copies under the cursor attachment dir (readable by
// the self-hosted worker and outside the data dir), and rewrites the prompt
// to point at the staged copies. Returns the rewritten prompt and how many
// files were staged.
func stageCursorPromptMediaPaths(d *Deps, prompt string) (string, int) {
	if d == nil || strings.TrimSpace(d.DataDir) == "" || !strings.Contains(prompt, "/media/") {
		return prompt, 0
	}
	staged := map[string]string{}
	n := 0
	out := cursorMediaPathRe.ReplaceAllStringFunc(prompt, func(m string) string {
		mp, ok := d.cursorMediaPath(m)
		if !ok {
			return m
		}
		if dst, ok := staged[mp]; ok {
			return dst
		}
		dst, err := stageCursorAttachmentFile(d.cursorAttachmentDir(), mp, filepath.Base(mp))
		if err != nil {
			return m
		}
		staged[mp] = dst
		n++
		return dst
	})
	return out, n
}
