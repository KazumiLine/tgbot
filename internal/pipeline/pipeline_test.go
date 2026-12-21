package pipeline

import (
	"strings"
	"testing"
)

func TestSplitBubbles(t *testing.T) {
	out := SplitBubbles("第一句\n第二句\n\n第三句")
	if len(out) != 3 {
		t.Fatalf("got %v", out)
	}
	long := strings.Repeat("這是很長的一句話。", 60)
	out = SplitBubbles(long)
	if len(out) < 2 {
		t.Fatalf("long text should split, got %d", len(out))
	}
	for _, b := range out {
		if len([]rune(b)) > 300 {
			t.Fatalf("bubble too long: %d", len([]rune(b)))
		}
	}
	if got := SplitBubbles(""); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
}
