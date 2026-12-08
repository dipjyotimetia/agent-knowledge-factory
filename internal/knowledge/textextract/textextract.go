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
	"compress/zlib"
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
	i := 0
	skip := ""
	for i < len(raw) && b.Len() < max {
		if raw[i] == '<' {
			end := strings.IndexByte(raw[i:], '>')
			if end < 0 {
				break
			}
			// Fold only the tag: strings.ToLower on the whole document
			// changes byte lengths (for example U+0130), so offsets into
			// raw would not address the same bytes of a lowered copy.
			tag := asciiLower(raw[i+1 : i+end])
			name := tagName(tag)
			closing := strings.HasPrefix(tag, "/")
			if skip != "" {
				// Inside script or style only the matching end tag counts.
				if closing && name == skip {
					skip = ""
				}
			} else if !closing && (name == "script" || name == "style") {
				skip = name
			} else if name == "p" || name == "br" || name == "div" || name == "li" || strings.HasPrefix(name, "h") {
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

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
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

// pdfUnsafePrefix are the PDF names that mark script, launch, embedded-file,
// rich-media, open-action or encryption features. A name that starts with one
// of them is refused, as the earlier substring scan did: /EmbeddedFiles is
// caught by EmbeddedFile, and /JS catches /JSx and /JS#00 too, at the price of
// refusing an unusual name such as /JSONSchema.
var pdfUnsafePrefix = []string{"JS", "JavaScript", "Launch", "EmbeddedFile", "RichMedia", "OpenAction", "Encrypt"}

// pdfUnsafe reports whether data holds an unsafe PDF name. Every "/" starts a
// candidate name, whether or not it sits inside a string, so text that merely
// mentions /JavaScript is still refused. A name ends at PDF whitespace or a
// delimiter and its #xx escapes are decoded first, so /J#61vaScript is caught.
func pdfUnsafe(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] != '/' {
			continue
		}
		j := i + 1
		for j < len(data) && !pdfDelim(data[j]) {
			j++
		}
		name := pdfDecodeName(data[i+1 : j])
		for _, bad := range pdfUnsafePrefix {
			if strings.HasPrefix(name, bad) {
				return true
			}
		}
		i = j - 1
	}
	return false
}

func pdfDelim(c byte) bool {
	switch c {
	case 0, '\t', '\n', '\f', '\r', ' ', '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func pdfDecodeName(raw []byte) string {
	if bytes.IndexByte(raw, '#') < 0 {
		return string(raw)
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && i+2 < len(raw) {
			hi, ok1 := hexVal(raw[i+1])
			lo, ok2 := hexVal(raw[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, raw[i])
	}
	return string(out)
}

func hexVal(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// PDF pulls the text shown by Tj, TJ, ' and " in a small PDF. A file with
// script, launch, embedded-file or encryption markers is refused. Every
// stream is classified by the /Filter of its dictionary: Flate streams must
// inflate cleanly within max bytes in total, image-only filters (DCT, JPX,
// CCITTFax, JBIG2) are skipped, unfiltered streams are read as they are, and
// any other filter, an indirect /Filter or a stream that does not inflate
// refuses the file, because text in it could not be scanned. Strings are read
// as single bytes: CID fonts and ToUnicode maps are not interpreted, and a
// string that is not clean text is dropped.
func PDF(raw []byte, max int) (string, error) {
	if max <= 0 {
		max = DefaultMax
	}
	if len(raw) > max {
		return "", reject("pdf")
	}
	if pdfUnsafe(raw) {
		return "", reject("unsafe pdf")
	}
	payload := raw
	if bytes.Contains(raw, []byte("stream")) {
		decoded, err := inflatePDF(raw, max)
		if err != nil {
			return "", err
		}
		payload = decoded
		if pdfUnsafe(payload) {
			return "", reject("unsafe pdf")
		}
	}
	text := pdfText(payload, max)
	text = strings.TrimSpace(text)
	if text == "" {
		return "", reject("empty pdf")
	}
	return text, nil
}

// maxPDFStreams bounds the number of streams one PDF may hold. Each stream
// costs a decoder; a file with more is refused rather than half read.
const maxPDFStreams = 1024

// PDF filter names (the long names and the inline-image abbreviations that
// readers also accept on streams). pdfSkipFilters carry image data only and
// are never decoded. Any other filter, LZW, ASCIIHex, ASCII85, RunLength and
// Crypt included, would hide text from the scan, so it refuses the file.
var (
	pdfFlateFilters = map[string]bool{"FlateDecode": true, "Fl": true}
	pdfSkipFilters  = map[string]bool{
		"DCTDecode": true, "DCT": true, "JPXDecode": true,
		"CCITTFaxDecode": true, "CCF": true, "JBIG2Decode": true,
	}
)

// inflatePDF returns the decoded bytes of every stream: Flate streams
// inflated, unfiltered streams as they are, image streams left out. It is
// refused when a stream has a filter it cannot read, when a Flate stream does
// not inflate cleanly, when the inflated total passes max, when there are
// more than maxPDFStreams streams, or when streams exist and none yields
// bytes. The bytes recovered from a broken Flate stream are scanned first, so
// an unsafe one is reported as such.
func inflatePDF(raw []byte, max int) ([]byte, error) {
	var out bytes.Buffer
	rest := raw
	streams, inflated := 0, 0
	for {
		start := pdfStreamKeyword(rest)
		if start < 0 {
			break
		}
		dict := rest[:start]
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
		streams++
		if streams > maxPDFStreams {
			return nil, reject("pdf streams")
		}
		filters, flate, ok := pdfStreamFilters(dict)
		if !ok {
			return nil, reject("pdf filter")
		}
		if !flate {
			// Not decoded here. A "stream" inside it means the stream
			// boundaries are not what they seem (a keyword in a string
			// swallowing a real stream), so the file is refused.
			if bytes.Contains(chunk, []byte("stream")) {
				return nil, reject("pdf stream")
			}
			if len(filters) == 0 {
				out.Write(chunk)
				out.WriteByte('\n')
			}
			continue
		}
		data, err := inflateStream(chunk, max-inflated)
		if err != nil {
			if pdfUnsafe(data) {
				return nil, reject("unsafe pdf")
			}
			return nil, err
		}
		inflated += len(data)
		out.Write(data)
		// A separator, so a token cannot run across two streams.
		out.WriteByte('\n')
	}
	if out.Len() == 0 {
		if streams > 0 {
			return nil, reject("pdf stream")
		}
		return raw, nil
	}
	return out.Bytes(), nil
}

// pdfStreamKeyword returns the offset of the next "stream" keyword in data
// that is not part of "endstream" or of a longer word, or -1.
func pdfStreamKeyword(data []byte) int {
	off := 0
	for {
		i := bytes.Index(data[off:], []byte("stream"))
		if i < 0 {
			return -1
		}
		i += off
		next := i + len("stream")
		if (i == 0 || pdfDelim(data[i-1])) && (next == len(data) || pdfDelim(data[next])) {
			return i
		}
		off = next
	}
}

// pdfStreamFilters classifies the stream whose dictionary ends dict (the
// bytes since the previous stream). filters is the value of the last /Filter
// key; flate is true when any name in dict is a Flate filter, so a decoy
// cannot make a Flate stream look unfiltered. ok is false when the /Filter
// value is not a name or an array of names (an indirect reference, say) or
// names a filter that is neither Flate nor image-only.
func pdfStreamFilters(dict []byte) (filters []string, flate, ok bool) {
	filterAt := -1
	for i := 0; i < len(dict); i++ {
		if dict[i] != '/' {
			continue
		}
		j := pdfNameEnd(dict, i+1)
		name := pdfDecodeName(dict[i+1 : j])
		if pdfFlateFilters[name] {
			flate = true
		}
		if name == "Filter" {
			filterAt = j
		}
		i = j - 1
	}
	if filterAt < 0 {
		return nil, flate, true
	}
	i := pdfSkipSpace(dict, filterAt)
	switch {
	case i < len(dict) && dict[i] == '/':
		j := pdfNameEnd(dict, i+1)
		filters = append(filters, pdfDecodeName(dict[i+1:j]))
	case i < len(dict) && dict[i] == '[':
		for i = pdfSkipSpace(dict, i+1); ; i = pdfSkipSpace(dict, i) {
			if i >= len(dict) || (dict[i] != '/' && dict[i] != ']') {
				return nil, flate, false
			}
			if dict[i] == ']' {
				break
			}
			j := pdfNameEnd(dict, i+1)
			filters = append(filters, pdfDecodeName(dict[i+1:j]))
			i = j
		}
	default:
		return nil, flate, false
	}
	for _, f := range filters {
		switch {
		case pdfFlateFilters[f]:
			flate = true
		case !pdfSkipFilters[f]:
			return nil, flate, false
		}
	}
	return filters, flate, true
}

func pdfNameEnd(data []byte, j int) int {
	for j < len(data) && !pdfDelim(data[j]) {
		j++
	}
	return j
}

// pdfSkipSpace skips PDF whitespace and comments from i.
func pdfSkipSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case 0, '\t', '\n', '\f', '\r', ' ':
			i++
		case '%':
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
		default:
			return i
		}
	}
	return i
}

// inflateStream inflates one stream as zlib (the PDF FlateDecode format) or,
// when it has no zlib header, as raw deflate. A stream that does not inflate
// cleanly to its end, a bad checksum or a truncation included, is an error;
// data then holds the bytes recovered, for the caller to scan. Readers ignore
// the checksum, so those bytes are what a reader would show. A stream that
// inflates past limit is an error too.
func inflateStream(chunk []byte, limit int) ([]byte, error) {
	if limit < 0 {
		limit = 0
	}
	var r io.ReadCloser
	if zr, err := zlib.NewReader(bytes.NewReader(chunk)); err == nil {
		r = zr
	} else {
		r = flate.NewReader(bytes.NewReader(chunk))
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil || len(data) > limit {
		return data, reject("pdf stream")
	}
	return data, nil
}

// pdfText walks content-stream tokens and writes the strings shown by the
// text operators: Tj, ' and " write their string operand, TJ writes the
// strings of its array joined (the numbers between them are kerning). Each
// operator ends a line. A string that is the operand of any other operator,
// such as a dictionary value, is not written.
func pdfText(data []byte, max int) string {
	var b strings.Builder
	var operand, arr, lastArr []byte
	haveOperand, inArr, haveArr := false, false, false
	emit := func(s []byte) {
		if len(s) == 0 || b.Len() >= max {
			return
		}
		if b.Len()+len(s) > max {
			cut := max - b.Len()
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut]
		}
		b.Write(s)
		b.WriteByte('\n')
	}
	for i := 0; i < len(data) && b.Len() < max; {
		c := data[i]
		switch {
		case c == '(' || (c == '<' && (i+1 >= len(data) || data[i+1] != '<')):
			var s []byte
			var n int
			if c == '(' {
				s, n = pdfLiteral(data[i:])
			} else {
				s, n = pdfHex(data[i:])
			}
			i += n
			if !pdfCleanText(s) {
				s = nil
			}
			if inArr {
				arr = append(arr, s...)
			} else {
				operand, haveOperand = s, true
			}
		case c == '<' || c == '>':
			i++
		case c == '[':
			inArr, arr = true, arr[:0]
			i++
		case c == ']':
			if inArr {
				lastArr, haveArr = append(lastArr[:0], arr...), true
				inArr = false
			}
			i++
		case c == '%':
			for i < len(data) && data[i] != '\n' && data[i] != '\r' {
				i++
			}
		case c == '/':
			i++
			for i < len(data) && !pdfDelim(data[i]) {
				i++
			}
		case ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || c == '\'' || c == '"':
			j := i + 1
			if c != '\'' && c != '"' {
				for j < len(data) && !pdfDelim(data[j]) {
					j++
				}
			}
			switch string(data[i:j]) {
			case "Tj", "'", `"`:
				if haveOperand {
					emit(operand)
				}
			case "TJ":
				if haveArr {
					emit(lastArr)
				}
			}
			if !inArr {
				operand, haveOperand, haveArr = nil, false, false
			}
			i = j
		default:
			i++
		}
	}
	return b.String()
}

// pdfLiteral decodes the literal string at d[0] == '('. It handles balanced
// nested parentheses, the escapes \n \r \t \b \f \( \) \\, octal \ddd and
// line continuations. n is the number of bytes consumed.
func pdfLiteral(d []byte) ([]byte, int) {
	var lit []byte
	depth := 1
	i := 1
	for i < len(d) {
		c := d[i]
		switch c {
		case '\\':
			i++
			if i >= len(d) {
				return lit, i
			}
			e := d[i]
			switch e {
			case 'n':
				lit = append(lit, '\n')
			case 'r':
				lit = append(lit, '\r')
			case 't':
				lit = append(lit, '\t')
			case 'b', 'f':
				// Backspace and form feed carry no text.
			case '\r':
				if i+1 < len(d) && d[i+1] == '\n' {
					i++
				}
			case '\n':
				// Line continuation.
			case '0', '1', '2', '3', '4', '5', '6', '7':
				v := int(e - '0')
				for k := 0; k < 2 && i+1 < len(d) && d[i+1] >= '0' && d[i+1] <= '7'; k++ {
					i++
					v = v*8 + int(d[i]-'0')
				}
				lit = append(lit, byte(v))
			default:
				// \( \) \\ and any unknown escape: the backslash is dropped.
				lit = append(lit, e)
			}
		case '(':
			depth++
			lit = append(lit, c)
		case ')':
			depth--
			if depth == 0 {
				return lit, i + 1
			}
			lit = append(lit, c)
		default:
			lit = append(lit, c)
		}
		i++
	}
	return lit, i
}

// pdfHex decodes the hex string at d[0] == '<'. Whitespace is ignored and an
// odd final digit is padded with 0. A string holding any other byte decodes
// to nothing. n is the number of bytes consumed.
func pdfHex(d []byte) ([]byte, int) {
	var out []byte
	var hi byte
	half, bad := false, false
	i := 1
	for ; i < len(d) && d[i] != '>'; i++ {
		v, ok := hexVal(d[i])
		if !ok {
			switch d[i] {
			case 0, '\t', '\n', '\f', '\r', ' ':
			default:
				bad = true
			}
			continue
		}
		if half {
			out = append(out, hi<<4|v)
		} else {
			hi = v
		}
		half = !half
	}
	if half {
		out = append(out, hi<<4)
	}
	if i < len(d) {
		i++
	}
	if bad {
		return nil, i
	}
	return out, i
}

// pdfCleanText reports whether a decoded string is valid UTF-8 without
// control characters other than tab and line breaks. Glyph ids of CID fonts
// and binary noise fail and are dropped rather than written as garbage (a NUL
// would get the whole document rejected downstream).
func pdfCleanText(s []byte) bool {
	if !utf8.Valid(s) {
		return false
	}
	for _, c := range s {
		if (c < 0x20 && c != '\t' && c != '\n' && c != '\r') || c == 0x7f {
			return false
		}
	}
	return true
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
