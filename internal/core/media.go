package core

import (
	"fmt"
	"strings"
)

// MediaAttachment describes a file or image attached to a Telegram message.
type MediaAttachment struct {
	Filename  string `json:"filename,omitempty"`
	MIME      string `json:"mime_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	IsImage   bool   `json:"is_image,omitempty"`
	LocalPath string `json:"local_path,omitempty"`
}

// DownloadedMedia is the structured result of downloading a Telegram attachment.
type DownloadedMedia struct {
	Path      string `json:"path"`
	Filename  string `json:"filename"`
	MIME      string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
	IsImage   bool   `json:"is_image"`
}

// FormatBytes formats a byte size into a concise human-readable string.
func FormatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kb = 1024
		mb = 1024 * 1024
		gb = 1024 * 1024 * 1024
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// FormatAttachmentTag renders a compact, lightweight attachment metadata tag
// for incoming messages and history entries without auto-reading file contents.
func FormatAttachmentTag(chatID int64, msgID int, att *MediaAttachment) string {
	if att == nil {
		return ""
	}
	label := "檔案附件"
	if att.IsImage {
		label = "圖片附件"
	}
	var parts []string
	name := strings.TrimSpace(att.Filename)
	if name == "" {
		if att.IsImage {
			name = "image"
		} else {
			name = "file"
		}
	}
	parts = append(parts, name)
	if att.SizeBytes > 0 {
		parts = append(parts, FormatBytes(att.SizeBytes))
	}
	if mime := strings.TrimSpace(att.MIME); mime != "" {
		parts = append(parts, "mime="+mime)
	}
	if chatID != 0 {
		parts = append(parts, fmt.Sprintf("chat_id=%d", chatID))
	}
	if msgID != 0 {
		parts = append(parts, fmt.Sprintf("msg_id=%d", msgID))
	}
	if lp := strings.TrimSpace(att.LocalPath); lp != "" {
		parts = append(parts, "path="+lp)
	}
	return fmt.Sprintf("[%s: %s]", label, strings.Join(parts, ", "))
}

// AppendAttachmentTag appends tag to text cleanly, avoiding duplicate tags.
func AppendAttachmentTag(text, tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return text
	}
	if strings.Contains(text, tag) {
		return text
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return tag
	}
	return text + "\n" + tag
}
