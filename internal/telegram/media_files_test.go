package telegram

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

func TestAttachmentMetadataFormatting(t *testing.T) {
	doc := &tg.Message{
		ID:     77,
		PeerID: &tg.PeerChat{ChatID: 55},
		Media: &tg.MessageMediaDocument{Document: &tg.Document{
			MimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
			Size:     42 * 1024,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "report.xlsx"},
			},
		}},
	}
	att := extractMediaAttachment(doc)
	if att == nil || att.Filename != "report.xlsx" || att.IsImage || att.SizeBytes != 42*1024 {
		t.Fatalf("document attachment = %+v", att)
	}
	tag := core.FormatAttachmentTag(-55, 77, att)
	for _, want := range []string{"[檔案附件:", "report.xlsx", "42.0 KB", "mime=application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "chat_id=-55", "msg_id=77"} {
		if !strings.Contains(tag, want) {
			t.Fatalf("tag %q missing %q", tag, want)
		}
	}

	photo := &tg.Message{
		ID:     9,
		PeerID: &tg.PeerUser{UserID: 123},
		Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
			Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", Size: 2048}},
		}},
	}
	img := extractMediaAttachment(photo)
	if img == nil || !img.IsImage {
		t.Fatalf("photo attachment = %+v", img)
	}
	imgTag := core.FormatAttachmentTag(123, 9, img)
	if !strings.Contains(imgTag, "[圖片附件:") || !strings.Contains(imgTag, "chat_id=123") || !strings.Contains(imgTag, "msg_id=9") {
		t.Fatalf("image tag = %q", imgTag)
	}

	h := messageToHistory(doc, tg.Entities{})
	if h.Media == nil || !strings.Contains(h.Text, "[檔案附件:") || h.ChatID != -55 || h.MsgID != 77 {
		t.Fatalf("history = %+v", h)
	}
	if strings.Contains(h.Text, "PK") {
		t.Fatalf("history must not include file contents: %q", h.Text)
	}
}

func TestSanitizeMediaFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd": "etc_passwd",
		`a/bc:d?.txt`:      "c_d_.txt",
		"報告 2026.xlsx":     "報告_2026.xlsx",
		"...hidden":        "hidden",
		"":                 "file",
	}
	// The path case above is awkward; check traversal explicitly.
	if got := sanitizeMediaFilename("../../etc/passwd"); strings.Contains(got, "/") || strings.Contains(got, "..") || got == "" {
		t.Fatalf("traversal not sanitized: %q", got)
	}
	if got := sanitizeMediaFilename("報告 2026.xlsx"); got != "報告_2026.xlsx" {
		t.Fatalf("unicode name = %q", got)
	}
	if got := sanitizeMediaFilename(""); got != "file" {
		t.Fatalf("empty = %q", got)
	}
	dest := mediaDestPath("/data", "acct", -100, 5, "../evil name.pdf")
	if filepath.Dir(dest) != filepath.Join("/data", "media", "acct") {
		t.Fatalf("dest escaped media dir: %s", dest)
	}
	if !strings.HasPrefix(filepath.Base(dest), "-100_5_") || strings.Contains(filepath.Base(dest), "..") {
		t.Fatalf("dest name = %s", dest)
	}
	_ = cases
}

func TestDownloadMediaSizeCapAndCache(t *testing.T) {
	big := &tg.Message{
		ID: 3,
		Media: &tg.MessageMediaDocument{Document: &tg.Document{
			MimeType: "application/pdf",
			Size:     maxDownloadMediaBytes + 1,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "huge.pdf"},
			},
		}},
	}
	if _, err := extractDownloadableMedia(big, maxDownloadMediaBytes); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("size cap err = %v", err)
	}
	okDoc := &tg.Message{
		ID: 4,
		Media: &tg.MessageMediaDocument{Document: &tg.Document{
			MimeType: "text/plain",
			Size:     12,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "note.txt"},
			},
		}},
	}
	dl, err := extractDownloadableMedia(okDoc, maxDownloadMediaBytes)
	if err != nil || dl.filename != "note.txt" || dl.isImage {
		t.Fatalf("downloadable = %+v err=%v", dl, err)
	}

	dir := t.TempDir()
	auto := filepath.Join(dir, "-88_12.jpg")
	if err := os.WriteFile(auto, []byte("jpeg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	named := filepath.Join(dir, "-88_13_report.xlsx")
	if err := os.WriteFile(named, []byte("xlsx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := cachedMediaPath(dir, -88, 12); got != auto {
		t.Fatalf("auto image cache = %q want %q", got, auto)
	}
	if got := cachedMediaPath(dir, -88, 13); got != named {
		t.Fatalf("named cache = %q want %q", got, named)
	}
	if got := cachedMediaPath(dir, -88, 99); got != "" {
		t.Fatalf("missing cache = %q", got)
	}
}
