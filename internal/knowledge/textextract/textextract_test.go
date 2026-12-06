package textextract_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/textextract"
)

func docx(t *testing.T, body string, extra map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` + body + `</w:body></w:document>`))
	for name, data := range extra {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const structured = `<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Limits</w:t></w:r></w:p>` +
	`<w:p><w:r><w:t># plain text</w:t></w:r></w:p>` +
	`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/></w:numPr></w:pPr><w:r><w:t>first</w:t></w:r></w:p>`

func TestDocxPlainAndMarkdown(t *testing.T) {
	raw := docx(t, structured, nil)
	plain, err := textextract.Docx(raw, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if plain != "Limits\n# plain text\nfirst" {
		t.Fatalf("plain: %q", plain)
	}
	md, err := textextract.DocxMarkdown(raw, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := textextract.MarkHeading + "1Limits\n# plain text\n" + textextract.MarkListItem + "first"
	if md != want {
		t.Fatalf("markdown: %q", md)
	}
}

func TestDocxBounds(t *testing.T) {
	bomb := docx(t, `<w:p><w:r><w:t>`+strings.Repeat("a", 200000)+`</w:t></w:r></w:p>`, nil)
	if _, err := textextract.Docx(bomb, 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("compression ratio not refused: %v", err)
	}
	extra := map[string][]byte{}
	for i := 0; i < textextract.MaxDocxEntries; i++ {
		extra[fmt.Sprintf("word/media/%d.bin", i)] = []byte("x")
	}
	if _, err := textextract.Docx(docx(t, structured, extra), 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("entry count not refused: %v", err)
	}
	if _, err := textextract.Docx(docx(t, structured, nil), 10); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("size not refused: %v", err)
	}
	if _, err := textextract.Docx([]byte("not a zip"), 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("junk not refused: %v", err)
	}
	var re *textextract.RejectedError
	_, err := textextract.Docx([]byte("not a zip"), 1<<20)
	if !errors.As(err, &re) || re.Reason != "docx" || err.Error() != "content rejected: docx" {
		t.Fatalf("reason: %v", err)
	}
}

func TestPDFAndHTML(t *testing.T) {
	got, err := textextract.PDF([]byte("%PDF-1.4\nBT (Limit 500) Tj ET\n%%EOF\n"), 1<<20)
	if err != nil || got != "Limit 500" {
		t.Fatalf("pdf: %q %v", got, err)
	}
	for _, marker := range []string{"/JavaScript", "/Launch", "/EmbeddedFile", "/Encrypt", "/OpenAction"} {
		if _, err := textextract.PDF([]byte("%PDF-1.4\n"+marker+" BT (x) Tj ET"), 1<<20); !errors.Is(err, textextract.ErrRejected) {
			t.Fatalf("%s not refused: %v", marker, err)
		}
	}
	text, err := textextract.HTML(`<p>a</p><p>b</p><script>evil()</script>`, 100)
	if err != nil || strings.Contains(text, "evil") || !strings.Contains(text, "b") {
		t.Fatalf("html: %q %v", text, err)
	}
}
