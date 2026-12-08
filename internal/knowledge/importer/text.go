package importer

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/textextract"
)

// cleanText removes control characters other than tab and newline, and the
// Unicode bidirectional overrides that can make text read differently from
// what it is. Line endings become "\n" and a leading byte-order mark is dropped.
func cleanText(s string) string {
	s = strings.TrimPrefix(s, "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == unicode.ReplacementChar:
			return r
		case unicode.IsControl(r):
			return -1
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F:
			return -1
		}
		return r
	}, s)
}

var spaceRun = regexp.MustCompile(`\s+`)

// collapse folds every run of whitespace into one space.
func collapse(s string) string { return spaceRun.ReplaceAllString(s, " ") }

var inlineEscaper = strings.NewReplacer(`\`, `\\`, "`", "\\`", `*`, `\*`, `_`, `\_`, `[`, `\[`, `]`, `\]`, `<`, `\<`)

// escapeInline makes text read as text in Markdown: emphasis, links, code
// spans and raw HTML cannot be opened by it.
func escapeInline(s string) string { return inlineEscaper.Replace(cleanText(s)) }

var blockStart = regexp.MustCompile(`^(#|>|[-+=]\s|[-+=]$|\d{1,9}[.)](\s|$)|\|)`)

// escapeBlockStart stops a line of text from opening a heading, quote, list,
// setext underline or table.
func escapeBlockStart(line string) string {
	if blockStart.MatchString(line) {
		return `\` + line
	}
	if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "***") || strings.HasPrefix(line, "~~~") {
		return `\` + line
	}
	return line
}

// plainToMarkdown turns plain text (a .txt file, or text pulled from a PDF)
// into Markdown paragraphs. Every line is text: nothing in it becomes
// structure.
func plainToMarkdown(text string) string {
	var paras []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			paras = append(paras, strings.Join(cur, "\n"))
			cur = nil
		}
	}
	for _, line := range strings.Split(cleanText(text), "\n") {
		line = strings.TrimSpace(strings.ReplaceAll(line, "\t", "    "))
		if line == "" {
			flush()
			continue
		}
		cur = append(cur, escapeBlockStart(escapeInline(line)))
	}
	flush()
	return strings.Join(paras, "\n\n")
}

// docxToMarkdown renders the output of textextract.DocxMarkdown. Structural
// markers become headings and list items. Text is escaped.
func docxToMarkdown(text string) string {
	var blocks []string
	var list []string
	flushList := func() {
		if len(list) > 0 {
			blocks = append(blocks, strings.Join(list, "\n"))
			list = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, textextract.MarkHeading) && len(line) > len(textextract.MarkHeading):
			level := int(line[len(textextract.MarkHeading)] - '0')
			body := strings.TrimSpace(collapse(escapeInline(line[len(textextract.MarkHeading)+1:])))
			flushList()
			if level >= 1 && level <= 6 && body != "" {
				blocks = append(blocks, strings.Repeat("#", level)+" "+body)
			}
		case strings.HasPrefix(line, textextract.MarkListItem):
			body := strings.TrimSpace(collapse(escapeInline(strings.TrimPrefix(line, textextract.MarkListItem))))
			if body != "" {
				list = append(list, "- "+body)
			}
		default:
			flushList()
			body := strings.TrimSpace(collapse(escapeInline(line)))
			if body != "" {
				blocks = append(blocks, escapeBlockStart(body))
			}
		}
	}
	flushList()
	return strings.Join(blocks, "\n\n")
}

var scriptBlock = regexp.MustCompile(`(?is)<(script|style|iframe|object|embed)\b[^>]*>.*?</(script|style|iframe|object|embed)\s*>|<(script|style|iframe|object|embed)\b[^>]*/?>`)

// stripMarkdownHTML removes script, style and embedded-object elements that a
// Markdown file may carry as raw HTML. The rest of the Markdown is kept as
// written. changed reports whether anything was removed.
func stripMarkdownHTML(body string) (out string, changed bool) {
	out = scriptBlock.ReplaceAllString(body, "")
	return out, out != body
}

// firstHeading returns the text of the first level-1 ATX heading outside a
// fenced code block, or of the first heading of any level if there is no H1.
func firstHeading(body string) string {
	var any string
	inFence := false
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
		if level > 6 || len(trimmed) == level || (trimmed[level] != ' ' && trimmed[level] != '\t') {
			continue
		}
		text := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(trimmed[level:]), "#"))
		if text == "" {
			continue
		}
		if level == 1 {
			return text
		}
		if any == "" {
			any = text
		}
	}
	return any
}

var mdLink = regexp.MustCompile(`\[([^\]\n]*)\]\([^)\s]*\)`)

var mdSyntax = strings.NewReplacer(`\`, "", "*", "", "`", "", "[", "", "]", "")

// plainLine strips the Markdown escapes and emphasis from a line so it can be
// used as a title or description.
func plainLine(s string) string {
	s = mdLink.ReplaceAllString(s, "$1")
	return strings.TrimSpace(collapse(mdSyntax.Replace(s)))
}

// summary is the first paragraph of body that is not a heading, a fence or a
// table, as plain text clipped to limit runes.
func summary(body string, limit int) string {
	inFence := false
	for _, para := range strings.Split(body, "\n\n") {
		p := strings.TrimSpace(para)
		if strings.HasPrefix(p, "```") || strings.HasPrefix(p, "~~~") {
			inFence = strings.Count(p, "```")%2 == 1 || strings.Count(p, "~~~")%2 == 1
			continue
		}
		if inFence {
			if strings.Contains(p, "```") || strings.Contains(p, "~~~") {
				inFence = false
			}
			continue
		}
		if p == "" || strings.HasPrefix(p, "#") || strings.HasPrefix(p, "|") || strings.HasPrefix(p, "<") {
			continue
		}
		return clip(plainLine(p), limit)
	}
	return ""
}

func clip(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return strings.TrimSpace(string(r[:limit-3])) + "..."
}
