package adminapi

import (
	"strings"
	"testing"
)

// Taps must be mapped with the live layout viewport reported by input scans,
// not a stale viewport carried by frames.
func TestMiniAppBrowserMapsTapsWithLiveViewport(t *testing.T) {
	html := string(miniappBrowserHTML)
	start := strings.Index(html, "function mapCoords(")
	if start < 0 {
		t.Fatal("mapCoords not found")
	}
	body := html[start:]
	if end := strings.Index(body, "\n  }"); end > 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "overlayVP.w") || !strings.Contains(body, "overlayVP.h") {
		t.Fatalf("mapCoords does not prefer the live input-scan viewport:\n%s", body)
	}
}
