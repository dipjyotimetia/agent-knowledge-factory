package textextract_test

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

// hiddenStream compresses content with padding, so the compressed bytes are
// Huffman coded and do not hold the content as plain text.
func hiddenStream(t *testing.T, content string) string {
	t.Helper()
	z := zlibStream(t, content+strings.Repeat(" ", 256))
	if strings.Contains(z, "JavaScript") {
		t.Fatalf("fixture holds plain text: %q", z)
	}
	return z
}

func pdfWithStreams(streams ...string) []byte {
	pairs := make([]string, 0, 2*len(streams))
	for _, s := range streams {
		pairs = append(pairs, "/Filter /FlateDecode", s)
	}
	return pdfWithDicts(pairs...)
}

// pdfWithDicts builds a PDF from (dictionary entries, stream data) pairs.
func pdfWithDicts(pairs ...string) []byte {
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	for i := 0; i+1 < len(pairs); i += 2 {
		fmt.Fprintf(&b, "%d 0 obj << /Length %d %s >> stream\n%s\nendstream endobj\n", i/2+1, len(pairs[i+1]), pairs[i], pairs[i+1])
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
	const jpeg = "/Subtype /Image /Filter /DCTDecode"
	flate := "/Filter /FlateDecode"
	got, err := textextract.PDF(pdfWithDicts(jpeg, image, flate, text), 1<<20)
	if err != nil || got != "Daily limit 500" {
		t.Fatalf("image first: %q %v", got, err)
	}
	got, err = textextract.PDF(pdfWithDicts(flate, text, jpeg, image), 1<<20)
	if err != nil || got != "Daily limit 500" {
		t.Fatalf("image last: %q %v", got, err)
	}
	for _, f := range []string{"/Filter [/DCTDecode]", "/Filter /JPXDecode", "/Filter /CCITTFaxDecode", "/Filter /JBIG2Decode"} {
		got, err = textextract.PDF(pdfWithDicts(f, image, flate, text), 1<<20)
		if err != nil || got != "Daily limit 500" {
			t.Fatalf("%s: %q %v", f, got, err)
		}
	}
	// Flate then DCT inflates to image bytes; an unfiltered stream is read.
	got, err = textextract.PDF(pdfWithDicts("/Filter [/FlateDecode /DCTDecode]", zlibStream(t, image), "", "BT (plain) Tj ET"), 1<<20)
	if err != nil || got != "plain" {
		t.Fatalf("chained image and plain stream: %q %v", got, err)
	}
	if _, err := textextract.PDF(pdfWithDicts(jpeg, image), 1<<20); !errors.Is(err, textextract.ErrRejected) {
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
	hidden := hiddenStream(t, "<< /S /JavaScript >> BT (x) Tj ET")
	if _, err := textextract.PDF(pdfWithStreams(hidden), 1<<20); !errors.Is(err, textextract.ErrRejected) {
		t.Fatalf("compressed marker not refused: %v", err)
	}
	// Any name that starts with JS is refused, as the substring scan did.
	for _, marker := range []string{"/JSONSchema 1", "/JSx (a)", "/JS#00 (a)", "/J#53#00 (a)"} {
		if _, err := textextract.PDF([]byte("%PDF-1.4\n<< "+marker+" >> BT (ok) Tj ET"), 1<<20); !errors.Is(err, textextract.ErrRejected) {
			t.Errorf("%s not refused: %v", marker, err)
		}
	}
}

func mustRefuse(t *testing.T, name string, raw []byte, max int) {
	t.Helper()
	if got, err := textextract.PDF(raw, max); !errors.Is(err, textextract.ErrRejected) {
		t.Errorf("%s: not refused: %q %v", name, got, err)
	}
}

// A Flate stream that does not inflate cleanly is refused; a reader ignores
// the checksum and would still run what it holds.
func TestPDFBrokenFlateStreamRefused(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	js := hiddenStream(t, "<< /S /JavaScript /JS (app.alert(1)) >>")
	flipped := []byte(js)
	flipped[len(flipped)-1] ^= 0xff
	mustRefuse(t, "bad checksum", pdfWithStreams(text, string(flipped)), 1<<20)
	mustRefuse(t, "truncated", pdfWithStreams(text, js[:len(js)-4]), 1<<20)
	benign := hiddenStream(t, "BT (other) Tj ET")
	b := []byte(benign)
	b[len(b)-1] ^= 0xff
	mustRefuse(t, "benign bad checksum", pdfWithStreams(text, string(b)), 1<<20)
	mustRefuse(t, "not deflate", pdfWithStreams(text, "\xff\xd8 image bytes"), 1<<20)
	mustRefuse(t, "abbreviated Fl", pdfWithDicts("/Filter /FlateDecode", text, "/Filter /Fl", "garbage"), 1<<20)
}

// Streams after the inflate budget are not ignored.
func TestPDFBudgetDoesNotSkipLaterStreams(t *testing.T) {
	const max = 1 << 12
	pad := "BT (" + strings.Repeat("a", 100) + ") Tj ET "
	pad = strings.Repeat(pad, max/len(pad))
	pad += strings.Repeat(" ", max-len(pad))
	js := hiddenStream(t, "<< /S /JavaScript >>")
	raw := pdfWithStreams(zlibStream(t, pad), js)
	if len(raw) > max {
		t.Fatalf("fixture too big: %d", len(raw))
	}
	mustRefuse(t, "after budget", raw, max)
	mustRefuse(t, "two streams over budget", pdfWithStreams(zlibStream(t, pad), zlibStream(t, "BT (x) Tj ET")), max)
}

// The Flate decision uses the decoded name, not the literal bytes.
func TestPDFEscapedFilterName(t *testing.T) {
	js := hiddenStream(t, "<< /S /JavaScript >> BT (x) Tj ET")
	plain := "BT (fine) Tj ET"
	mustRefuse(t, "Fl#61teDecode", pdfWithDicts("", plain, "/Filter /Fl#61teDecode", js), 1<<20)
	mustRefuse(t, "#46lateDecode array", pdfWithDicts("", plain, "/Filter [ /#46lateDecode ]", js), 1<<20)
	got, err := textextract.PDF(pdfWithDicts("/Filter /Fl#61teDecode", zlibStream(t, "BT (seen) Tj ET")), 1<<20)
	if err != nil || got != "seen" {
		t.Fatalf("escaped flate text: %q %v", got, err)
	}
}

// Filters whose text the scan cannot read, unknown filters and an indirect
// /Filter refuse the file.
func TestPDFUnreadableFiltersRefused(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	for _, f := range []string{
		"/Filter /ASCIIHexDecode", "/Filter /AHx", "/Filter /ASCII85Decode", "/Filter /A85",
		"/Filter /LZWDecode", "/Filter /LZW", "/Filter /RunLengthDecode", "/Filter /Crypt",
		"/Filter [/ASCII85Decode /FlateDecode]", "/Filter [/FlateDecode /LZWDecode]",
		"/Filter /Unknown", "/Filter 7 0 R", "/Filter [/DCTDecode 7 0 R]", "/Filter [/DCTDecode",
	} {
		mustRefuse(t, f, pdfWithDicts("/Filter /FlateDecode", text, f, "4A617661"), 1<<20)
	}
	// A decoy image filter cannot make an indirectly filtered stream skippable.
	mustRefuse(t, "decoy", pdfWithDicts("/X /DCTDecode /Filter 7 0 R", text), 1<<20)
}

// A "stream" keyword inside a string must not hide a real Flate stream.
func TestPDFFakeStreamKeywordRefused(t *testing.T) {
	js := hiddenStream(t, "<< /S /JavaScript >>")
	text := zlibStream(t, "BT (fine) Tj ET")
	raw := []byte("%PDF-1.4\n0 0 obj << /Filter /FlateDecode >> stream\n" + text + "\nendstream endobj\n1 0 obj (x stream\n) endobj 2 0 obj << /Filter /FlateDecode >> stream\n" + js + "\nendstream endobj\n")
	mustRefuse(t, "fake keyword", raw, 1<<20)
}

// Many streams cost bounded time and are refused past the cap.
func TestPDFStreamCountBounded(t *testing.T) {
	small := zlibStream(t, "BT (x) Tj ET")
	var pairs []string
	for i := 0; i < 1100; i++ {
		pairs = append(pairs, "/Filter /FlateDecode", small)
	}
	mustRefuse(t, "too many streams", pdfWithDicts(pairs...), 1<<20)
	if _, err := textextract.PDF(pdfWithDicts(pairs[:2*1000]...), 1<<20); err != nil {
		t.Fatalf("1000 streams refused: %v", err)
	}

	start := time.Now()
	var b strings.Builder
	b.WriteString("%PDF-1.4\nBT (x) Tj ET\n")
	for b.Len() < 1<<20-32 {
		b.WriteString("stream\nendstream\n")
	}
	mustRefuse(t, "empty pairs", []byte(b.String()), 1<<20)
	near := zlibStream(t, strings.Repeat("a", 2000))
	pairs = pairs[:0]
	for i := 0; i < 500; i++ {
		pairs = append(pairs, "/Filter /FlateDecode", near[:len(near)-6])
	}
	mustRefuse(t, "failing streams", pdfWithDicts(pairs...), 1<<20)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("too slow: %v", d)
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
	f.Add([]byte("%PDF-1.4\n<< /Filter [/Fl#61teDecode /DCTDecode] >> stream\nx\x9c\x03\x00\x00\x00\x00\x01endstream << >> stream\nBT (a) Tj ET endstream"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, _ := textextract.PDF(raw, 256)
		if len(got) > 256 {
			t.Fatalf("over cap: %d", len(got))
		}
	})
}
