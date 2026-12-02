// Package sections splits an approved Markdown body into stable, citable
// sections (KF-34). The split is a pure function of the text and the size
// bound: the same body always yields the same sections, in the same order,
// with the same identifiers, so a citation stays valid for as long as the
// revision does. Nothing here reads a file, calls a service or executes
// content. Text is untrusted bytes.
package sections

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode/utf8"
)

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
)

// Section is one citable span of an item's body. Text is exactly
// body[Start:End]. Digest is the SHA-256 of Text, which is the content address
// used by the embedding cache and the citation.
type Section struct {
	Ordinal     int
	ID          string
	HeadingPath string
	Text        string
	Start       int
	End         int
	Digest      string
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
			text := body[piece[0]:piece[1]]
			if strings.TrimSpace(text) == "" || onlyHeading(text, sp.path) {
				continue
			}
			digest := Digest(text)
			ord := len(out)
			out = append(out, Section{Ordinal: ord, ID: ID(ord, digest), HeadingPath: sp.path, Text: text, Start: piece[0], End: piece[1], Digest: digest})
		}
	}
	return out
}

// Fence tracks fenced code blocks line by line. A block opened with a run of
// backticks closes only on a run of at least as many backticks, and likewise
// for tildes, so "~~~" inside a backtick fence is code, not a closing fence.
type Fence struct {
	marker byte
	n      int
}

// Line feeds one line (without its newline) and reports whether it is a fence
// line or inside a fenced block, and so must not be read as a heading.
func (f *Fence) Line(text string) bool {
	trimmed := strings.TrimLeft(text, " ")
	run := 0
	var marker byte
	if trimmed != "" && (trimmed[0] == '`' || trimmed[0] == '~') {
		marker = trimmed[0]
		for run < len(trimmed) && trimmed[run] == marker {
			run++
		}
	}
	if f.n == 0 {
		if run >= 3 && (marker == '~' || !strings.Contains(trimmed[run:], "`")) {
			f.marker, f.n = marker, run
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
	title = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "#"))
	if title == "" {
		return 0, "", false
	}
	return n, title, true
}

func clipPath(path string) string {
	if len(path) <= MaxHeadingPath {
		return path
	}
	cut := MaxHeadingPath
	for cut > 0 && !utf8.RuneStart(path[cut]) {
		cut--
	}
	return path[:cut]
}

// chunk returns [start,end) byte ranges inside body[start:end], each at most
// maxBytes, trimmed of leading and trailing blank space. It prefers paragraph
// breaks, then line breaks, then rune boundaries.
func chunk(body string, start, end, maxBytes int) [][2]int {
	start, end = trim(body, start, end)
	if start >= end {
		return nil
	}
	if end-start <= maxBytes {
		return [][2]int{{start, end}}
	}
	var out [][2]int
	for start < end {
		if end-start <= maxBytes {
			out = append(out, [2]int{start, end})
			break
		}
		limit := start + maxBytes
		cut := lastBreak(body, start, limit, "\n\n")
		if cut <= start {
			cut = lastBreak(body, start, limit, "\n")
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
			out = append(out, [2]int{s, e})
		}
		start = cut
		for start < end && (body[start] == '\n' || body[start] == '\r') {
			start++
		}
	}
	return out
}

func lastBreak(body string, start, limit int, sep string) int {
	idx := strings.LastIndex(body[start:limit], sep)
	if idx < 0 {
		return -1
	}
	return start + idx + len(sep)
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
