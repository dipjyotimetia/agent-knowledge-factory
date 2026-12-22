package sections

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Link is one Markdown link of a body. Target is the destination, without
// angle brackets, a title or escaping backslashes. Start and End are the byte offsets of
// the whole link, so a caller can tell which section holds it.
type Link struct {
	Target     string
	Start, End int
}

var (
	// bracketRE matches link text: it may wrap a line and hold one level of
	// nested brackets.
	bracketRE = regexp.MustCompile(`\[(?:[^\[\]]|\[[^\[\]]*\])*\]`)
	// destRE matches "(target "title")" directly after link text. A bare
	// target may hold balanced parentheses.
	destRE = regexp.MustCompile(`(?s)^\([ \t]*\n?[ \t]*(?:<([^<>\n]+)>|((?:[^()\s<]|\([^()\s]*\))(?:[^()\s]|\([^()\s]*\))*))(?:\s+(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\((?:[^()\\]|\\.)*\)))?\s*\)`)
	// labelRE matches "[label]" or "[]" directly after link text.
	labelRE = regexp.MustCompile(`^\[[^\[\]]*\]`)
	// definitionRE matches a link reference definition line, also in a list
	// item or a quote.
	definitionRE = regexp.MustCompile(`(?m)^[ \t]*(?:(?:[-*+>]|\d{1,9}[.)])[ \t]+)*\[([^\[\]\n]+)\]:[ \t]*(?:<([^<>\n]+)>|([^\s<]\S*))`)
	blankLineRE  = regexp.MustCompile(`\n[ \t\r]*\n`)
	escapeRE     = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")
)

// Links returns the links of body that a Markdown reader renders, in order:
// inline links and the three spellings of a reference link ([text][label],
// [label][] and [label]) whose definition is in the body. A link inside code
// or an HTML comment is text, not a link, and neither is one whose opening
// bracket is escaped. It is the one reading of links that knowledge edges,
// bundle links and context assembly share, so they cannot disagree on what a
// page links to.
func Links(body string) []Link {
	links, _ := LinksWith(body, nil)
	return links
}

// Definitions are the link reference definitions of a text, by label.
type Definitions map[string]string

// Add adds the definitions of body. The first one of a label wins, so texts
// are added in page order.
func (d Definitions) Add(body string) {
	if strings.Contains(body, "]:") {
		d.read(body, maskCode(body))
	}
}

// read adds the definitions of body and returns where they are.
func (d Definitions) read(body, masked string) [][2]int {
	var spans [][2]int
	for _, m := range definitionRE.FindAllStringSubmatchIndex(masked, -1) {
		label := linkLabel(body[m[2]:m[3]])
		if label == "" || strings.HasPrefix(label, "^") { // a footnote
			continue
		}
		spans = append(spans, [2]int{m[0], m[1]})
		if _, dup := d[label]; !dup {
			d[label] = pick(body, m[4:8])
		}
	}
	return spans
}

// LinksWith reads one section of a page as Links does. page holds the
// definitions of the whole page, which usually stand at its end, in another
// section. open reports a reference that neither page nor body defines, so a
// caller with one section at hand knows when it needs the rest of the page.
func LinksWith(body string, page Definitions) (links []Link, open bool) {
	if !strings.Contains(body, "[") {
		return nil, false
	}
	masked := maskCode(body)
	defs := Definitions{}
	maps.Copy(defs, page)
	spans := defs.read(body, masked)
	for pos := 0; pos < len(masked); {
		at := bracketRE.FindStringIndex(masked[pos:])
		if at == nil {
			break
		}
		start, end := pos+at[0], pos+at[1]
		if len(spans) > 0 && start >= spans[0][0] {
			// Definitions are lines of their own, not links.
			pos = max(pos, spans[0][1])
			spans = spans[1:]
			continue
		}
		if escaped(masked, start) || blankLineRE.MatchString(masked[start:end]) {
			pos = start + 1
			continue
		}
		rest := masked[end:]
		if m := destRE.FindStringSubmatchIndex(rest); m != nil {
			links = append(links, Link{Target: pick(body[end:], m[2:6]), Start: start, End: end + m[1]})
			pos = end + m[1]
			continue
		}
		label, stop := body[start+1:end-1], end
		if m := labelRE.FindStringIndex(rest); m != nil {
			if explicit := body[end+1 : end+m[1]-1]; strings.TrimSpace(explicit) != "" {
				label = explicit
			}
			stop = end + m[1]
		}
		label = linkLabel(label)
		if target, ok := defs[label]; ok {
			links = append(links, Link{Target: target, Start: start, End: stop})
			pos = stop
			continue
		}
		// A task list box and a footnote are not references.
		if label != "" && label != "x" && !strings.HasPrefix(label, "^") {
			open = true
		}
		// Not a link: brackets inside it may still be one.
		pos = start + 1
	}
	return links, open
}

// pick returns the text of the first group of two that matched, a link
// target, without the backslashes that escape punctuation.
func pick(s string, m []int) string {
	if m[0] < 0 {
		m = m[2:]
	}
	return escapeRE.ReplaceAllString(s[m[0]:m[1]], "$1")
}

func linkLabel(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// escaped reports whether an odd run of backslashes precedes s[at].
func escaped(s string, at int) bool {
	n := 0
	for at-n > 0 && s[at-n-1] == '\\' {
		n++
	}
	return n%2 == 1
}

// listItemRE matches the marker of a list item.
var listItemRE = regexp.MustCompile(`^\s*(?:[-*+]|\d{1,9}[.)])(?:\s|$)`)

// maskCode returns body with fenced and indented code, code spans and HTML
// comments overwritten by spaces. Newlines and every byte offset are kept.
func maskCode(body string) string {
	b := []byte(body)
	maskBlocks(b, body)
	maskSpans(b)
	return string(b)
}

func blank(b []byte, start, end int) {
	for i := start; i < end; i++ {
		if b[i] != '\n' {
			b[i] = ' '
		}
	}
}

// maskBlocks masks what takes whole lines: fences, indented code and a
// comment that opens a line. A fence line indented by more than three spaces
// is one only inside a list item, whose content is indented; elsewhere the
// same line is indented code.
func maskBlocks(b []byte, body string) {
	var fence Fence
	comment := 0       // end of the comment block being skipped
	inList := false    // the line may belong to a list item
	afterBlank := true // the previous line is blank or code, so code may start
	for _, ln := range splitLines(body) {
		if ln.start < comment {
			continue
		}
		text := strings.TrimSuffix(body[ln.start:ln.end], "\r")
		trimmed := strings.TrimLeft(text, " \t")
		deep := strings.HasPrefix(text, "    ") || strings.HasPrefix(text[:len(text)-len(trimmed)], "\t")
		if fence.Open() != "" || inList || !deep {
			line := text
			if inList {
				line = trimmed
				if m := listItemRE.FindString(line); m != "" && fence.Open() == "" {
					line = strings.TrimLeft(line[len(m):], " \t") // "- ```"
				}
			}
			if fence.Line(line) {
				blank(b, ln.start, ln.end)
				afterBlank = true
				continue
			}
		}
		if trimmed == "" {
			afterBlank = true
			continue
		}
		item := listItemRE.MatchString(text)
		if deep && afterBlank && !inList {
			blank(b, ln.start, ln.end)
			continue
		}
		if item && !deep {
			inList = true
			// The item may open a fence on its own line.
			rest := strings.TrimLeft(text[len(listItemRE.FindString(text)):], " \t")
			if fence.Line(rest) {
				blank(b, ln.start, ln.end)
				continue
			}
		} else if inList && afterBlank && len(trimmed) == len(text) {
			inList = false
		}
		afterBlank = false
		if !deep && strings.HasPrefix(trimmed, "<!--") {
			at := ln.start + len(text) - len(trimmed)
			comment = commentEnd(body, at)
			if comment < 0 {
				// A renderer shows nothing after an unclosed comment block.
				comment = len(body)
			}
			blank(b, at, comment)
		}
	}
}

// commentEnd is the end of the HTML comment that opens at s[at:], or -1.
func commentEnd(s string, at int) int {
	if i := strings.Index(s[at+len("<!--"):], "-->"); i >= 0 {
		return at + len("<!--") + i + len("-->")
	}
	return -1
}

// maskSpans masks code spans and comments inside a line, whichever opens
// first. A code span closes at the next backtick run of the same length in
// the same paragraph; one that does not close is literal text.
func maskSpans(b []byte) {
	s := string(b)
	type run struct{ start, end, next int }
	var runs []run
	breaks, p := blankLineRE.FindAllStringIndex(s, -1), 0
	last := map[int]int{} // run length -> its latest run in this paragraph
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		for p < len(breaks) && breaks[p][0] < i {
			p++
			clear(last)
		}
		if k, ok := last[j-i]; ok {
			runs[k].next = len(runs)
		}
		last[j-i] = len(runs)
		runs = append(runs, run{i, j, -1})
		i = j
	}
	open := strings.Index(s, "<!--")
	for at, r := 0, 0; ; {
		if open >= 0 && open < at {
			if open = strings.Index(s[at:], "<!--"); open >= 0 {
				open += at
			}
		}
		for r < len(runs) && (runs[r].start < at || runs[r].next < 0 || escaped(s, runs[r].start)) {
			r++
		}
		switch {
		case r < len(runs) && (open < 0 || runs[r].start < open):
			at = runs[runs[r].next].end
			blank(b, runs[r].start, at)
		case open >= 0:
			end := commentEnd(s, open)
			if end < 0 {
				open = -1
				continue
			}
			blank(b, open, end)
			at = end
		default:
			return
		}
	}
}

// LinkPath splits a link target into its path and its fragment, without the
// "#". A query is dropped and the path is percent-decoded when it decodes.
// The fragment is left as written, as Anchor reads it.
func LinkPath(target string) (path, fragment string) {
	path, fragment, _ = strings.Cut(strings.TrimSpace(target), "#")
	if strings.Contains(path, "://") {
		return path, fragment
	}
	path, _, _ = strings.Cut(path, "?")
	if dec, err := url.PathUnescape(path); err == nil && !strings.ContainsRune(dec, 0) {
		path = dec
	}
	return path, fragment
}

// headingText is the rendered text of a heading title: a link reads as its
// text and emphasis markers are dropped. Underscores in a code span are kept.
func headingText(title string) string {
	// The definition of a reference link is elsewhere, but "[text][label]" in
	// a heading is nothing else.
	title = headingRefRE.ReplaceAllString(title, "$1")
	for _, l := range slices.Backward(Links(title)) {
		if at := bracketRE.FindStringIndex(title[l.Start:l.End]); at != nil {
			title = title[:l.Start] + title[l.Start+at[0]+1:l.Start+at[1]-1] + title[l.End:]
		}
	}
	if strings.Contains(title, "`") {
		return title
	}
	// The match ends on the separator after the emphasis, which the next one
	// needs in front of it, so a second pass takes the ones between.
	for range 2 {
		title = underscoreRE.ReplaceAllString(title, "$1$3$4")
	}
	return title
}

var headingRefRE = regexp.MustCompile(`\[([^\[\]]+)\]\[[^\[\]]*\]`)

// underscoreRE matches _emphasis_ and __strong__ between word boundaries. An
// underscore inside a word, as in snake_case, is not emphasis.
var underscoreRE = regexp.MustCompile(`(^|[^\pL\pN_])(__?)([^_\s](?:[^_]*[^_\s])?)__?($|[^\pL\pN_])`)
