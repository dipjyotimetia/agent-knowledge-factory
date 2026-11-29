package feedback

import (
	"strings"
	"testing"
)

// 29-D: addition, deletion and replacement are told apart, whitespace is not an
// edit, and the digest is stable.
func Test29DDiffKinds(t *testing.T) {
	base := "alpha\nbeta\ngamma\n"
	cases := []struct {
		name            string
		to              string
		kind            string
		removed, added  []string
		changes         int
		unchangedDigest bool
	}{
		{"addition", "alpha\nbeta\nNEW LINE\ngamma\n", ChangeAddition, nil, []string{"NEW LINE"}, 1, false},
		{"deletion", "alpha\ngamma\n", ChangeDeletion, []string{"beta"}, nil, 1, false},
		{"replacement", "alpha\nBETA2\ngamma\n", ChangeReplacement, []string{"beta"}, []string{"BETA2"}, 1, false},
		{"trailing-space-and-crlf-are-not-edits", "alpha  \r\nbeta\r\ngamma\r\n", "", nil, nil, 0, true},
		{"blank-lines-only", "alpha\n\nbeta\ngamma\n", "", nil, nil, 0, true},
		{"unchanged", base, "", nil, nil, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DiffFile("a.md", StageReviewEdit, base, true, tc.to, true)
			if len(got) != tc.changes {
				t.Fatalf("changes = %d (%+v), want %d", len(got), got, tc.changes)
			}
			if tc.changes == 0 {
				return
			}
			c := got[0]
			if c.Kind != tc.kind || strings.Join(c.Removed, "|") != strings.Join(tc.removed, "|") || strings.Join(c.Added, "|") != strings.Join(tc.added, "|") {
				t.Fatalf("change = %+v", c)
			}
			again := DiffFile("a.md", StageReviewEdit, base, true, tc.to, true)
			if again[0].Digest != c.Digest || len(c.Digest) != 64 {
				t.Fatal("digest is not stable")
			}
			other := DiffFile("b.md", StageReviewEdit, base, true, tc.to, true)
			stage := DiffFile("a.md", StageMergeEdit, base, true, tc.to, true)
			if other[0].Digest == c.Digest || stage[0].Digest == c.Digest {
				t.Fatal("digest does not bind the path and stage")
			}
		})
	}
}

func Test29DDiffMissingFilesAndLargeInput(t *testing.T) {
	if got := DiffFile("new.md", StageReviewEdit, "", false, "created\n", true); len(got) != 1 || got[0].Kind != ChangeAddition {
		t.Fatalf("created file: %+v", got)
	}
	if got := DiffFile("old.md", StageMergeEdit, "removed\n", true, "", false); len(got) != 1 || got[0].Kind != ChangeDeletion {
		t.Fatalf("deleted file: %+v", got)
	}
	var a, b strings.Builder
	for i := 0; i < 900; i++ {
		a.WriteString("old line " + strings.Repeat("x", i%7) + "\n")
		b.WriteString("new line " + strings.Repeat("y", i%5) + "\n")
	}
	got := DiffFile("big.md", StageReviewEdit, a.String(), true, b.String(), true)
	if len(got) != 1 || got[0].Kind != ChangeReplacement || len(got[0].Added) > maxHunkLines {
		t.Fatalf("a very large region must be one bounded hunk: %d hunks", len(got))
	}
}

func Test29DExcerptIsBounded(t *testing.T) {
	c := newChange("a.md", StageReviewEdit, ChangeAddition, nil, []string{strings.Repeat("é", 400), "second"})
	if got := c.excerpt(); len(got) > maxExcerptBytes || !strings.Contains(got, "a.md") {
		t.Fatalf("excerpt %d bytes", len(got))
	}
	if !validUTF8(c.excerpt()) {
		t.Fatal("excerpt split a rune")
	}
}

func validUTF8(s string) bool { return strings.ToValidUTF8(s, "�") == s }
