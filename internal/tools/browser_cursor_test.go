package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBrowserLastURLPersistAndFilter(t *testing.T) {
	dir := t.TempDir()

	if got := loadBrowserLastURL(dir); got != "" {
		t.Fatalf("expected empty initially, got %q", got)
	}

	for _, bad := range []string{"", "   ", "about:blank", "chrome://settings", "file:///etc/passwd", "javascript:alert(1)", "http://", "https://"} {
		if isPersistableBrowserURL(bad) {
			t.Fatalf("expected %q not persistable", bad)
		}
		saveBrowserLastURL(dir, bad)
	}
	if got := loadBrowserLastURL(dir); got != "" {
		t.Fatalf("non-http URLs should not have been saved, got %q", got)
	}

	saveBrowserLastURL(dir, "https://console.surfercloud.com/uhost/list?tab=1")
	if got := loadBrowserLastURL(dir); got != "https://console.surfercloud.com/uhost/list?tab=1" {
		t.Fatalf("unexpected saved url: %q", got)
	}

	saveBrowserLastURL(dir, "about:blank")
	if got := loadBrowserLastURL(dir); got != "https://console.surfercloud.com/uhost/list?tab=1" {
		t.Fatalf("about:blank overwrote valid url: %q", got)
	}

	if err := os.WriteFile(filepath.Join(dir, "last_url.txt"), []byte("file:///tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadBrowserLastURL(dir); got != "" {
		t.Fatalf("expected invalid file content to be ignored, got %q", got)
	}
}
