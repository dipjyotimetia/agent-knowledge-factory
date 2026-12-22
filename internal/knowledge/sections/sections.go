// Package sections splits an approved Markdown body into stable, citable
// sections (section retrieval). The split is a pure function of the text and the size
// bound: the same body always yields the same sections, in the same order,
// with the same identifiers, so a citation stays valid for as long as the
// revision does. Nothing here reads a file, calls a service or executes
// content. Text is untrusted bytes.
package sections

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// InlineLinkRE matches an inline Markdown link `[text](target "title")`;
// group 1 is the target. It also matches inside code, which is what the path
// check of an Agent Skill wants. What a page links to is read by Links.
var InlineLinkRE = regexp.MustCompile(`\[[^\]\n]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

const (
	// DefaultMaxBytes is the default upper bound on one section's text.
	DefaultMaxBytes = 2048
	// MinMaxBytes and MaxMaxBytes bound the configurable size. A section must
	// be large enough to hold a useful paragraph and small enough that the
	// context budget can be enforced at section granularity.
	MinMaxBytes = 256
	MaxMaxBytes = 16384
	// MaxSections caps the sections of one item so a hostile body cannot
	// create unbounded rows.
	MaxSections = 2000
	// MaxHeadingPath bounds the stored heading path in bytes.
	MaxHeadingPath = 500
	// MaxFence bounds the stored opening fence line in bytes.
	MaxFence = 256
)

// Section is one citable span of an item's body. Text is exactly
// body[Start:End]. Digest is the SHA-256 of Text, which is the content address
// used by the embedding cache and the citation.
//
// Fence is the opening line (marker and info string, for example "```go") of
// the fenced code block that is still open at Start, or "" when Start is
// outside fenced code. The split prefers to cut outside fences, so this is set
// only when one fenced block is larger than a section. Text is never altered
// to balance a fence, because a citation promises the exact bytes; Wrap
// returns the lines a reader puts around Text instead.
type Section struct {
	Ordinal     int
	ID          string
	HeadingPath string
	Text        string
	Start       int
	End         int
	Digest      string
	Fence       string
}

// ID is the stable identifier of a section: its ordinal and a prefix of its
// content digest. It changes when the text changes and never otherwise.
func ID(ordinal int, digest string) string {
	if len(digest) < 12 {
		return fmt.Sprintf("s%d-%s", ordinal, digest)
	}
	return fmt.Sprintf("s%d-%s", ordinal, digest[:12])
}

// Digest is the lowercase hex SHA-256 of text.
func Digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// ClampMaxBytes returns n bounded to the supported range, or the default for 0.
func ClampMaxBytes(n int) int {
	switch {
	case n <= 0:
		return DefaultMaxBytes
	case n < MinMaxBytes:
		return MinMaxBytes
	case n > MaxMaxBytes:
		return MaxMaxBytes
	}
	return n
}

type line struct {
	start, end int // end excludes the newline
	next       int // start of the following line
}

// Split divides body at Markdown headings, then at paragraph, line and rune
// boundaries until every section is at most maxBytes. Fenced code is never
// scanned for headings. A heading with no text of its own is not a section:
// its words are carried in the heading path of the sections beneath it.
func Split(body string, maxBytes int) []Section {
	maxBytes = ClampMaxBytes(maxBytes)
	lines := splitLines(body)
	type span struct {
		start, end int
		path       string
	}
	var spans []span
	var stack []string
	var levels []int
	cur := span{start: 0}
	var fence Fence
	flush := func(end int) {
		if end > cur.start {
			cur.end = end
			spans = append(spans, cur)
		}
	}
	for _, ln := range lines {
		text := body[ln.start:ln.end]
		if fence.Line(text) {
			continue
		}
		level, title, ok := heading(text)
		if !ok {
			continue
		}
		flush(ln.start)
		for len(levels) > 0 && levels[len(levels)-1] >= level {
			levels = levels[:len(levels)-1]
			stack = stack[:len(stack)-1]
		}
		levels = append(levels, level)
		stack = append(stack, title)
		cur = span{start: ln.start, path: clipPath(strings.Join(stack, " > "))}
	}
	flush(len(body))

	var out []Section
	for _, sp := range spans {
		for _, piece := range chunk(body, sp.start, sp.end, maxBytes) {
			if len(out) >= MaxSections {
				return out
			}
			text := body[piece.start:piece.end]
			if strings.TrimSpace(text) == "" || onlyHeading(text, sp.path) {
				continue
			}
			digest := Digest(text)
			ord := len(out)
			out = append(out, Section{Ordinal: ord, ID: ID(ord, digest), HeadingPath: sp.path, Text: text, Start: piece.start, End: piece.end,
				Digest: digest, Fence: piece.fence})
		}
	}
	return out
}

// MaxAnchor bounds the link fragment Anchor reads, in bytes.
const MaxAnchor = 256

// Anchor returns the ID of the section a Markdown link fragment (the part of
// a link after "#", without it) points at in body, as split into secs by
// Split. A heading's anchor is its GitHub-style slug (Slug), and a repeated
// heading's anchors are the slug, then the slug with "-1", "-2" and so on,
// in document order. The fragment is percent-decoded and compared without
// regard to case. The section is the heading's own section or, for a
// heading with no text of its own, the first section beneath it: one that
// starts before the next heading of the same or a higher level. A heading
// with nothing beneath it resolves to nothing.
//
// It reports false for an empty or oversized fragment, a fragment no heading
// has, and a heading with no section at or after it. Headings in fenced code
// are not headings, as in Split.
func Anchor(body string, secs []Section, fragment string) (string, bool) {
	if fragment == "" || len(fragment) > MaxAnchor {
		return "", false
	}
	if dec, err := url.PathUnescape(fragment); err == nil {
		fragment = dec
	}
	fragment = strings.ToLower(fragment)
	type head struct{ level, start int }
	var heads []head
	at := -1
	seen := map[string]int{}
	var fence Fence
	for _, ln := range splitLines(body) {
		text := body[ln.start:ln.end]
		if fence.Line(text) {
			continue
		}
		level, title, ok := heading(text)
		if !ok {
			continue
		}
		heads = append(heads, head{level, ln.start})
		if at >= 0 {
			continue
		}
		slug := Slug(headingText(title))
		n := seen[slug]
		seen[slug] = n + 1
		if n > 0 {
			slug += "-" + strconv.Itoa(n)
		}
		if slug == fragment {
			at = len(heads) - 1
		}
	}
	if at < 0 {
		return "", false
	}
	start, end := heads[at].start, len(body)
	for _, h := range heads[at+1:] {
		if h.level <= heads[at].level {
			end = h.start
			break
		}
	}
	for _, s := range secs {
		if s.End > start {
			if s.Start >= end {
				return "", false
			}
			return s.ID, true
		}
	}
	return "", false
}

// Slug is the GitHub-style anchor of a heading title: lower case, letters,
// marks, numbers, connector punctuation (such as "_") and "-" kept, each
// space turned into "-", everything else dropped. It takes rendered text:
// Anchor reads a link in a heading as its text and drops emphasis first.
func Slug(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		switch {
		case unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r) || unicode.Is(unicode.Pc, r) || r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
	}
	return b.String()
}

// Wrap returns the lines to put before and after a section's text so that a
// Markdown reader sees balanced fenced code: the opening fence line when the
// text starts inside a fence, and a closing fence when the text (after that
// opening line) ends inside one. Both are "" for balanced text.
func Wrap(text, fence string) (before, after string) {
	var f Fence
	if fence != "" {
		before = fence + "\n"
		f.Line(fence)
	}
	for ln := range strings.SplitSeq(text, "\n") {
		f.Line(strings.TrimSuffix(ln, "\r"))
	}
	if f.n > 0 {
		after = strings.Repeat(string(f.marker), f.n)
	}
	return before, after
}

// Fence tracks fenced code blocks line by line. A block opened with a run of
// backticks closes only on a run of at least as many backticks, and likewise
// for tildes, so "~~~" inside a backtick fence is code, not a closing fence.
type Fence struct {
	marker byte
	n      int
	open   string // the opening line, bounded by MaxFence
}

// Open returns the opening line of the fenced block the lines fed so far
// leave open, or "".
func (f *Fence) Open() string {
	if f.n == 0 {
		return ""
	}
	return f.open
}

// Line feeds one line (without its newline) and reports whether it is a fence
// line or inside a fenced block, and so must not be read as a heading. As in
// CommonMark, a fence line is indented by at most three spaces; a line
// indented further is indented code or fenced content, never a fence.
func (f *Fence) Line(text string) bool {
	trimmed := strings.TrimLeft(text, " ")
	run := 0
	var marker byte
	if len(text)-len(trimmed) <= 3 && trimmed != "" && (trimmed[0] == '`' || trimmed[0] == '~') {
		marker = trimmed[0]
		for run < len(trimmed) && trimmed[run] == marker {
			run++
		}
	}
	if f.n == 0 {
		if run >= 3 && (marker == '~' || !strings.Contains(trimmed[run:], "`")) {
			f.marker, f.n = marker, run
			f.open = clipFence(strings.TrimRight(trimmed, " \t\r"))
			return true
		}
		return false
	}
	if run >= f.n && marker == f.marker && strings.TrimSpace(trimmed[run:]) == "" {
		f.marker, f.n = 0, 0
	}
	return true
}

// onlyHeading reports whether text is nothing but the heading that opens it.
func onlyHeading(text, path string) bool {
	if path == "" {
		return false
	}
	rest := strings.TrimSpace(text)
	if _, _, ok := heading(strings.SplitN(rest, "\n", 2)[0]); !ok {
		return false
	}
	return !strings.Contains(rest, "\n") || strings.TrimSpace(rest[strings.Index(rest, "\n"):]) == ""
}

func splitLines(body string) []line {
	var lines []line
	for pos := 0; pos < len(body); {
		nl := strings.IndexByte(body[pos:], '\n')
		if nl < 0 {
			lines = append(lines, line{start: pos, end: len(body), next: len(body)})
			break
		}
		end := pos + nl
		lines = append(lines, line{start: pos, end: end, next: end + 1})
		pos = end + 1
	}
	return lines
}

// heading parses an ATX heading. Up to three leading spaces are allowed, as in
// CommonMark.
func heading(text string) (level int, title string, ok bool) {
	i := 0
	for i < len(text) && i < 4 && text[i] == ' ' {
		i++
	}
	if i > 3 {
		return 0, "", false
	}
	n := 0
	for i+n < len(text) && text[i+n] == '#' {
		n++
	}
	if n < 1 || n > 6 {
		return 0, "", false
	}
	rest := text[i+n:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0, "", false
	}
	// A closing run of '#' counts only when it is preceded by a space or tab
	// (CommonMark), so "# C#" is the heading "C#".
	t := strings.TrimRight(rest, " \t")
	j := len(t)
	for j > 0 && t[j-1] == '#' {
		j--
	}
	if j < len(t) && (j == 0 || t[j-1] == ' ' || t[j-1] == '\t') {
		t = t[:j]
	}
	title = strings.TrimSpace(t)
	if title == "" {
		return 0, "", false
	}
	return n, title, true
}

func clipPath(path string) string { return clip(path, MaxHeadingPath) }

func clipFence(line string) string { return clip(line, MaxFence) }

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// piece is one chunk of a span and the fence line open at its start.
type piece struct {
	start, end int
	fence      string
}

// chunk returns [start,end) byte ranges inside body[start:end], each at most
// maxBytes, trimmed of leading and trailing blank space. A span starts outside
// fenced code (a heading is never read inside a fence). Cut points are line
// starts: it prefers a paragraph break outside fenced code, then a line break
// outside fenced code, then a line break inside a fenced block that is larger
// than maxBytes, then a rune boundary. Each piece records the fence open at
// its start.
func chunk(body string, start, end, maxBytes int) []piece {
	start, end = trim(body, start, end)
	if start >= end {
		return nil
	}
	if end-start <= maxBytes {
		return []piece{{start: start, end: end}}
	}
	// open[i] is the fence open before the line that starts at starts[i].
	var starts []int
	var open []string
	var f Fence
	for pos := start; pos < end; {
		starts = append(starts, pos)
		open = append(open, f.Open())
		nl := strings.IndexByte(body[pos:end], '\n')
		if nl < 0 {
			f.Line(body[pos:end])
			break
		}
		f.Line(body[pos : pos+nl])
		pos += nl + 1
	}
	// fenceAt is the fence open before the line that contains pos: a piece
	// starts at a line start, or inside a line only after trimmed spaces or a
	// rune cut of an over-long line, and that line is part of the piece.
	fenceAt := func(pos int) string {
		i := sort.SearchInts(starts, pos+1) - 1
		if i < 0 {
			return ""
		}
		return open[i]
	}
	var out []piece
	for start < end {
		if end-start <= maxBytes {
			s, e := trim(body, start, end)
			out = append(out, piece{start: s, end: e, fence: fenceAt(s)})
			break
		}
		limit := start + maxBytes
		cut := -1
		for _, outside := range []bool{true, false} {
			for _, para := range []bool{true, false} {
				if cut > start || (!outside && para) {
					continue
				}
				for i := sort.SearchInts(starts, limit+1) - 1; i >= 0 && starts[i] > start; i-- {
					p := starts[i]
					if outside && open[i] != "" {
						continue
					}
					if para && (p-2 < start || body[p-2] != '\n' || body[p-1] != '\n') {
						continue
					}
					cut = p
					break
				}
			}
		}
		if cut <= start {
			cut = limit
			for cut > start && !utf8.RuneStart(body[cut]) {
				cut--
			}
			if cut <= start {
				cut = limit
			}
		}
		s, e := trim(body, start, cut)
		if s < e {
			out = append(out, piece{start: s, end: e, fence: fenceAt(s)})
		}
		start = cut
		for start < end && (body[start] == '\n' || body[start] == '\r') {
			start++
		}
	}
	return out
}

func trim(body string, start, end int) (int, int) {
	for start < end && isSpace(body[start]) {
		start++
	}
	for end > start && isSpace(body[end-1]) {
		end--
	}
	return start, end
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// PathNames reports whether one heading of a section's heading path has the
// anchor fragment. It finds a linked section from stored rows, where the body
// Anchor reads is not at hand. A repeated heading's numbered anchor ("-1")
// matches nothing.
func PathNames(headingPath, fragment string) bool {
	if fragment == "" || len(fragment) > MaxAnchor {
		return false
	}
	if dec, err := url.PathUnescape(fragment); err == nil {
		fragment = dec
	}
	for title := range strings.SplitSeq(headingPath, " > ") {
		if Slug(headingText(title)) == strings.ToLower(fragment) {
			return true
		}
	}
	return false
}
