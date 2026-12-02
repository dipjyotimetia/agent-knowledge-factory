package investigation

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClipTextKeepsRuneBoundaries(t *testing.T) {
	// Each rune is three bytes, so a byte cut at 1200 lands mid-rune.
	in := strings.Repeat("€", 500)
	for _, n := range []int{1, 2, 3, 4, 400, 1199, 1200} {
		got := clipText(in, n)
		if !utf8.ValidString(got) || len(got) > n {
			t.Fatalf("clipText(%d) = %d bytes, valid=%v", n, len(got), utf8.ValidString(got))
		}
	}
	if got := clipText("short", 10); got != "short" {
		t.Fatalf("short text changed: %q", got)
	}
}
