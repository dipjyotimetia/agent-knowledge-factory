package frontmatter

import (
	"strings"
	"testing"
)

func TestSplitAcceptsEveryClosingLineEnding(t *testing.T) {
	for _, tc := range []struct {
		in, fm, body string
		has          bool
	}{
		{"---\nk: v\n---\nbody", "k: v", "body", true},
		{"---\r\nk: v\r\n---\r\nbody", "k: v", "body", true},
		// The closing delimiter is the last line, with no newline after it.
		{"---\nk: v\n---", "k: v", "", true},
		{"---\r\nk: v\r\n---", "k: v", "", true},
		{"---\n---\nbody", "", "body", true},
		{"---\nk: v\n", "", "---\nk: v\n", false},
		{"---\nk: v\n----\nbody", "", "---\nk: v\n----\nbody", false},
		{"no frontmatter", "", "no frontmatter", false},
		// A byte order mark or blank lines before the delimiter are tolerated.
		{"\ufeff---\nk: v\n---\nbody", "k: v", "body", true},
		{"\n\n---\nk: v\n---\nbody", "k: v", "body", true},
		{"\ufeff \r\n\t\n---\r\nk: v\r\n---\r\nbody", "k: v", "body", true},
		{"\ufeff# Readme\n", "", "\ufeff# Readme\n", false},
		{"\n\n# Readme\n---\nk: v\n---\n", "", "\n\n# Readme\n---\nk: v\n---\n", false},
	} {
		fm, body, has := Split(tc.in)
		if fm != tc.fm || body != tc.body || has != tc.has {
			t.Fatalf("%q: got %q %q %v", tc.in, fm, body, has)
		}
	}
}

// After blank lines, an unclosed "---" is a horizontal rule: the file has no
// frontmatter and is not reported as unclosed. At byte 0, or after a byte
// order mark, an unclosed delimiter still opens a block.
func TestOpensIsLenientOnlyAfterBlankLines(t *testing.T) {
	for _, tc := range []struct {
		in    string
		opens bool
	}{
		{"\n\n---\n\nSome prose.\n", false},
		{"\n---\nk: v\n---\nbody", true},
		{"---\nk: v\n", true},
		{"\ufeff---\nk: v\n", true},
		{"\ufeff\n---\nprose\n", false},
		{"# Title\n", false},
	} {
		if got := Opens(tc.in); got != tc.opens {
			t.Fatalf("%q: Opens = %v", tc.in, got)
		}
	}
}

// Bounds are offsets into the original text, byte order mark and blank lines
// included, and the body is a suffix of it.
func TestBoundsAreOffsetsIntoTheOriginal(t *testing.T) {
	for _, in := range []string{"---\nk: v\n---\nbody", "\ufeff---\nk: v\n---\nbody", "\ufeff\r\n\n---\r\nk: v\r\n---\r\nbody", "\n---\nk: v\n---"} {
		fs, fe, bs, ok := Bounds(in)
		if !ok {
			t.Fatalf("%q: no frontmatter", in)
		}
		if got := in[fs:fe]; got != "k: v\n" && got != "k: v\r\n" {
			t.Fatalf("%q: frontmatter %q", in, got)
		}
		fm, body, _ := Split(in)
		if fm != "k: v" || body != in[bs:] || !strings.HasSuffix(in, body) {
			t.Fatalf("%q: split %q %q, body at %d", in, fm, body, bs)
		}
	}
}

func TestParseRefusesDuplicatesAndCustomTags(t *testing.T) {
	if meta, problems := Parse("a: 1\nb: {c: 1, c: 2}"); meta != nil || len(problems) == 0 {
		t.Fatalf("duplicate accepted: %v %v", meta, problems)
	}
	if meta, problems := Parse("a: !custom 1"); meta != nil || len(problems) == 0 {
		t.Fatalf("custom tag accepted: %v %v", meta, problems)
	}
	if meta, problems := Parse("- a"); meta != nil || len(problems) == 0 {
		t.Fatalf("sequence accepted: %v %v", meta, problems)
	}
	meta, problems := Parse("name: x")
	if len(problems) != 0 || meta["name"] != "x" {
		t.Fatalf("%v %v", meta, problems)
	}
}
