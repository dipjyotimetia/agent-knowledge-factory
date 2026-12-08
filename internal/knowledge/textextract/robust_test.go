package textextract_test

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/textextract"
)

// strings.ToLower changes the byte length of U+0130 and U+023A. Offsets taken
// from the raw document must not be applied to a lowered copy.
func TestHTMLLengthChangingRunes(t *testing.T) {
	got, err := textextract.HTML("<p>İstanbul İzmir İnegöl</p>\n", 1<<10)
	if err != nil || got != "İstanbul İzmir İnegöl" {
		t.Fatalf("html: %q %v", got, err)
	}
	got, err = textextract.HTML("<div><p>İstanbul</p><script>var secret='x'</script><p>ok</p></div>\n", 1<<10)
	if err != nil || strings.Contains(got, "secret") || !strings.Contains(got, "ok") {
		t.Fatalf("script leaked: %q %v", got, err)
	}
	got, err = textextract.HTML("<p>ȺȺȺȺ</p><STYLE>body{}</STYLE><p>after</p>", 1<<10)
	if err != nil || strings.Contains(got, "body") || !strings.Contains(got, "after") {
		t.Fatalf("growing rune: %q %v", got, err)
	}
}

func TestHTMLOddInputsNeverPanic(t *testing.T) {
	cases := []struct {
		in, mustNot, must string
	}{
		{"<p>unterminated <b", "", "unterminated"},
		{"text <", "", "text"},
		{"<", "", ""},
		{">only<", "", "only"},
		{"<script>a<script>b</script>shown", "a", "shown"},
		{"<SCRIPT>hidden</SCRIPT><p>seen</p>", "hidden", "seen"},
		{"<script>hidden</ScRiPt >seen", "hidden", "seen"},
		{"<style><script>x</script>still style</style>tail", "x", "tail"},
		{"<script>never closed", "never", ""},
		{"İ<İ>İ</İ>Ⱥ<p>Ⱥ", "", "Ⱥ"},
		{"<p>\xff\xfe broken utf8</p>", "", "broken"},
		{strings.Repeat("İ", 200), "", "İ"},
	}
	for _, tc := range cases {
		got, _ := textextract.HTML(tc.in, 64)
		if tc.mustNot != "" && strings.Contains(got, tc.mustNot) {
			t.Errorf("%q: kept %q in %q", tc.in, tc.mustNot, got)
		}
		if !strings.Contains(got, tc.must) {
			t.Errorf("%q: lost %q in %q", tc.in, tc.must, got)
		}
		if len(got) > 64 {
			t.Errorf("%q: over cap: %d", tc.in, len(got))
		}
	}
}

func FuzzHTML(f *testing.F) {
	for _, s := range []string{"<p>İstanbul</p>", "<script>x</script>", "<", "a<b", "<p>ȺȺ</p><style>"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, _ := textextract.HTML(s, 32)
		if len(got) > 32 {
			t.Fatalf("over cap: %d", len(got))
		}
	})
}

func zlibStream(t *testing.T, content string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	_, _ = zw.Write([]byte(content))
	_ = zw.Close()
	return buf.String()
}

func pdfWithStreams(streams ...string) []byte {
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	for i, s := range streams {
		fmt.Fprintf(&b, "%d 0 obj << /Length %d /Filter /FlateDecode >> stream\n%s\nendstream endobj\n", i+1, len(s), s)
	}
	b.WriteString("%%EOF\n")
	return []byte(b.String())
}

func TestPDFTextOperators(t *testing.T) {
	cases := []struct{ content, want string }{
		{`BT [(Hel) -3 (lo) 20 (Wor) -1 (ld)] TJ ET`, "HelloWorld"},
		{`BT (a\(b\)c \\ d) Tj ET`, `a(b)c \ d`},
		{`BT (one\ntwo\tthree) Tj ET`, "one\ntwo\tthree"},
		{`BT (\101\102\103) Tj ET`, "ABC"},
		{`BT (nested (balanced) parens) Tj ET`, "nested (balanced) parens"},
		{"BT (line \\\ncontinued) Tj ET", "line continued"},
		{`BT <48656C6C6F> Tj ET`, "Hello"},
		{`BT <48 65 6C 6C 6F 2> Tj (x) Tj ET`, "Hello \nx"},
		{`BT [<4869> 10 (!)] TJ ET`, "Hi!"},
		{`BT (first) Tj T* (second) ' ET`, "first\nsecond"},
		{`<< /Title (not shown) >> BT (shown) Tj ET`, "shown"},
		{`BT <0001000200> Tj (kept) Tj ET`, "kept"},
	}
	for _, tc := range cases {
		got, err := textextract.PDF([]byte("%PDF-1.4\n"+tc.content+"\n%%EOF\n"), 1<<20)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.content, got, err, tc.want)
		}
	}
}

func TestPDFSkipsNonFlateStreams(t *testing.T) {
	image := "\xff\xd8\xff\xe0 not deflate at all \x00\x01"
	text := zlibStream(t, "BT [(Daily ) 5 (limit 500)] TJ ET")
	got, err := textextract.PDF(pdfWithStreams(image, text), 1<<20)
	if err != nil || got != "Daily limit 500" {
		t.Fatalf("image first: %q %v", got, err)
	}
	got, err = textextract.PDF(pdfWithStreams(text, image), 1<<20)
	if err != nil || got != "Daily limit 500" {
		t.Fatalf("image last: %q %v", got, err)
	}
	if _, err := textextract.PDF(pdfWithStreams(image), 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("no readable stream not refused: %v", err)
	}
	big := zlibStream(t, "BT ("+strings.Repeat("a", 4000)+") Tj ET")
	if _, err := textextract.PDF(pdfWithStreams(big), 2000); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("inflate bound not enforced: %v", err)
	}
}

func TestPDFUnsafeNames(t *testing.T) {
	for _, marker := range []string{
		"/JS (app.alert(1))", "/JavaScript", "/J#61vaScript", "/#4A#53 (x)", "/Launch", "/EmbeddedFiles",
		"/EmbeddedFile", "/RichMedia", "/RichMediaContent", "/OpenAction 3 0 R", "/Encrypt 5 0 R",
		"(see /JavaScript)",
	} {
		if _, err := textextract.PDF([]byte("%PDF-1.4\n"+marker+" BT (x) Tj ET"), 1<<20); !errors.Is(err, textextract.ErrRejected) {
			t.Errorf("%s not refused: %v", marker, err)
		}
	}
	// A marker hidden in a compressed stream is refused too.
	hidden := zlibStream(t, "<< /S /JavaScript >> BT (x) Tj ET")
	if _, err := textextract.PDF(pdfWithStreams(hidden), 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("compressed marker not refused: %v", err)
	}
	// /JSON is a different name from /JS.
	got, err := textextract.PDF([]byte("%PDF-1.4\n<< /JSONSchema 1 >> BT (ok) Tj ET"), 1<<20)
	if err != nil || got != "ok" {
		t.Fatalf("/JSONSchema: %q %v", got, err)
	}
}

func TestPDFMalformedNeverPanics(t *testing.T) {
	valid := pdfWithStreams(zlibStream(t, "BT [(a) (b)] TJ (c\\) Tj <4"))
	inputs := [][]byte{
		[]byte("%PDF-1.4\nBT (unterminated"),
		[]byte("%PDF-1.4\nBT (esc\\"),
		[]byte("%PDF-1.4\nBT (oct\\7"),
		[]byte("%PDF-1.4\nBT <4"),
		[]byte("%PDF-1.4\nBT [(a) (b"),
		[]byte("%PDF-1.4\n] TJ ) Tj > Tj [ [ ]] TJ"),
		[]byte("%PDF-1.4\n/FlateDecode stream\n\x00\x01\x02"),
		[]byte("%PDF-1.4\n/FlateDecode stream\nendstream"),
		[]byte("%PDF-1.4\n/"),
		[]byte("%PDF-1.4\n/#4"),
		[]byte("\xff\xfe\x00garbage(((((<<<<[[[["),
	}
	for n := 0; n <= len(valid); n += 7 {
		inputs = append(inputs, valid[:n])
	}
	for _, in := range inputs {
		got, _ := textextract.PDF(in, 1<<16)
		if strings.ContainsRune(got, 0) {
			t.Errorf("%q: NUL in output", in)
		}
	}
}

func FuzzPDF(f *testing.F) {
	f.Add([]byte("%PDF-1.4\nBT [(Hel) -3 (lo)] TJ <4869> Tj (a\\(b\\)) Tj ET"))
	f.Add([]byte("%PDF-1.4\n/FlateDecode stream\nx\x9c\x03\x00\x00\x00\x00\x01endstream"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, _ := textextract.PDF(raw, 256)
		if len(got) > 256 {
			t.Fatalf("over cap: %d", len(got))
		}
	})
}
