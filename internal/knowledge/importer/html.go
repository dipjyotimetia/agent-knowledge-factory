package importer

import (
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// maxHTMLDepth bounds recursion into nested elements. Deeper content is kept
// as flat text so a pathological document cannot exhaust the stack.
const maxHTMLDepth = 128

// htmlToMarkdown converts an HTML document to conservative Markdown: headings,
// paragraphs, lists, links with an http, https or mailto target, inline and
// block code, emphasis, block quotes and simple tables. script, style, forms,
// embedded objects and every attribute other than href and alt are dropped.
// Images keep only their alt text. Nothing is fetched. title is the document
// <title>, when present.
func htmlToMarkdown(raw string) (body, title string, err error) {
	doc, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		return "", "", err
	}
	c := &htmlConv{}
	c.blocks(doc, 0)
	c.flush()
	return strings.Join(c.out, "\n\n"), c.title, nil
}

type htmlConv struct {
	out   []string
	para  strings.Builder
	title string
}

var droppedAtoms = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true,
	atom.Iframe: true, atom.Object: true, atom.Embed: true, atom.Svg: true, atom.Math: true,
	atom.Form: true, atom.Input: true, atom.Button: true, atom.Select: true, atom.Textarea: true,
	atom.Canvas: true, atom.Video: true, atom.Audio: true, atom.Frame: true, atom.Frameset: true,
	atom.Link: true, atom.Meta: true, atom.Base: true, atom.Applet: true, atom.Nav: false,
}

func (c *htmlConv) flush() {
	raw := c.para.String()
	c.para.Reset()
	var lines []string
	for line := range strings.SplitSeq(raw, lineBreak) {
		if line = strings.TrimSpace(collapse(line)); line != "" {
			lines = append(lines, escapeBlockStart(line))
		}
	}
	if len(lines) > 0 {
		c.out = append(c.out, strings.Join(lines, "\n"))
	}
}

// lineBreak marks a <br> inside a paragraph. Text never carries it: control
// characters are removed from every text node.
const lineBreak = "\x02"

func (c *htmlConv) emit(block string) {
	c.flush()
	if strings.TrimSpace(block) != "" {
		c.out = append(c.out, block)
	}
}

// blocks walks block-level structure. Inline content accumulates in para.
func (c *htmlConv) blocks(n *html.Node, depth int) {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		c.block(child, depth+1)
	}
}

func (c *htmlConv) block(n *html.Node, depth int) {
	switch n.Type {
	case html.TextNode:
		c.para.WriteString(escapeInline(n.Data))
		return
	case html.ElementNode:
	case html.DocumentNode:
		c.blocks(n, depth)
		return
	default:
		return
	}
	if droppedAtoms[n.DataAtom] || (n.DataAtom == 0 && isDroppedName(n.Data)) {
		return
	}
	if depth > maxHTMLDepth {
		c.para.WriteString(" " + escapeInline(textOf(n)) + " ")
		return
	}
	switch n.DataAtom {
	case atom.Head:
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if child.DataAtom == atom.Title && c.title == "" {
				c.title = strings.TrimSpace(collapse(textOf(child)))
			}
		}
	case atom.Title:
		if c.title == "" {
			c.title = strings.TrimSpace(collapse(textOf(n)))
		}
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		level := int(n.Data[1] - '0')
		text := strings.TrimSpace(collapse(c.inline(n, depth)))
		if text != "" {
			c.emit(strings.Repeat("#", level) + " " + text)
		}
	case atom.P, atom.Div, atom.Section, atom.Article, atom.Main, atom.Header, atom.Footer,
		atom.Aside, atom.Nav, atom.Body, atom.Html, atom.Figure, atom.Figcaption, atom.Details, atom.Summary,
		atom.Dl, atom.Dt, atom.Dd, atom.Address, atom.Center:
		c.flush()
		c.blocks(n, depth)
		c.flush()
	case atom.Br:
		c.para.WriteString(lineBreak)
	case atom.Hr:
		c.emit("* * *")
	case atom.Pre:
		c.emit(fenced(textOf(n)))
	case atom.Blockquote:
		sub := &htmlConv{}
		sub.blocks(n, depth)
		sub.flush()
		var lines []string
		for line := range strings.SplitSeq(strings.Join(sub.out, "\n\n"), "\n") {
			lines = append(lines, strings.TrimRight("> "+line, " "))
		}
		c.emit(strings.Join(lines, "\n"))
	case atom.Ul, atom.Ol:
		c.emit(c.list(n, depth, 0))
	case atom.Table:
		c.emit(c.table(n, depth))
	default:
		c.para.WriteString(c.inlineNode(n, depth))
	}
}

func isDroppedName(name string) bool {
	switch strings.ToLower(name) {
	case "script", "style", "iframe", "object", "embed", "svg", "math":
		return true
	}
	return false
}

// inline renders the children of n as one line of inline Markdown.
func (c *htmlConv) inline(n *html.Node, depth int) string {
	var b strings.Builder
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		b.WriteString(c.inlineNode(child, depth+1))
	}
	return b.String()
}

func (c *htmlConv) inlineNode(n *html.Node, depth int) string {
	switch n.Type {
	case html.TextNode:
		return escapeInline(n.Data)
	case html.ElementNode:
	default:
		return ""
	}
	if droppedAtoms[n.DataAtom] || (n.DataAtom == 0 && isDroppedName(n.Data)) {
		return ""
	}
	if depth > maxHTMLDepth {
		return escapeInline(textOf(n))
	}
	switch n.DataAtom {
	case atom.Br:
		return " "
	case atom.Img:
		if alt := strings.TrimSpace(collapse(attr(n, "alt"))); alt != "" {
			return escapeInline(alt)
		}
		return ""
	case atom.Code, atom.Kbd, atom.Samp, atom.Tt:
		return inlineCode(collapse(textOf(n)))
	case atom.Strong, atom.B:
		if text := strings.TrimSpace(c.inline(n, depth)); text != "" {
			return " **" + text + "** "
		}
		return ""
	case atom.Em, atom.I:
		if text := strings.TrimSpace(c.inline(n, depth)); text != "" {
			return " *" + text + "* "
		}
		return ""
	case atom.A:
		text := strings.TrimSpace(collapse(c.inline(n, depth)))
		if href, ok := safeHref(attr(n, "href")); ok && text != "" {
			return "[" + text + "](" + href + ")"
		}
		return text
	case atom.P, atom.Div, atom.Li, atom.Tr, atom.Td, atom.Th:
		return " " + c.inline(n, depth) + " "
	default:
		return c.inline(n, depth)
	}
}

func (c *htmlConv) list(n *html.Node, depth, level int) string {
	ordered := n.DataAtom == atom.Ol
	var lines []string
	i := 0
	indent := strings.Repeat("  ", level)
	for li := n.FirstChild; li != nil; li = li.NextSibling {
		if li.Type != html.ElementNode || li.DataAtom != atom.Li {
			continue
		}
		i++
		marker := "- "
		if ordered {
			marker = strconv.Itoa(i) + ". "
		}
		var text strings.Builder
		var nested []string
		for child := li.FirstChild; child != nil; child = child.NextSibling {
			if child.Type == html.ElementNode && (child.DataAtom == atom.Ul || child.DataAtom == atom.Ol) && level < 8 && depth < maxHTMLDepth {
				nested = append(nested, c.list(child, depth+1, level+1))
				continue
			}
			text.WriteString(c.inlineNode(child, depth+1))
		}
		lines = append(lines, indent+marker+strings.TrimSpace(collapse(text.String())))
		lines = append(lines, nested...)
	}
	return strings.Join(lines, "\n")
}

// table renders a simple table (no nested table, no row or column span) as a
// GitHub table. Anything else becomes one line per row.
func (c *htmlConv) table(n *html.Node, depth int) string {
	var rows [][]string
	simple := true
	var walk func(*html.Node)
	walk = func(m *html.Node) {
		for child := m.FirstChild; child != nil; child = child.NextSibling {
			if child.Type != html.ElementNode {
				continue
			}
			switch child.DataAtom {
			case atom.Thead, atom.Tbody, atom.Tfoot:
				walk(child)
			case atom.Tr:
				var row []string
				for cell := child.FirstChild; cell != nil; cell = cell.NextSibling {
					if cell.Type != html.ElementNode || (cell.DataAtom != atom.Td && cell.DataAtom != atom.Th) {
						continue
					}
					if hasDescendant(cell, atom.Table) || attr(cell, "rowspan") > "1" || attr(cell, "colspan") > "1" {
						simple = false
					}
					text := strings.TrimSpace(collapse(c.inline(cell, depth+1)))
					row = append(row, strings.ReplaceAll(text, "|", `\|`))
				}
				if len(row) > 0 {
					rows = append(rows, row)
				}
			case atom.Caption:
			}
		}
	}
	walk(n)
	if len(rows) == 0 {
		return ""
	}
	width := len(rows[0])
	for _, r := range rows {
		if len(r) != width {
			simple = false
		}
	}
	var lines []string
	if !simple {
		for _, r := range rows {
			lines = append(lines, strings.Join(r, " / "))
		}
		return strings.Join(lines, "\n\n")
	}
	line := func(r []string) string { return "| " + strings.Join(r, " | ") + " |" }
	lines = append(lines, line(rows[0]))
	sep := make([]string, width)
	for i := range sep {
		sep[i] = "---"
	}
	lines = append(lines, line(sep))
	for _, r := range rows[1:] {
		lines = append(lines, line(r))
	}
	return strings.Join(lines, "\n")
}

func hasDescendant(n *html.Node, a atom.Atom) bool {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && (child.DataAtom == a || hasDescendant(child, a)) {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

// textOf is the text content of n without recursion, so depth cannot grow the
// stack. Dropped elements contribute nothing.
func textOf(n *html.Node) string {
	var b strings.Builder
	stack := []*html.Node{}
	for child := n.LastChild; child != nil; child = child.PrevSibling {
		stack = append(stack, child)
	}
	for len(stack) > 0 {
		m := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch m.Type {
		case html.TextNode:
			b.WriteString(m.Data)
		case html.ElementNode:
			if droppedAtoms[m.DataAtom] || (m.DataAtom == 0 && isDroppedName(m.Data)) {
				continue
			}
			if m.DataAtom == atom.Br {
				b.WriteByte('\n')
			}
			for child := m.LastChild; child != nil; child = child.PrevSibling {
				stack = append(stack, child)
			}
		}
	}
	return b.String()
}

// safeHref keeps an absolute http, https or mailto link. Relative links,
// fragments and every other scheme (javascript:, data:, file:) are dropped,
// because they cannot resolve inside the bundle.
func safeHref(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", false
		}
	case "mailto":
	default:
		return "", false
	}
	u.User = nil
	out := u.String()
	out = strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E").Replace(out)
	return out, true
}

func fenced(code string) string {
	code = strings.Trim(code, "\n")
	if strings.TrimSpace(code) == "" {
		return ""
	}
	fence := "```"
	for strings.Contains(code, fence) {
		fence += "`"
	}
	return fence + "\n" + code + "\n" + fence
}

func inlineCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	fence := "`"
	for strings.Contains(code, fence) {
		fence += "`"
	}
	if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
		return fence + " " + code + " " + fence
	}
	return fence + code + fence
}
