package telegram

import (
	"context"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"

	"tgagent/internal/core"
)

const (
	maxIncomingImageBytes = 10 * 1024 * 1024 // 10 MB for auto-downloaded incoming images
	maxDownloadMediaBytes = 25 * 1024 * 1024 // 25 MB cap for on-demand tg_download_media
)

type imageMediaInfo struct {
	loc  tg.InputFileLocationClass
	ext  string
	mime string
}

type downloadableMedia struct {
	loc      tg.InputFileLocationClass
	filename string
	mime     string
	size     int64
	isImage  bool
}

// extractImageMedia returns downloadable image metadata if msg contains a photo
// or an image document (jpeg/png/webp/gif) within maxIncomingImageBytes.
func extractImageMedia(msg *tg.Message) (*imageMediaInfo, bool) {
	if msg == nil || msg.Media == nil {
		return nil, false
	}
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok || photo == nil {
			return nil, false
		}
		bestType, _ := bestPhotoSize(photo, maxIncomingImageBytes)
		if bestType == "" {
			return nil, false
		}
		return &imageMediaInfo{
			loc: &tg.InputPhotoFileLocation{
				ID:            photo.ID,
				AccessHash:    photo.AccessHash,
				FileReference: photo.FileReference,
				ThumbSize:     bestType,
			},
			ext:  ".jpg",
			mime: "image/jpeg",
		}, true

	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil, false
		}
		if doc.Size <= 0 || doc.Size > maxIncomingImageBytes {
			return nil, false
		}
		ext, ok := allowedImageExt(doc.MimeType)
		if !ok {
			return nil, false
		}
		return &imageMediaInfo{
			loc: &tg.InputDocumentFileLocation{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
			},
			ext:  ext,
			mime: strings.ToLower(strings.TrimSpace(doc.MimeType)),
		}, true
	}
	return nil, false
}

func bestPhotoSize(photo *tg.Photo, maxBytes int64) (bestType string, bestSize int64) {
	if photo == nil {
		return "", 0
	}
	for _, sz := range photo.Sizes {
		switch s := sz.(type) {
		case *tg.PhotoSize:
			n := int64(s.Size)
			if (maxBytes <= 0 || n <= maxBytes) && n >= bestSize {
				bestSize = n
				bestType = s.Type
			}
		case *tg.PhotoSizeProgressive:
			if len(s.Sizes) > 0 {
				n := int64(s.Sizes[len(s.Sizes)-1])
				if (maxBytes <= 0 || n <= maxBytes) && n >= bestSize {
					bestSize = n
					bestType = s.Type
				}
			}
		}
	}
	return bestType, bestSize
}

func documentFilename(doc *tg.Document, msgID int) string {
	if doc != nil {
		for _, attr := range doc.Attributes {
			if fn, ok := attr.(*tg.DocumentAttributeFilename); ok {
				if name := strings.TrimSpace(fn.FileName); name != "" {
					return name
				}
			}
		}
		ext := extForMIME(doc.MimeType)
		for _, attr := range doc.Attributes {
			switch a := attr.(type) {
			case *tg.DocumentAttributeSticker:
				if ext == "" {
					ext = ".webp"
				}
				return fmt.Sprintf("sticker_%d%s", msgID, ext)
			case *tg.DocumentAttributeAudio:
				if a.Voice {
					if ext == "" {
						ext = ".ogg"
					}
					return fmt.Sprintf("voice_%d%s", msgID, ext)
				}
				if ext == "" {
					ext = ".mp3"
				}
				return fmt.Sprintf("audio_%d%s", msgID, ext)
			case *tg.DocumentAttributeVideo:
				if ext == "" {
					ext = ".mp4"
				}
				return fmt.Sprintf("video_%d%s", msgID, ext)
			}
		}
		if msgID > 0 {
			return fmt.Sprintf("file_%d%s", msgID, ext)
		}
		return "file" + ext
	}
	if msgID > 0 {
		return fmt.Sprintf("file_%d", msgID)
	}
	return "file"
}

func extForMIME(mimeType string) string {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	if ext, ok := allowedImageExt(m); ok {
		return ext
	}
	switch m {
	case "application/pdf":
		return ".pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return ".docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return ".xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return ".pptx"
	case "application/zip", "application/x-zip-compressed":
		return ".zip"
	case "text/plain":
		return ".txt"
	case "text/csv":
		return ".csv"
	case "application/json":
		return ".json"
	case "text/markdown":
		return ".md"
	case "audio/ogg":
		return ".ogg"
	case "video/mp4":
		return ".mp4"
	}
	if m != "" {
		if exts, err := mime.ExtensionsByType(m); err == nil && len(exts) > 0 {
			return exts[0]
		}
	}
	return ""
}

// extractMediaAttachment returns lightweight attachment metadata for any
// Telegram photo or document message (without downloading anything).
func extractMediaAttachment(msg *tg.Message) *core.MediaAttachment {
	if msg == nil || msg.Media == nil {
		return nil
	}
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok || photo == nil {
			return nil
		}
		_, sz := bestPhotoSize(photo, 0)
		name := "photo.jpg"
		if msg.ID > 0 {
			name = fmt.Sprintf("photo_%d.jpg", msg.ID)
		}
		return &core.MediaAttachment{
			Filename:  name,
			MIME:      "image/jpeg",
			SizeBytes: sz,
			IsImage:   true,
		}
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil
		}
		_, isImg := allowedImageExt(doc.MimeType)
		return &core.MediaAttachment{
			Filename:  documentFilename(doc, msg.ID),
			MIME:      strings.TrimSpace(doc.MimeType),
			SizeBytes: doc.Size,
			IsImage:   isImg,
		}
	}
	return nil
}

// extractDownloadableMedia extracts an MTProto file location and metadata
// for any photo or document message, enforcing maxBytes.
func extractDownloadableMedia(msg *tg.Message, maxBytes int64) (*downloadableMedia, error) {
	if msg == nil || msg.Media == nil {
		return nil, fmt.Errorf("telegram: message has no downloadable media")
	}
	if maxBytes <= 0 {
		maxBytes = maxDownloadMediaBytes
	}
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok || photo == nil {
			return nil, fmt.Errorf("telegram: photo media is empty")
		}
		bestType, bestSize := bestPhotoSize(photo, maxBytes)
		if bestType == "" {
			_, rawSize := bestPhotoSize(photo, 0)
			if rawSize > maxBytes {
				return nil, fmt.Errorf("telegram: photo too large (%s > %s limit)", core.FormatBytes(rawSize), core.FormatBytes(maxBytes))
			}
			return nil, fmt.Errorf("telegram: photo has no downloadable size")
		}
		name := fmt.Sprintf("photo_%d.jpg", msg.ID)
		if msg.ID <= 0 {
			name = "photo.jpg"
		}
		return &downloadableMedia{
			loc: &tg.InputPhotoFileLocation{
				ID:            photo.ID,
				AccessHash:    photo.AccessHash,
				FileReference: photo.FileReference,
				ThumbSize:     bestType,
			},
			filename: name,
			mime:     "image/jpeg",
			size:     bestSize,
			isImage:  true,
		}, nil

	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil, fmt.Errorf("telegram: document media is empty")
		}
		if doc.Size > maxBytes {
			return nil, fmt.Errorf("telegram: file too large (%s > %s limit)", core.FormatBytes(doc.Size), core.FormatBytes(maxBytes))
		}
		_, isImg := allowedImageExt(doc.MimeType)
		return &downloadableMedia{
			loc: &tg.InputDocumentFileLocation{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
			},
			filename: documentFilename(doc, msg.ID),
			mime:     strings.TrimSpace(doc.MimeType),
			size:     doc.Size,
			isImage:  isImg,
		}, nil
	}
	return nil, fmt.Errorf("telegram: unsupported media type %T", msg.Media)
}

func allowedImageExt(mimeType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg", true
	case "image/png":
		return ".png", true
	case "image/webp":
		return ".webp", true
	case "image/gif":
		return ".gif", true
	default:
		return "", false
	}
}

// sanitizeMediaFilename produces a safe single-segment filename for disk storage
// while preserving Unicode letters/digits and the file extension.
func sanitizeMediaFilename(name string) string {
	s := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", "_")
	}
	cleaned = strings.TrimLeft(cleaned, "._-")
	cleaned = strings.TrimRight(cleaned, " ")
	if cleaned == "" {
		return "file"
	}
	runes := []rune(cleaned)
	const maxRunes = 100
	if len(runes) > maxRunes {
		ext := filepath.Ext(cleaned)
		extRunes := []rune(ext)
		if len(extRunes) > 0 && len(extRunes) < 20 {
			keep := maxRunes - len(extRunes)
			cleaned = string(runes[:keep]) + ext
		} else {
			cleaned = string(runes[:maxRunes])
		}
	}
	return cleaned
}

func mediaDestPath(dataDir, accountID string, chatID int64, msgID int, filename string) string {
	return filepath.Join(dataDir, "media", accountID,
		fmt.Sprintf("%d_%d_%s", chatID, msgID, sanitizeMediaFilename(filename)))
}

// findCachedMediaMap scans a media directory once and maps "<chatID>_<msgID>"
// to an already-downloaded file path on disk.
func findCachedMediaMap(dir string) map[string]string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".tmp") {
			continue
		}
		// Match "<chatID>_<msgID>_<rest>" or "<chatID>_<msgID>.<ext>"
		first := strings.IndexByte(name, '_')
		if first <= 0 {
			continue
		}
		rest := name[first+1:]
		sep := strings.IndexAny(rest, "_.")
		if sep <= 0 {
			continue
		}
		if _, err := strconv.ParseInt(name[:first], 10, 64); err != nil {
			continue
		}
		if _, err := strconv.Atoi(rest[:sep]); err != nil {
			continue
		}
		key := name[:first+1+sep]
		full := filepath.Join(dir, name)
		// Prefer the named "<chatID>_<msgID>_<filename>" over "<chatID>_<msgID>.<ext>".
		if prev, exists := out[key]; !exists || (strings.HasPrefix(rest[sep:], "_") && !strings.Contains(filepath.Base(prev)[first+1:], "_")) {
			out[key] = full
		}
	}
	return out
}

func (a *account) downloadIncomingImage(ctx context.Context, chatID int64, msgID int, info *imageMediaInfo) (string, error) {
	if a.mgr == nil || strings.TrimSpace(a.mgr.DataDir) == "" || a.api == nil {
		return "", fmt.Errorf("media download unavailable")
	}
	dir := filepath.Join(a.mgr.DataDir, "media", a.cfg.AccountID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, fmt.Sprintf("%d_%d%s", chatID, msgID, info.ext))
	if _, err := downloader.NewDownloader().Download(a.api, info.loc).ToPath(ctx, dest); err != nil {
		_ = os.Remove(dest)
		return "", err
	}
	return dest, nil
}

// DownloadMedia downloads any Telegram file or image attachment for (chatID, msgID)
// on demand, reusing the local disk cache if already downloaded.
func (a *account) DownloadMedia(ctx context.Context, chatID int64, msgID int) (*core.DownloadedMedia, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	if a.mgr == nil || strings.TrimSpace(a.mgr.DataDir) == "" {
		return nil, fmt.Errorf("telegram: media download unavailable (no data dir)")
	}
	if msgID <= 0 {
		return nil, fmt.Errorf("telegram: msg_id must be positive")
	}
	msg, err := a.fetchSingleMessage(ctx, chatID, msgID)
	if err != nil {
		return nil, err
	}
	dl, err := extractDownloadableMedia(msg, maxDownloadMediaBytes)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(a.mgr.DataDir, "media", a.cfg.AccountID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dest := mediaDestPath(a.mgr.DataDir, a.cfg.AccountID, chatID, msgID, dl.filename)
	if cached := cachedMediaPath(dir, chatID, msgID); cached != "" {
		if st, err := os.Stat(cached); err == nil && !st.IsDir() && st.Size() > 0 {
			return &core.DownloadedMedia{
				Path:      cached,
				Filename:  dl.filename,
				MIME:      dl.mime,
				SizeBytes: st.Size(),
				IsImage:   dl.isImage,
			}, nil
		}
	}
	if st, err := os.Stat(dest); err == nil && !st.IsDir() && st.Size() > 0 && (dl.size <= 0 || st.Size() == dl.size) {
		return &core.DownloadedMedia{
			Path:      dest,
			Filename:  dl.filename,
			MIME:      dl.mime,
			SizeBytes: st.Size(),
			IsImage:   dl.isImage,
		}, nil
	}
	tmp := dest + ".tmp"
	if _, err := downloader.NewDownloader().Download(a.api, dl.loc).ToPath(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	sz := dl.size
	if st, err := os.Stat(dest); err == nil {
		sz = st.Size()
	}
	return &core.DownloadedMedia{
		Path:      dest,
		Filename:  dl.filename,
		MIME:      dl.mime,
		SizeBytes: sz,
		IsImage:   dl.isImage,
	}, nil
}

func (a *account) fetchSingleMessage(ctx context.Context, chatID int64, msgID int) (*tg.Message, error) {
	peer, _, err := a.resolvePeer(ctx, chatID)
	if err != nil {
		return nil, err
	}
	res, err := withFloodRetry(ctx, realSleep, func() (tg.MessagesMessagesClass, error) {
		if ch, ok := peer.(*tg.InputPeerChannel); ok {
			return a.api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash},
				ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
			})
		}
		return a.api.MessagesGetMessages(ctx, []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}})
	})
	if err != nil {
		return nil, err
	}
	var msgs []tg.MessageClass
	switch r := res.(type) {
	case *tg.MessagesMessages:
		msgs = r.Messages
	case *tg.MessagesMessagesSlice:
		msgs = r.Messages
	case *tg.MessagesChannelMessages:
		msgs = r.Messages
	}
	for _, mc := range msgs {
		if m, ok := mc.(*tg.Message); ok && m.ID == msgID {
			return m, nil
		}
	}
	return nil, fmt.Errorf("telegram: message %d not found in chat %d", msgID, chatID)
}

// cachedMediaPath returns an already-downloaded file for chatID/msgID, if any.
func cachedMediaPath(dir string, chatID int64, msgID int) string {
	cached := findCachedMediaMap(dir)
	if len(cached) == 0 {
		return ""
	}
	return cached[fmt.Sprintf("%d_%d", chatID, msgID)]
}
