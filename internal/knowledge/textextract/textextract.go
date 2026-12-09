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

// DefaultMax is the cap used when a caller passes a non-positive limit.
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

// HTML renders page HTML as text. script and style contents and comments are
// dropped; an unterminated comment runs to the end of the document, as in a
// browser. A '<' that cannot open a tag ("1 < 2") or has no '>' after it is
// kept as text. The
// result is capped at limit bytes.
func HTML(raw string, limit int) (string, error) {
	if limit <= 0 {
		limit = DefaultMax
	}
	if len(raw) > limit*8 {
		return "", reject("html")
	}
	var b strings.Builder
	i := 0
	skip := ""
	// unclosed is set once no '>' follows: every later '<' is literal text,
	// and the search is not repeated for each one.
	unclosed := false
	for i < len(raw) && b.Len() < limit {
		if raw[i] == '<' {
			if skip == "" && strings.HasPrefix(raw[i:], "<!--") {
				// A comment ends at the first "-->", not at the first '>'.
				// Searching from "--" lets "<!-->" close at once, as in a
				// browser.
				end := strings.Index(raw[i+2:], "-->")
				if end < 0 {
					break
				}
				i += 2 + end + 3
				continue
			}
			end := -1
			if skip == "" && !tagStart(raw[i+1:]) {
				// As in a browser, "<" not followed by a letter, '/', '!' or
				// '?' starts no tag ("1 < 2").
				b.WriteByte('<')
				i++
				continue
			}
			if !unclosed {
				end = strings.IndexByte(raw[i:], '>')
				unclosed = end < 0
			}
			if end < 0 {
				if skip != "" {
					break
				}
				b.WriteByte('<')
				i++
				continue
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
			if b.Len()+len(chunk) > limit {
				cut := limit - b.Len()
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

// tagStart reports whether the bytes after a '<' can open a tag, comment or
// declaration.
func tagStart(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || c == '/' || c == '!' || c == '?'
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

// entityReplacer decodes the few entities HTML text runs use. A Replacer is
// safe for concurrent use, so one is built for the package.
var entityReplacer = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&nbsp;", " ")

func decodeEntities(s string) string { return entityReplacer.Replace(s) }

// Docx reads paragraph text from a docx zip. It refuses a zip with too many
// entries, a path that escapes, an entry whose compression ratio looks like a
// zip bomb, or an uncompressed size above limit.
func Docx(raw []byte, limit int) (string, error) {
	return docx(raw, limit, false)
}

// DocxMarkdown is Docx with light structure: a paragraph styled Title or
// HeadingN becomes an ATX heading and a numbered or bulleted paragraph becomes
// a list item. Every other rule, bound and refusal is the same as Docx.
// Paragraph text is returned as is; the caller escapes Markdown.
func DocxMarkdown(raw []byte, limit int) (string, error) {
	return docx(raw, limit, true)
}

func docx(raw []byte, limit int, markdown bool) (string, error) {
	if limit <= 0 {
		limit = DefaultMax
	}
	if len(raw) > limit {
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
		if f.UncompressedSize64 > uint64(limit) || (len(f.Name) > 0 && f.CompressedSize64 > 0 && f.UncompressedSize64/f.CompressedSize64 > maxDocxRatio) {
			return "", reject("docx size")
		}
		rc, err := f.Open()
		if err != nil {
			return "", reject("docx")
		}
		chunk, err := readLimited(rc, limit-b.Len())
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
		if b.Len() >= limit {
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
// of them is refused, as the earlier substring scan did (pdfUnsafe lets an
// exact /OpenAction through only before a destination array): /EmbeddedFiles is
// caught by EmbeddedFile, and /JS catches /JSx and /JS#00 too, at the price of
// refusing an unusual name such as /JSONSchema. FFilter and FDecodeParms
// mark a stream whose data lives in an external file, which the scan cannot
// read. A bare /F (the external file itself) is not refused: it is too common
// a key (font resources, annotation flags) to tell apart by name.
var pdfUnsafePrefix = []string{"JS", "JavaScript", "Launch", "EmbeddedFile", "RichMedia", "OpenAction", "Encrypt", "FFilter", "FDecodeParms"}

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
		if name == "OpenAction" {
			// An array is an explicit destination (the initial view that
			// LibreOffice writes), never an action. A dictionary or an
			// indirect reference may be an action and is refused. A
			// script or launch action needs its own refused names anyway.
			if k := pdfSkipSpace(data, j); k < len(data) && data[k] == '[' {
				i = j - 1
				continue
			}
			return true
		}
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
// script, launch, embedded-file, external-file or encryption markers is
// refused. Every stream is classified by every /Filter in its dictionary
// region: Flate streams must inflate cleanly within limit bytes in total, and a
// PNG or TIFF predictor is undone and both forms are scanned; image-only
// filters (DCT, JPX, CCITTFax, JBIG2) are skipped on an image XObject only;
// unfiltered streams are read as they are. Any other filter, an indirect
// /Filter or /DecodeParms, unreadable predictor parameters, a stream without
// endstream or one that does not inflate refuses the file, because text in it
// could not be scanned. Strings are read as single bytes: CID fonts and
// ToUnicode maps are not interpreted, and a string that is not clean text is
// dropped.
func PDF(raw []byte, limit int) (string, error) {
	if limit <= 0 {
		limit = DefaultMax
	}
	if len(raw) > limit {
		return "", reject("pdf")
	}
	if pdfUnsafe(raw) {
		return "", reject("unsafe pdf")
	}
	payload := raw
	if bytes.Contains(raw, []byte("stream")) {
		decoded, err := inflatePDF(raw, limit)
		if err != nil {
			return "", err
		}
		payload = decoded
		if pdfUnsafe(payload) {
			return "", reject("unsafe pdf")
		}
	}
	text := pdfText(payload, limit)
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
// inflated (and, with a predictor, also un-predicted), unfiltered streams as
// they are, image streams left out. It is refused when a stream has no
// endstream, a filter it cannot read or a skippable filter on something that
// is not an image, when a Flate stream does not inflate cleanly or its
// predictor parameters cannot be read, when the inflated total passes limit,
// when there are more than maxPDFStreams streams, or when streams exist and
// none yields bytes. The bytes recovered from a broken Flate stream are
// scanned first, so an unsafe one is reported as such.
func inflatePDF(raw []byte, limit int) ([]byte, error) {
	var out bytes.Buffer
	rest := raw
	streams, inflated := 0, 0
	for {
		start, body := pdfStreamKeyword(rest)
		if start < 0 {
			break
		}
		dict := rest[:start]
		rest = rest[body:]
		end := bytes.Index(rest, []byte("endstream"))
		if end < 0 {
			// A reader takes /Length bytes; nothing here can be scanned.
			return nil, reject("pdf stream")
		}
		chunk := rest[:end]
		rest = rest[end+len("endstream"):]
		streams++
		if streams > maxPDFStreams {
			return nil, reject("pdf streams")
		}
		info, ok := pdfStreamFilters(dict)
		if !ok {
			return nil, reject("pdf filter")
		}
		if !info.flate {
			// Not decoded here. A "stream" inside it means the stream
			// boundaries are not what they seem (a keyword in a string
			// swallowing a real stream), so the file is refused.
			if k, _ := pdfStreamKeyword(chunk); k >= 0 {
				return nil, reject("pdf stream")
			}
			if !info.filtered {
				out.Write(chunk)
				out.WriteByte('\n')
			} else if !pdfImageDict(pdfLastDict(dict)) {
				// Image filters are skipped only on an image XObject.
				return nil, reject("pdf filter")
			}
			continue
		}
		pred, ok := pdfPredictor(dict)
		if !ok {
			return nil, reject("pdf predictor")
		}
		layers := max(info.layers, 1)
		if layers > 1 && pred.predictor > 1 {
			// Which layer a predictor belongs to is not tracked.
			return nil, reject("pdf predictor")
		}
		// Each Flate in a chain is applied in turn, within the shared
		// budget, and every layer is scanned.
		data := chunk
		for range layers {
			next, err := inflateStream(data, limit-inflated)
			if err != nil {
				if pdfUnsafe(next) {
					return nil, reject("unsafe pdf")
				}
				return nil, err
			}
			inflated += len(next)
			out.Write(next)
			// A separator, so a token cannot run across two streams.
			out.WriteByte('\n')
			data = next
		}
		if pred.predictor > 1 {
			un, ok := pdfUnpredict(data, pred)
			if !ok {
				return nil, reject("pdf predictor")
			}
			out.Write(un)
			out.WriteByte('\n')
		}
	}
	if out.Len() == 0 {
		if streams > 0 {
			return nil, reject("pdf stream")
		}
		return raw, nil
	}
	return out.Bytes(), nil
}

// pdfStreamKeyword returns the offset of the next stream keyword in data and
// the offset where its data starts, or -1. A keyword is "stream" that does
// not follow a letter, a name slash or a non-ASCII byte (so "endstream",
// "upstream", "Bitstream" and /stream are not keywords) but may follow ">>",
// whitespace, another delimiter or a digit (a lenient reader accepts
// "/Length 77stream"), and that ends its line: optional spaces or tabs, an
// optional comment, then CR, LF or CRLF. The data starts after that line end.
func pdfStreamKeyword(data []byte) (int, int) {
	off := 0
	for {
		i := bytes.Index(data[off:], []byte("stream"))
		if i < 0 {
			return -1, -1
		}
		i += off
		off = i + len("stream")
		if i > 0 {
			c := data[i-1]
			if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || c == '/' || c >= 0x80 {
				continue
			}
		}
		j := off
		for j < len(data) && (data[j] == ' ' || data[j] == '\t') {
			j++
		}
		if j < len(data) && data[j] == '%' {
			for j < len(data) && data[j] != '\r' && data[j] != '\n' {
				j++
			}
			if j == len(data) {
				// No line end follows, so no later "stream" can be a
				// keyword either; stopping keeps this linear.
				return -1, -1
			}
		}
		switch {
		case j < len(data) && data[j] == '\r':
			j++
			if j < len(data) && data[j] == '\n' {
				j++
			}
		case j < len(data) && data[j] == '\n':
			j++
		default:
			// Readers skip to the next line after the keyword, so after a
			// dictionary end or a number anything up to the line end still
			// opens a stream. Elsewhere such a "stream" is ordinary text.
			if !pdfStreamOpener(data[:i]) {
				continue
			}
			for j < len(data) && data[j] != '\r' && data[j] != '\n' {
				j++
			}
			if j < len(data) && data[j] == '\r' {
				j++
			}
			if j < len(data) && data[j] == '\n' {
				j++
			}
		}
		return i, j
	}
}

// pdfStreamOpener reports whether the bytes before a "stream" word end, after
// any PDF whitespace, in ">>" or a digit: the places a stream keyword follows.
func pdfStreamOpener(before []byte) bool {
	k := len(before)
	for k > 0 {
		switch before[k-1] {
		case ' ', '\t', '\r', '\n', '\f', 0:
			k--
			continue
		}
		break
	}
	if k == 0 {
		return false
	}
	c := before[k-1]
	return ('0' <= c && c <= '9') || (c == '>' && k >= 2 && before[k-2] == '>')
}

type pdfFilterInfo struct {
	flate    bool // some name in the region is a Flate filter
	filtered bool // the region has a /Filter key
	layers   int  // the most Flate filters in one /Filter value
}

// pdfStreamFilters classifies the stream whose dictionary ends dict (the
// bytes since the previous stream). Every /Filter in the region counts,
// whether in a nested dictionary, a string or a comment, so a decoy cannot
// hide the real one: each value must be a name or an array of names, each a
// Flate or an image-only filter, or ok is false. flate is true when any name
// in the region is a Flate filter.
func pdfStreamFilters(dict []byte) (info pdfFilterInfo, ok bool) {
	for i := 0; i < len(dict); i++ {
		if dict[i] != '/' {
			continue
		}
		j := pdfNameEnd(dict, i+1)
		name := pdfDecodeName(dict[i+1 : j])
		i = j - 1
		if pdfFlateFilters[name] {
			info.flate = true
		}
		if name != "Filter" {
			continue
		}
		info.filtered = true
		filters, ok := pdfNameValue(dict, j)
		if !ok {
			return info, false
		}
		layers := 0
		for _, f := range filters {
			switch {
			case pdfFlateFilters[f]:
				info.flate = true
				layers++
			case !pdfSkipFilters[f]:
				return info, false
			}
		}
		info.layers = max(info.layers, layers)
	}
	return info, true
}

// pdfNameValue reads the value at i: a name, or an array of names. ok is
// false for anything else (an indirect reference, a number, null).
func pdfNameValue(d []byte, i int) ([]string, bool) {
	i = pdfSkipSpace(d, i)
	switch {
	case i < len(d) && d[i] == '/':
		j := pdfNameEnd(d, i+1)
		return []string{pdfDecodeName(d[i+1 : j])}, true
	case i < len(d) && d[i] == '[':
		var names []string
		for i = pdfSkipSpace(d, i+1); ; i = pdfSkipSpace(d, i) {
			if i >= len(d) || (d[i] != '/' && d[i] != ']') {
				return nil, false
			}
			if d[i] == ']' {
				return names, true
			}
			j := pdfNameEnd(d, i+1)
			names = append(names, pdfDecodeName(d[i+1:j]))
			i = j
		}
	}
	return nil, false
}

// pdfSkipToken returns the end of the string, comment or other single byte
// at d[i], so a lexer does not read delimiters inside strings.
func pdfSkipToken(d []byte, i int) int {
	switch d[i] {
	case '%':
		for i < len(d) && d[i] != '\n' && d[i] != '\r' {
			i++
		}
		return i
	case '(':
		depth := 0
		for ; i < len(d); i++ {
			switch d[i] {
			case '\\':
				i++
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return i
	case '<':
		if i+1 < len(d) && d[i+1] == '<' {
			return i + 2
		}
		for i < len(d) && d[i] != '>' {
			i++
		}
		return min(i+1, len(d))
	}
	return i + 1
}

// pdfLastDict returns the last top-level dictionary in region when only
// whitespace or comments follow it (the stream's own dictionary), or nil.
func pdfLastDict(region []byte) []byte {
	depth, start, lastStart, lastEnd := 0, 0, -1, -1
	for i := 0; i < len(region); {
		switch {
		case region[i] == '<' && i+1 < len(region) && region[i+1] == '<':
			if depth == 0 {
				start = i
			}
			depth++
			i += 2
		case region[i] == '>' && i+1 < len(region) && region[i+1] == '>' && depth > 0:
			depth--
			i += 2
			if depth == 0 {
				lastStart, lastEnd = start, i
			}
		default:
			i = pdfSkipToken(region, i)
		}
	}
	if lastEnd < 0 || depth != 0 || pdfSkipSpace(region, lastEnd) != len(region) {
		return nil
	}
	return region[lastStart:lastEnd]
}

// pdfImageDict reports whether d is an image XObject dictionary: every
// top-level /Subtype is /Image, there is at least one, and no name anywhere
// in it (strings included) says object stream, cross-reference stream or
// form.
func pdfImageDict(d []byte) bool {
	if d == nil {
		return false
	}
	for i := 0; i < len(d); i++ {
		if d[i] != '/' {
			continue
		}
		j := pdfNameEnd(d, i+1)
		switch pdfDecodeName(d[i+1 : j]) {
		case "ObjStm", "XRef", "Form":
			return false
		}
		i = j - 1
	}
	image := false
	depth := 0
	for i := 0; i < len(d); {
		switch {
		case d[i] == '<' && i+1 < len(d) && d[i+1] == '<':
			depth++
			i += 2
		case d[i] == '>' && i+1 < len(d) && d[i+1] == '>':
			depth--
			i += 2
		case d[i] == '/':
			j := pdfNameEnd(d, i+1)
			if depth == 1 && pdfDecodeName(d[i+1:j]) == "Subtype" {
				v, ok := pdfNameValue(d, j)
				if !ok || len(v) != 1 || v[0] != "Image" {
					return false
				}
				image = true
			}
			i = j
		default:
			i = pdfSkipToken(d, i)
		}
	}
	return image
}

type pdfPred struct{ predictor, colors, bpc, columns int }

var pdfIndirect = regexp.MustCompile(`(^|[\s\[\]<>/(])\d+\s+\d+\s+R($|[\s\[\]<>/(])`)

// pdfPredictor reads the predictor parameters of a Flate stream from every
// /DecodeParms in the region. A value that is not a dictionary, an array of
// dictionaries or null, an indirect reference inside one, a parameter that
// is not a plain integer in range, or two different values for one
// parameter make ok false: a reader would apply a predictor the scan could
// not undo. Predictor 1 (or none) means no predictor.
func pdfPredictor(region []byte) (pdfPred, bool) {
	p := pdfPred{predictor: 1, colors: 1, bpc: 8, columns: 1}
	seen := map[string]int{}
	for i := 0; i < len(region); i++ {
		if region[i] != '/' {
			continue
		}
		j := pdfNameEnd(region, i+1)
		name := pdfDecodeName(region[i+1 : j])
		i = j - 1
		if name != "DecodeParms" && name != "DP" {
			continue
		}
		k := pdfSkipSpace(region, j)
		var ext []byte
		switch {
		case bytes.HasPrefix(region[k:], []byte("null")):
			continue
		case bytes.HasPrefix(region[k:], []byte("<<")), bytes.HasPrefix(region[k:], []byte("[")):
			e := pdfValueEnd(region, k)
			if e < 0 {
				return p, false
			}
			ext = region[k:e]
			// A nested /DecodeParms is read with this one, not again,
			// so deep nesting costs linear time.
			i = e - 1
		default:
			return p, false
		}
		if pdfIndirect.Match(ext) {
			return p, false
		}
		for a := 0; a < len(ext); a++ {
			if ext[a] != '/' {
				continue
			}
			b := pdfNameEnd(ext, a+1)
			key := pdfDecodeName(ext[a+1 : b])
			a = b - 1
			switch key {
			case "Predictor", "Colors", "BitsPerComponent", "Columns":
			default:
				continue
			}
			v, ok := pdfInt(ext, b)
			if !ok {
				return p, false
			}
			if old, dup := seen[key]; dup && old != v {
				return p, false
			}
			seen[key] = v
		}
	}
	if v, ok := seen["Predictor"]; ok {
		p.predictor = v
	}
	if v, ok := seen["Colors"]; ok {
		p.colors = v
	}
	if v, ok := seen["BitsPerComponent"]; ok {
		p.bpc = v
	}
	if v, ok := seen["Columns"]; ok {
		p.columns = v
	}
	switch {
	case p.predictor == 1:
		return p, true
	case p.predictor != 2 && (p.predictor < 10 || p.predictor > 15):
		return p, false
	case p.colors < 1 || p.colors > 32 || p.columns < 1 || p.columns > 1<<20:
		return p, false
	case p.bpc != 1 && p.bpc != 2 && p.bpc != 4 && p.bpc != 8 && p.bpc != 16:
		return p, false
	case p.predictor == 2 && p.bpc != 8:
		// TIFF differencing is undone only for 8-bit components.
		return p, false
	}
	return p, true
}

// pdfValueEnd returns the end of the dictionary or array that starts at
// d[i], or -1 when it is not closed.
func pdfValueEnd(d []byte, i int) int {
	depth := 0
	for i < len(d) {
		switch {
		case d[i] == '<' && i+1 < len(d) && d[i+1] == '<', d[i] == '[':
			depth++
			if d[i] == '<' {
				i++
			}
			i++
		case d[i] == '>' && i+1 < len(d) && d[i+1] == '>', d[i] == ']':
			depth--
			if d[i] == '>' {
				i++
			}
			i++
			if depth == 0 {
				return i
			}
		default:
			i = pdfSkipToken(d, i)
		}
	}
	return -1
}

// pdfInt reads a non-negative integer value at i that is not the start of
// an indirect reference.
func pdfInt(d []byte, i int) (int, bool) {
	i = pdfSkipSpace(d, i)
	j := i
	for j < len(d) && d[j] >= '0' && d[j] <= '9' && j-i < 8 {
		j++
	}
	if j == i || (j < len(d) && !pdfDelim(d[j])) {
		return 0, false
	}
	n := 0
	for _, c := range d[i:j] {
		n = n*10 + int(c-'0')
	}
	return n, true
}

// pdfUnpredict undoes a TIFF (2) or PNG (10 to 15) predictor. Each PNG row
// carries its own filter type; a type above 4 makes ok false. A short last
// row is decoded as far as it goes. Working buffers never exceed the data.
func pdfUnpredict(data []byte, p pdfPred) ([]byte, bool) {
	bpp := (p.colors*p.bpc + 7) / 8
	rowLen := (p.colors*p.bpc*p.columns + 7) / 8
	if p.predictor == 2 {
		out := append([]byte(nil), data...)
		for off := 0; off < len(out); off += rowLen {
			row := out[off:min(off+rowLen, len(out))]
			for j := bpp; j < len(row); j++ {
				row[j] += row[j-bpp]
			}
		}
		return out, true
	}
	width := min(rowLen, len(data))
	prev, cur := make([]byte, width), make([]byte, width)
	out := make([]byte, 0, len(data))
	for off := 0; off < len(data); off += rowLen + 1 {
		t := data[off]
		row := data[off+1 : min(off+1+rowLen, len(data))]
		for j, x := range row {
			var a, c byte
			if j >= bpp {
				a, c = cur[j-bpp], prev[j-bpp]
			}
			b := prev[j]
			switch t {
			case 0:
			case 1:
				x += a
			case 2:
				x += b
			case 3:
				x += a>>1 + b>>1 + a&b&1 // floor((a+b)/2) without leaving byte
			case 4:
				x += paeth(a, b, c)
			default:
				return nil, false
			}
			cur[j] = x
		}
		out = append(out, cur[:len(row)]...)
		prev, cur = cur, prev
	}
	return out, true
}

func paeth(a, b, c byte) byte {
	p := int(a) + int(b) - int(c)
	pa, pb, pc := abs(p-int(a)), abs(p-int(b)), abs(p-int(c))
	switch {
	case pa <= pb && pa <= pc:
		return a
	case pb <= pc:
		return b
	}
	return c
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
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
func pdfText(data []byte, limit int) string {
	var b strings.Builder
	var operand, arr, lastArr []byte
	haveOperand, inArr, haveArr := false, false, false
	emit := func(s []byte) {
		if len(s) == 0 || b.Len() >= limit {
			return
		}
		if b.Len()+len(s) > limit {
			cut := limit - b.Len()
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			s = s[:cut]
		}
		b.Write(s)
		b.WriteByte('\n')
	}
	for i := 0; i < len(data) && b.Len() < limit; {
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
				lit = append(lit, byte(v&0xff)) // PDF octal escapes are taken modulo 256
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

func readLimited(r io.Reader, limit int) ([]byte, error) {
	if limit < 0 {
		limit = 0
	}
	buf, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, reject("read")
	}
	if len(buf) > limit {
		return nil, reject("size")
	}
	return buf, nil
}
