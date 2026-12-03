package sharepoint

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

var docxName = regexp.MustCompile(`^word/(document|header[0-9]*|footer[0-9]*)\.xml$`)

// ExtractHTML renders page HTML as text. script and style contents are
// dropped. The result is capped at max bytes.
func ExtractHTML(raw string, max int) (string, error) {
	if max <= 0 {
		max = 1 << 20
	}
	if len(raw) > max*8 {
		return "", fmt.Errorf("%w: html", ingestion.ErrContentRejected)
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
		return "", fmt.Errorf("%w: empty page", ingestion.ErrContentRejected)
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

// ExtractDocx reads paragraph text from a docx zip. It refuses a zip with
// too many entries, a path that escapes, or an uncompressed size above max.
func ExtractDocx(raw []byte, max int) (string, error) {
	if max <= 0 {
		max = 1 << 20
	}
	if len(raw) > max {
		return "", fmt.Errorf("%w: docx", ingestion.ErrContentRejected)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("%w: docx", ingestion.ErrContentRejected)
	}
	if len(zr.File) > 64 {
		return "", fmt.Errorf("%w: docx entries", ingestion.ErrContentRejected)
	}
	var b strings.Builder
	for _, f := range zr.File {
		if !docxName.MatchString(f.Name) || strings.Contains(f.Name, "..") {
			continue
		}
		if f.UncompressedSize64 > uint64(max) || (len(f.Name) > 0 && f.CompressedSize64 > 0 && f.UncompressedSize64/f.CompressedSize64 > 100) {
			return "", fmt.Errorf("%w: docx size", ingestion.ErrContentRejected)
		}
		rc, err := f.Open()
		if err != nil {
			return "", fmt.Errorf("%w: docx", ingestion.ErrContentRejected)
		}
		chunk, err := readLimited(rc, max-b.Len())
		_ = rc.Close()
		if err != nil {
			return "", err
		}
		text, err := docxText(chunk)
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
		return "", fmt.Errorf("%w: empty docx", ingestion.ErrContentRejected)
	}
	return out, nil
}

func docxText(raw []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var b strings.Builder
	var inText bool
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("%w: docx xml", ingestion.ErrContentRejected)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			inText = t.Name.Local == "t"
		case xml.EndElement:
			if t.Name.Local == "t" {
				inText = false
			}
			if t.Name.Local == "p" {
				b.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				b.Write(t)
			}
		}
	}
	return b.String(), nil
}

var pdfUnsafe = [][]byte{
	[]byte("/JavaScript"), []byte("/JS"), []byte("/Launch"), []byte("/EmbeddedFile"),
	[]byte("/RichMedia"), []byte("/OpenAction"), []byte("/Encrypt"),
}

// ExtractPDF pulls literal text from a small PDF. A file with script, launch,
// embedded-file or encryption markers is refused. Flate streams are inflated
// only up to max bytes.
func ExtractPDF(raw []byte, max int) (string, error) {
	if max <= 0 {
		max = 1 << 20
	}
	if len(raw) > max || !utf8.Valid(raw) && len(raw) > max {
		return "", fmt.Errorf("%w: pdf", ingestion.ErrContentRejected)
	}
	if len(raw) > max {
		return "", fmt.Errorf("%w: pdf", ingestion.ErrContentRejected)
	}
	for _, bad := range pdfUnsafe {
		if bytes.Contains(raw, bad) {
			return "", fmt.Errorf("%w: unsafe pdf", ingestion.ErrContentRejected)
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
				return "", fmt.Errorf("%w: unsafe pdf", ingestion.ErrContentRejected)
			}
		}
	}
	text := pdfLiterals(payload, max)
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("%w: empty pdf", ingestion.ErrContentRejected)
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
			return nil, fmt.Errorf("%w: pdf stream", ingestion.ErrContentRejected)
		}
		if n > int64(max) || out.Len() > max {
			return nil, fmt.Errorf("%w: pdf stream", ingestion.ErrContentRejected)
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
		return nil, fmt.Errorf("%w: read", ingestion.ErrContentRejected)
	}
	if len(buf) > max {
		return nil, fmt.Errorf("%w: size", ingestion.ErrContentRejected)
	}
	return buf, nil
}
