// Package textextract turns untrusted page HTML, docx and PDF bytes into plain
// text with fixed bounds. It runs no external tool, resolves no reference,
// fetches nothing and executes nothing found in a document. The SharePoint
// connector and the bulk importer share it, so the two cannot disagree about
// what a hostile file may cost.
package textextract

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// DefaultMax is the cap used when a caller passes a non-positive max.
const DefaultMax = 1 << 20

// MaxDocxEntries bounds the number of entries in a docx zip.
const MaxDocxEntries = 64

// maxDocxRatio bounds the compression ratio of one docx entry (zip bomb).
const maxDocxRatio = 100

// ErrRejected marks content refused by a bound or a safety rule.
var ErrRejected = errors.New("content rejected")

// RejectedError carries a short, fixed reason. It never holds document text.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string { return "content rejected: " + e.Reason }

// Is makes errors.Is(err, ErrRejected) true.
func (e *RejectedError) Is(target error) bool { return target == ErrRejected }

func reject(reason string) error { return &RejectedError{Reason: reason} }

var docxName = regexp.MustCompile(`^word/(document|header[0-9]*|footer[0-9]*)\.xml$`)

// HTML renders page HTML as text. script and style contents are dropped. The
// result is capped at max bytes.
func HTML(raw string, max int) (string, error) {
	if max <= 0 {
		max = DefaultMax
	}
	if len(raw) > max*8 {
		return "", reject("html")
	}
	var b strings.Builder
	lower := strings.ToLower(raw)
	i := 0
	skip := ""
	for i < len(raw) && b.Len() < max {
		if raw[i] == '<' {
			end := strings.IndexByte(raw[i:], '>')
			if end < 0 {
				break
			}
			tag := lower[i+1 : i+end]
			name := tagName(tag)
			if name == "script" || name == "style" {
				skip = name
			} else if skip != "" && strings.HasPrefix(tag, "/"+skip) {
				skip = ""
			} else if skip == "" && (name == "p" || name == "br" || name == "div" || name == "li" || strings.HasPrefix(name, "h")) {
				b.WriteByte('\n')
			}
			i += end + 1
			continue
		}
		if skip == "" {
			next := strings.IndexByte(raw[i:], '<')
			if next < 0 {
				next = len(raw) - i
			}
			chunk := decodeEntities(raw[i : i+next])
			if b.Len()+len(chunk) > max {
				cut := max - b.Len()
				for cut > 0 && !utf8.RuneStart(chunk[cut]) {
					cut--
				}
				chunk = chunk[:cut]
			}
			b.WriteString(chunk)
			i += next
			continue
		}
		i++
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		return "", reject("empty page")
	}
	return text, nil
}

func tagName(tag string) string {
	tag = strings.TrimLeft(tag, "/")
	if i := strings.IndexAny(tag, " \t\n/"); i >= 0 {
		tag = tag[:i]
	}
	return tag
}

func decodeEntities(s string) string {
	r := strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&nbsp;", " ")
	return r.Replace(s)
}

// Docx reads paragraph text from a docx zip. It refuses a zip with too many
// entries, a path that escapes, an entry whose compression ratio looks like a
// zip bomb, or an uncompressed size above max.
func Docx(raw []byte, max int) (string, error) {
	return docx(raw, max, false)
}

// DocxMarkdown is Docx with light structure: a paragraph styled Title or
// HeadingN becomes an ATX heading and a numbered or bulleted paragraph becomes
// a list item. Every other rule, bound and refusal is the same as Docx.
// Paragraph text is returned as is; the caller escapes Markdown.
func DocxMarkdown(raw []byte, max int) (string, error) {
	return docx(raw, max, true)
}

func docx(raw []byte, max int, markdown bool) (string, error) {
	if max <= 0 {
		max = DefaultMax
	}
	if len(raw) > max {
		return "", reject("docx")
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", reject("docx")
	}
	if len(zr.File) > MaxDocxEntries {
		return "", reject("docx entries")
	}
	var b strings.Builder
	for _, f := range zr.File {
		if !docxName.MatchString(f.Name) || strings.Contains(f.Name, "..") {
			continue
		}
		if f.UncompressedSize64 > uint64(max) || (len(f.Name) > 0 && f.CompressedSize64 > 0 && f.UncompressedSize64/f.CompressedSize64 > maxDocxRatio) {
			return "", reject("docx size")
		}
		rc, err := f.Open()
		if err != nil {
			return "", reject("docx")
		}
		chunk, err := readLimited(rc, max-b.Len())
		_ = rc.Close()
		if err != nil {
			return "", err
		}
		text, err := docxText(chunk, markdown)
		if err != nil {
			return "", err
		}
		b.WriteString(text)
		b.WriteByte('\n')
		if b.Len() >= max {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", reject("empty docx")
	}
	return out, nil
}

// Paragraph markers DocxMarkdown emits before a paragraph's text. They use
// control characters that never survive in document text, so a caller can
// tell a structural marker from text that merely starts with "#".
const (
	// MarkHeading is followed by one digit, the heading level 1-6.
	MarkHeading = "\x01h"
	// MarkListItem starts a list paragraph.
	MarkListItem = "\x01li"
)

var headingStyle = regexp.MustCompile(`^(?i:heading)\s*([1-6])$`)

func docxText(raw []byte, markdown bool) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var b strings.Builder
	var para strings.Builder
	var inText bool
	style, list := "", false
	flush := func() {
		if markdown {
			text := para.String()
			if strings.TrimSpace(text) != "" {
				switch {
				case strings.EqualFold(style, "Title"):
					b.WriteString(MarkHeading + "1")
				case headingStyle.MatchString(style):
					b.WriteString(MarkHeading + headingStyle.FindStringSubmatch(style)[1])
				case list:
					b.WriteString(MarkListItem)
				}
			}
			b.WriteString(text)
			para.Reset()
		}
		b.WriteByte('\n')
		style, list = "", false
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", reject("docx xml")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			inText = t.Name.Local == "t"
			if markdown {
				switch t.Name.Local {
				case "pStyle":
					for _, a := range t.Attr {
						if a.Name.Local == "val" {
							style = a.Value
						}
					}
				case "numPr":
					list = true
				}
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inText = false
			}
			if t.Name.Local == "p" {
				flush()
			}
		case xml.CharData:
			if inText {
				if markdown {
					para.Write(t)
				} else {
					b.Write(t)
				}
			}
		}
	}
	if markdown && para.Len() > 0 {
		b.WriteString(para.String())
	}
	return b.String(), nil
}

var pdfUnsafe = [][]byte{
	[]byte("/JavaScript"), []byte("/JS"), []byte("/Launch"), []byte("/EmbeddedFile"),
	[]byte("/RichMedia"), []byte("/OpenAction"), []byte("/Encrypt"),
}

// PDF pulls literal text from a small PDF. A file with script, launch,
// embedded-file or encryption markers is refused. Flate streams are inflated
// only up to max bytes.
func PDF(raw []byte, max int) (string, error) {
	if max <= 0 {
		max = DefaultMax
	}
	if len(raw) > max {
		return "", reject("pdf")
	}
	for _, bad := range pdfUnsafe {
		if bytes.Contains(raw, bad) {
			return "", reject("unsafe pdf")
		}
	}
	payload := raw
	if bytes.Contains(raw, []byte("/FlateDecode")) {
		inflated, err := inflatePDF(raw, max)
		if err != nil {
			return "", err
		}
		payload = inflated
		for _, bad := range pdfUnsafe {
			if bytes.Contains(payload, bad) {
				return "", reject("unsafe pdf")
			}
		}
	}
	text := pdfLiterals(payload, max)
	text = strings.TrimSpace(text)
	if text == "" {
		return "", reject("empty pdf")
	}
	return text, nil
}

func inflatePDF(raw []byte, max int) ([]byte, error) {
	var out bytes.Buffer
	rest := raw
	for out.Len() < max {
		start := bytes.Index(rest, []byte("stream"))
		if start < 0 {
			break
		}
		rest = rest[start+len("stream"):]
		if len(rest) > 0 && rest[0] == '\r' {
			rest = rest[1:]
		}
		if len(rest) > 0 && rest[0] == '\n' {
			rest = rest[1:]
		}
		end := bytes.Index(rest, []byte("endstream"))
		if end < 0 {
			break
		}
		chunk := rest[:end]
		rest = rest[end+len("endstream"):]
		r := flate.NewReader(bytes.NewReader(chunk))
		n, err := io.Copy(&out, io.LimitReader(r, int64(max-out.Len()+1)))
		_ = r.Close()
		if err != nil && out.Len() == 0 {
			return nil, reject("pdf stream")
		}
		if n > int64(max) || out.Len() > max {
			return nil, reject("pdf stream")
		}
	}
	if out.Len() == 0 {
		return raw, nil
	}
	return out.Bytes(), nil
}

func pdfLiterals(raw []byte, max int) string {
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < max; i++ {
		if raw[i] != '(' {
			continue
		}
		j := i + 1
		var lit []byte
		for j < len(raw) {
			if raw[j] == '\\' && j+1 < len(raw) {
				lit = append(lit, raw[j+1])
				j += 2
				continue
			}
			if raw[j] == ')' {
				break
			}
			lit = append(lit, raw[j])
			j++
		}
		tail := raw[j:]
		if j < len(raw) && (bytes.Contains(tail[:min(len(tail), 12)], []byte("Tj")) || bytes.Contains(tail[:min(len(tail), 24)], []byte("TJ"))) {
			if utf8.Valid(lit) {
				b.Write(lit)
				b.WriteByte('\n')
			}
		}
		i = j
	}
	return b.String()
}

func readLimited(r io.Reader, max int) ([]byte, error) {
	if max < 0 {
		max = 0
	}
	buf, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, reject("read")
	}
	if len(buf) > max {
		return nil, reject("size")
	}
	return buf, nil
}
