package pipeline

import (
	"strings"
	"testing"
)

func TestSplitBubbles(t *testing.T) {
	// Blank-line separated paragraphs become separate bubbles.
	out := SplitBubbles("第一句\n\n第二句\n\n第三句")
	if len(out) != 3 {
		t.Fatalf("got %v", out)
	}
	// Long structured text stays one message (Telegram limit permitting).
	long := strings.Repeat("這是很長的一句話。", 60)
	out = SplitBubbles(long)
	if len(out) != 1 {
		t.Fatalf("long text should stay one message, got %d", len(out))
	}
	for _, b := range out {
		if len([]rune(b)) > telegramMaxRune {
			t.Fatalf("bubble too long: %d", len([]rune(b)))
		}
	}
	if got := SplitBubbles(""); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
}
