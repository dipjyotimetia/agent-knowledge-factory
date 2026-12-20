package sections

import (
	"strings"
	"testing"
	"unicode/utf8"
)

const doc = "Intro text before any heading.\n\n# Contract\n\nTopic `movement-lifecycle-v1` is produced by the outbox.\n\n## Fields\n\n| a | b |\n\n```\n# not a heading\n```\n\n### Empty\n\n## Caveats\n\nDo not copy rows.\n"

// 34-A: the split is a pure function. Every section is the exact byte range it
// claims, ordinals are dense, identifiers are stable and carry the digest.
func Test34ASplitIsDeterministicAndSpansAreExact(t *testing.T) {
	a := Split(doc, 0)
	b := Split(doc, 0)
	if len(a) == 0 || len(a) != len(b) {
		t.Fatalf("sections: %d vs %d", len(a), len(b))
	}
	for i, s := range a {
		if s != b[i] {
			t.Fatalf("section %d differs between runs", i)
		}
		if s.Ordinal != i {
			t.Fatalf("ordinal %d at %d", s.Ordinal, i)
		}
		if doc[s.Start:s.End] != s.Text {
			t.Fatalf("span %d-%d is not the text of section %d", s.Start, s.End, i)
		}
		if s.Digest != Digest(s.Text) || s.ID != ID(i, s.Digest) {
			t.Fatalf("identifier of section %d", i)
		}
	}
	var paths []string
	for _, s := range a {
		paths = append(paths, s.HeadingPath)
	}
	want := []string{"", "Contract", "Contract > Fields", "Contract > Caveats"}
	if strings.Join(paths, "|") != strings.Join(want, "|") {
		t.Fatalf("heading paths = %q, want %q", paths, want)
	}
	if !strings.Contains(a[2].Text, "# not a heading") {
		t.Fatalf("a fenced line was treated as a heading: %q", a[2].Text)
	}
}

// 34-A: the identifier changes with the text and only then.
func Test34ASectionIdentifierTracksContent(t *testing.T) {
	a := Split("# A\n\nfirst paragraph\n", 0)
	b := Split("# A\n\nfirst paragraph\n", 0)
	c := Split("# A\n\nfirst paragraph changed\n", 0)
	if a[0].ID != b[0].ID || a[0].ID == c[0].ID {
		t.Fatalf("ids %s %s %s", a[0].ID, b[0].ID, c[0].ID)
	}
}

// 34-C: a section never exceeds the bound, splits at safe boundaries, never
// cuts a rune and covers all of the text.
func Test34CSectionsAreBoundedAndRuneSafe(t *testing.T) {
	para := strings.Repeat("alpha beta gamma delta. ", 30)
	body := "# Big\n\n" + para + "\n\n" + para + "\n\n" + strings.Repeat("界", 400) + "\n\n" + strings.Repeat("x", 3000)
	secs := Split(body, 512)
	if len(secs) < 5 {
		t.Fatalf("expected the body to be split, got %d", len(secs))
	}
	var joined strings.Builder
	for _, s := range secs {
		if len(s.Text) > 512 {
			t.Fatalf("section %d is %d bytes", s.Ordinal, len(s.Text))
		}
		if !utf8.ValidString(s.Text) {
			t.Fatalf("section %d is not valid UTF-8", s.Ordinal)
		}
		joined.WriteString(strings.ReplaceAll(s.Text, "\n", ""))
	}
	if got := strings.Count(joined.String(), "x"); got != 3000 {
		t.Fatalf("lost text: %d x", got)
	}
	if got := strings.Count(joined.String(), "界"); got != 400 {
		t.Fatalf("lost text: %d 界", got)
	}
}

func TestSplitBoundsSectionCountAndIgnoresBlankBodies(t *testing.T) {
	if got := Split("   \n\n  ", 0); len(got) != 0 {
		t.Fatalf("blank body: %v", got)
	}
	if got := Split("# Only heading\n", 0); len(got) != 0 {
		t.Fatalf("heading without text: %v", got)
	}
	var b strings.Builder
	for range MaxSections + 50 {
		b.WriteString("# h\n\ntext\n\n")
	}
	if got := Split(b.String(), 0); len(got) != MaxSections {
		t.Fatalf("sections = %d, want the cap %d", len(got), MaxSections)
	}
}

// balanced reports whether text has no fenced block left open.
func balanced(text string) bool {
	before, after := Wrap(text, "")
	return before == "" && after == ""
}

// A code block that fits in a section is not cut, even when a paragraph break
// inside it is the last one before the size bound.
func TestSplitDoesNotCutAFenceThatFits(t *testing.T) {
	code := "```go\n" + strings.Repeat("x := 1\n\n", 150) + "```\n"
	body := strings.Repeat("Prose sentence here.\n\n", 50) + code + "\nAfter the code.\n"
	secs := Split(body, 2048)
	if len(secs) < 2 {
		t.Fatalf("sections = %d", len(secs))
	}
	for _, s := range secs {
		if s.Text != body[s.Start:s.End] {
			t.Fatalf("span not exact: %+v", s)
		}
		if s.Fence != "" || !balanced(s.Text) {
			t.Fatalf("section %d cuts the fence (fence %q):\n%s", s.Ordinal, s.Fence, s.Text)
		}
	}
}

// A fenced block larger than a section is cut at line boundaries. The spans
// stay exact, and each section records the fence it starts inside, so Wrap
// gives a reader balanced Markdown.
func TestSplitRecordsTheFenceOfAnOversizeBlock(t *testing.T) {
	code := "```go title=main\n" + strings.Repeat("fmt.Println(\"line\")\n", 400) + "```\n"
	body := "Intro.\n\n" + code + "\nAfter.\n"
	secs := Split(body, 2048)
	if len(secs) < 4 {
		t.Fatalf("sections = %d", len(secs))
	}
	inside := 0
	for _, s := range secs {
		if s.Text != body[s.Start:s.End] || len(s.Text) > 2048 {
			t.Fatalf("span not exact or too large: %d %d-%d", len(s.Text), s.Start, s.End)
		}
		if s.Fence != "" {
			inside++
			if s.Fence != "```go title=main" {
				t.Fatalf("fence %q", s.Fence)
			}
		}
		before, after := Wrap(s.Text, s.Fence)
		if !balanced(before + s.Text + "\n" + after) {
			t.Fatalf("wrapped section %d is unbalanced:\n%s%s\n%s", s.Ordinal, before, s.Text, after)
		}
		if !strings.Contains(s.Text, "fmt.Println") && s.Fence != "" {
			t.Fatalf("a prose section claims a fence: %+v", s)
		}
	}
	if inside == 0 {
		t.Fatal("no section records the open fence")
	}
	if last := secs[len(secs)-1]; !strings.Contains(last.Text, "After.") {
		t.Fatalf("the prose after the block: %+v", last)
	}
}

// A closing run of '#' is stripped only when a space or tab precedes it.
func TestHeadingClosingSequence(t *testing.T) {
	for in, want := range map[string]string{
		"# C#":            "C#",
		"## F# notes":     "F# notes",
		"# Title ##":      "Title",
		"# Title #  ":     "Title",
		"# Title#":        "Title#",
		"# Issue \\#":     "Issue \\#",
		"### Ends in ###": "Ends in",
	} {
		_, got, ok := heading(in)
		if !ok || got != want {
			t.Errorf("heading(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	if _, _, ok := heading("# ###"); ok {
		t.Error("a heading of only a closing sequence has no title")
	}
}

// A backtick run indented four or more spaces is indented code, not a fence
// opener or closer (CommonMark allows at most three spaces), so a heading
// after it is still a heading, and inside a fence it does not close it.
func TestSplitIgnoresDeeplyIndentedFenceLines(t *testing.T) {
	for _, body := range []string{
		"# Run\n\n    ```\n    code\n\n# After\n\ntext\n",
		"# Run\n\n   ```sh\n    ```\n# not a heading\n```\n\n# After\n\ntext\n",
	} {
		var paths []string
		for _, s := range Split(body, 0) {
			paths = append(paths, s.HeadingPath)
		}
		if strings.Join(paths, "|") != "Run|After" {
			t.Fatalf("%q: heading paths = %q", body, paths)
		}
	}
}

// A fence closes only on the marker that opened it: "~~~" inside a backtick
// block is code, and a heading-like line after it is still code.
func TestSplitTracksTheFenceMarker(t *testing.T) {
	body := "# Run\n\n```sh\n~~~\n# not a heading\n```\n\n# After\n\ntext\n"
	var paths []string
	for _, s := range Split(body, 0) {
		paths = append(paths, s.HeadingPath)
	}
	if strings.Join(paths, "|") != "Run|After" {
		t.Fatalf("heading paths = %q", paths)
	}
}

// A link fragment resolves to the section of the heading whose GitHub-style
// slug it is. Repeated headings take -1, -2 in order, a heading with no text
// of its own resolves to the section beneath it, headings in fenced code are
// not headings, and a fragment that matches nothing resolves to nothing.
func TestAnchor(t *testing.T) {
	body := "Intro.\n\n# Late cut-off (UTC)\n\nOne.\n\n# Notes\n\nTwo.\n\n# Notes\n\nThree.\n\n```\n# Hidden\n```\n\n# Empty\n\n## Below\n\nFour.\n\n# Ünïcode_Name\n\nFive.\n"
	secs := Split(body, 0)
	at := func(text string) string {
		for _, s := range secs {
			if strings.Contains(s.Text, text) {
				return s.ID
			}
		}
		t.Fatalf("no section holds %q", text)
		return ""
	}
	for frag, want := range map[string]string{
		"late-cut-off-utc":               at("One."),
		"LATE-CUT-OFF-UTC":               at("One."),
		"late%2Dcut-off-utc":             at("One."),
		"notes":                          at("Two."),
		"notes-1":                        at("Three."),
		"empty":                          at("Four."),
		"below":                          at("Four."),
		"ünïcode_name":                   at("Five."),
		"hidden":                         "",
		"notes-2":                        "",
		"":                               "",
		"missing":                        "",
		strings.Repeat("a", MaxAnchor+1): "",
	} {
		got, ok := Anchor(body, secs, frag)
		if got != want || ok != (want != "") {
			t.Errorf("Anchor(%q) = %q %v, want %q", frag, got, ok, want)
		}
	}
	if Slug("Hello, World! v2") != "hello-world-v2" || Slug("Café x²") != "café-x²" || Slug("कि") != "कि" {
		t.Fatal(Slug("Hello, World! v2"), Slug("Café x²"), Slug("कि"))
	}
	// A heading with nothing beneath it does not resolve to its sibling.
	sib := "# Empty\n\n# Next\n\nText.\n"
	if id, ok := Anchor(sib, Split(sib, 0), "empty"); ok {
		t.Fatalf("empty heading resolved to %q", id)
	}
}
