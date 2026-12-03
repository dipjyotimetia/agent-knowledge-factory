package sources

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPurgeReasonTruncatesOnRuneBoundary(t *testing.T) {
	got := purgeReason(strings.Repeat("é", 40))
	if !utf8.ValidString(got) || len(got) > 48 {
		t.Fatalf("purgeReason = %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
}
