package telegram

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
)

const maxIncomingImageBytes = 10 * 1024 * 1024 // 10 MB

type imageMediaInfo struct {
	loc  tg.InputFileLocationClass
	ext  string
	mime string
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
		var bestType string
		var bestSize int
		for _, sz := range photo.Sizes {
			switch s := sz.(type) {
			case *tg.PhotoSize:
				if s.Size <= maxIncomingImageBytes && s.Size >= bestSize {
					bestSize = s.Size
					bestType = s.Type
				}
			case *tg.PhotoSizeProgressive:
				if len(s.Sizes) > 0 {
					last := s.Sizes[len(s.Sizes)-1]
					if last <= maxIncomingImageBytes && last >= bestSize {
						bestSize = last
						bestType = s.Type
					}
				}
			}
		}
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

func allowedImageExt(mime string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mime)) {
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
