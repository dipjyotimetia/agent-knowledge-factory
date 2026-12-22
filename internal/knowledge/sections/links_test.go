package sections

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLinksReadsWhatAMarkdownReaderRenders(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"inline":                {"See [a](a.md) and [b](b.md#c).", []string{"a.md", "b.md#c"}},
		"titles":                {`[a](a.md "A") [b](b.md 'B') [c](c.md (C))`, []string{"a.md", "b.md", "c.md"}},
		"angle brackets":        {"[a](<my page.md>)", []string{"my page.md"}},
		"parentheses in target": {"[a](a_(b).md)", []string{"a_(b).md"}},
		"wrapped and nested":    {"[a\nlong [x] text](a.md)", []string{"a.md"}},
		"reference forms":       {"[t][A  b] [a B][] [a b]\n\n[a b]: a.md 'T'\n", []string{"a.md", "a.md", "a.md"}},
		"first definition wins": {"[a]\n\n[a]: one.md\n[a]: two.md\n", []string{"one.md"}},
		"no definition":         {"[a] and [b][c] and [ ] done", nil},
		"definition alone":      {"[a]: a.md\n", nil},
		"footnote":              {"Text[^1].\n\n[^1]: a.md\n", nil},
		"fenced code":           {"```\n[a](a.md)\n```\n[b](b.md)", []string{"b.md"}},
		"code span":             {"`[a](a.md)` ``x ` [c](c.md)`` [b](b.md)", []string{"b.md"}},
		"unclosed backtick":     {"a ` tick [b](b.md)", []string{"b.md"}},
		"tick in a paragraph":   {"one ` tick\n\n[b](b.md) and ` tick", []string{"b.md"}},
		"comment":               {"<!-- [a](a.md)\n[c](c.md) --> [b](b.md)", []string{"b.md"}},
		"escaped":               {`\[a](a.md) \\[b](b.md)`, []string{"b.md"}},
		"text across paragraph": {"[a\n\nb](a.md)", nil},
		"fence in a list":       {"1. item\n\n    ```md\n\n    [x](a.md)\n\n    ```\n\n    [b](b.md)", []string{"b.md"}},
		"fence on an item line": {"- ```\n  [x](a.md)\n  ```\n- [b](b.md)", []string{"b.md"}},
		"indented code":         {"Text.\n\n    [x](a.md)\n\n\t[x](a.md)\n\n[b](b.md)", []string{"b.md"}},
		"indented continuation": {"Text\n    [b](b.md)", []string{"b.md"}},
		"nested list":           {"- a\n\n    - [b](b.md)\n\n        [c](c.md)", []string{"b.md", "c.md"}},
		"code after a list":     {"- a\n\nText.\n\n    [x](a.md)", nil},
		"fence in a comment":    {"<!--\n```\n-->\n\n[b](b.md)", []string{"b.md"}},
		"tick in a comment":     {"<!-- it`s --> see [b](b.md) and ` x", []string{"b.md"}},
		"comment in code":       {"`<!--` [b](b.md) `-->`", []string{"b.md"}},
		"comment never closed":  {"[b](b.md)\n\n<!-- [x](a.md)", []string{"b.md"}},
		"inline, never closed":  {"a <!-- b [b](b.md)", []string{"b.md"}},
		"escaped quote":         {`[b](b.md "say \"hi\"") [c](c.md)`, []string{"b.md", "c.md"}},
		"escaped target":        {`[b](foo\_bar.md)`, []string{"foo_bar.md"}},
		"definition in a list":  {"[b]\n\n- [b]: b.md\n", []string{"b.md"}},
		"code in link text":     {"[`a`](a.md)", []string{"a.md"}},
	} {
		var got []string
		for _, l := range Links(tc.body) {
			got = append(got, l.Target)
			if l.Start < 0 || l.End > len(tc.body) || tc.body[l.Start] != '[' {
				t.Errorf("%s: span %d:%d", name, l.Start, l.End)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// Page text is written by whoever controls the source, so no shape of it may
// make the scan slow.
func TestLinksStaysFastOnHostileText(t *testing.T) {
	for _, unit := range []string{"[", "[a", "[a](", "[a](b \"", "`", "`` ` ", "<!--", "[a][", "[[a]", "[a]\n\n", "[a]: b\n", "[a](<", "\\[", "`a` ", "- ", "    a\n\n", "[a](b \"\\"} {
		start := time.Now()
		Links(strings.Repeat(unit, 1<<18/len(unit)) + "<!--")
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%q took %v", unit, d)
		}
	}
}

// A section does not hold the definitions at the end of its page.
func TestLinksWithTakesTheDefinitionsOfThePage(t *testing.T) {
	section := "See [the runbook][rb]."
	if links, open := LinksWith(section, nil); len(links) != 0 || !open {
		t.Fatalf("%v %v", links, open)
	}
	page := Definitions{}
	page.Add("Text.\n\n```\n[rb]: code.md\n```\n\n[rb]: a.md")
	page.Add("[rb]: later.md")
	if links, open := LinksWith(section, page); len(links) != 1 || links[0].Target != "a.md" || open {
		t.Fatalf("%v %v", links, open)
	}
	if _, open := LinksWith("- [ ] a\n- [x] b[^1] `m[k]`", nil); open {
		t.Fatal("a task list, a footnote or code was read as a reference")
	}
}

func TestLinkPath(t *testing.T) {
	for in, want := range map[string][2]string{
		"a.md":            {"a.md", ""},
		"a%20b.md#x%20y":  {"a b.md", "x%20y"},
		"a.md?plain=1#x":  {"a.md", "x"},
		"#x":              {"", "x"},
		"100%.md":         {"100%.md", ""},
		"a%00.md":         {"a%00.md", ""},
		"https://x/a?b#c": {"https://x/a?b", "c"},
	} {
		if p, f := LinkPath(in); p != want[0] || f != want[1] {
			t.Errorf("%s: %q %q", in, p, f)
		}
	}
}

func TestPathNames(t *testing.T) {
	for _, tc := range []struct {
		path, fragment string
		want           bool
	}{
		{"Run > Roll back", "roll-back", true},
		{"Run > Roll back", "run", true},
		{"Run > Roll back", "Roll%2Dback", true},
		{"The [first](a.md) _step_", "the-first-step", true},
		{"_One_ _Two_", "one-two", true},
		{"[Roll back][fix] now", "roll-back-now", true},
		{"Use snake_case", "use-snake_case", true},
		{"Run", "", false},
		{"Run", "run-1", false},
		{"Run", strings.Repeat("r", MaxAnchor+1), false},
	} {
		if got := PathNames(tc.path, tc.fragment); got != tc.want {
			t.Errorf("%q #%s: %v", tc.path, tc.fragment, got)
		}
	}
}
