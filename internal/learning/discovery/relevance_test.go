package discovery

import (
	"strings"
	"testing"
)

func TestChangeRelevance(t *testing.T) {
	item := "Published outbox rows are deleted after 14 days. The `money.amount` field is decimal text."
	for _, tc := range []struct {
		name, previous, current, want string
	}{
		{"a number the item states", "retention: 14 days\n", "retention: 30 days\n", RelevanceTouches},
		{"an identifier part the item names", `{"name": "money.currency"}` + "\n", `{"name": "money.amount2"}` + "\n", RelevanceTouches},
		{"a long word the item uses", "Rows are deleted nightly.\n", "Rows are archived nightly.\n", RelevanceTouches},
		{"an unrelated identifier", "footer_note: v1\nretention: 14 days\n", "footer_note: v2\nretention: 14 days\n", RelevanceUnrelated},
		{"an unrelated sentence", "Contact the platform guild.\n", "Contact the reliability guild.\n", RelevanceUnrelated},
		{"only whitespace and order", "a: 1\n  b:   2\n", "  b: 2\na: 1\n\n", RelevanceFormatOnly},
		{"a changed line with nothing distinctive", "see it\n", "see that\n", RelevanceTouches},
		{"an appended line about the item", "x\n", "x\nOutbox rows now kept 30 days.\n", RelevanceTouches},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChangeRelevance(tc.previous, tc.current, item); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
	// Past the size bound the change is relevant, whatever it holds.
	big := strings.Repeat("footer_note: v1\n", MaxRelevanceBytes/16+1)
	if got := ChangeRelevance(big, "footer_note: v2\n", item); got != RelevanceTouches {
		t.Fatalf("oversized change: %s", got)
	}
	if got := ChangeRelevance("footer_note: v1\n", "footer_note: v2\n", strings.Repeat("x", MaxRelevanceBytes+1)); got != RelevanceTouches {
		t.Fatalf("oversized item: %s", got)
	}
}

func TestDistinctiveTokens(t *testing.T) {
	for tok, want := range map[string]bool{
		"movementId": true, "money.amount": true, "KAFKA_VALUE_FORMAT": true, "AUD": true, "14": true, "2026-12-01": true,
		"v2": true, "settlement": true, "the": false, "rows": false, "7": false, "string": false, "Description": false, "Payment": true,
	} {
		if got := distinctive(tok); got != want {
			t.Errorf("%q: %v", tok, got)
		}
	}
}
