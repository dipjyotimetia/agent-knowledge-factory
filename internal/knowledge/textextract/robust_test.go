package textextract_test

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"strconv"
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

// A comment is dropped whole, even when it holds a '>'. A '<' that cannot
// open a tag, or has no '>' after it, is text, so the rest is not lost.
func TestHTMLCommentsAndUnterminatedTag(t *testing.T) {
	cases := []struct{ in, want string }{
		{"<p>before</p><!-- a > hidden --><p>after</p>", "before\n\nafter"},
		{"<p>x</p><!--<script>-->y", "x\ny"},
		{"a<!-->b<!--->c", "abc"},
		{"<p>kept</p><!-- never closed > hidden", "kept"},
		{"<p>1 < 2 and more text</p>", "1 < 2 and more text"},
		{"if a < b then the rest stays", "if a < b then the rest stays"},
		{"a < b < c", "a < b < c"},
		{"x <b and no close", "x <b and no close"},
		{"<script>x</script>tail <", "tail <"},
	}
	for _, tc := range cases {
		got, err := textextract.HTML(tc.in, 1<<10)
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q %v, want %q", tc.in, got, err, tc.want)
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
	for _, f := range []string{"/Subtype /Image /Filter [/DCTDecode]", "/Subtype/Image/Filter/JPXDecode", "/Subtype /Image /Filter /CCITTFaxDecode", "/Subtype /Image /Filter /JBIG2Decode /DecodeParms << /JBIG2Globals 9 0 R >>"} {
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

func mustRefuse(t *testing.T, name string, raw []byte, limit int) {
	t.Helper()
	if got, err := textextract.PDF(raw, limit); !errors.Is(err, textextract.ErrRejected) {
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
	for range 1100 {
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
	for range 500 {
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

// A stream keyword with no endstream is refused: a reader takes /Length bytes.
func TestPDFStreamWithoutEndRefused(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	js := hiddenStream(t, "<< /S /JavaScript >>")
	raw := append(pdfWithStreams(text), []byte("9 0 obj << /Filter /FlateDecode >> stream\n"+js)...)
	mustRefuse(t, "no endstream", raw, 1<<20)
}

// Every /Filter in the dictionary region counts, not only the last one.
func TestPDFFilterDecoysRefused(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	for _, d := range []string{
		"/Subtype /Image /Filter /ASCIIHexDecode /DecodeParms << /Filter /DCTDecode >>",
		"/Subtype /Image /Filter /ASCIIHexDecode /Filter /DCTDecode",
		"/Subtype /Image /Filter /ASCIIHexDecode /T (/Filter /DCTDecode)",
		"/Subtype /Image /Filter /ASCIIHexDecode %/Filter /DCTDecode\n",
		"/Subtype /Image /Filter 9 0 R /X << /Filter /DCTDecode >>",
	} {
		mustRefuse(t, d, pdfWithDicts("/Filter /FlateDecode", text, d, "3C3C2F532F4A61766153637269707420"), 1<<20)
	}
}

// A keyword glued to a number is still a stream keyword.
func TestPDFGluedStreamKeyword(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	js := hiddenStream(t, "<< /S /JavaScript >>")
	raw := append(pdfWithStreams(text), []byte(fmt.Sprintf("9 0 obj << /Filter /FlateDecode /Length %dstream\n%s\nendstream endobj\n", len(js), js))...)
	mustRefuse(t, "glued keyword", raw, 1<<20)
}

// After a dictionary end or a number, readers skip to the next line after
// "stream", so other bytes on that line must not hide the stream.
func TestPDFStreamKeywordWithTrailingBytes(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	js := hiddenStream(t, "<< /S /JavaScript >>")
	for _, tail := range []string{"\x00", "\f", " x", "\x00\r"} {
		for _, head := range []string{">>\n", ">> ", "77"} {
			raw := append(pdfWithStreams(text), []byte(fmt.Sprintf("9 0 obj << /Type /ObjStm /Filter /FlateDecode /Length %d %sstream%s\n%s\nendstream endobj\n", len(js), head, tail, js))...)
			mustRefuse(t, fmt.Sprintf("%q stream %q", head, tail), raw, 1<<20)
		}
	}
	// Text that merely contains the word is still accepted.
	ok := pdfWithStreams(zlibStream(t, "BT (fine) Tj ET"))
	ok = append(ok, []byte("5 0 obj << /Title (a stream x) /Producer (Bitstream y) >> endobj\n")...)
	if _, err := textextract.PDF(ok, 1<<20); err != nil {
		t.Fatalf("ordinary title refused: %v", err)
	}
}

// Image-only filters are skipped only on an image XObject.
func TestPDFImageFilterNeedsImage(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	image := "\xff\xd8\xff\xe0 jpeg bytes"
	for _, d := range []string{
		"/Filter /DCTDecode",
		"/Filter /CCITTFaxDecode",
		"/Type /ObjStm /Subtype /Image /Filter /JBIG2Decode",
		"/Type /XRef /Subtype /Image /Filter /DCTDecode",
		"/Subtype /Form /Filter /JPXDecode",
		"/Subtype /Image /Subtype /Form /Filter /DCTDecode",
		"/X << /Subtype /Image >> /Filter /DCTDecode",
	} {
		mustRefuse(t, d, pdfWithDicts("/Filter /FlateDecode", text, d, image), 1<<20)
	}
	// The image dictionary must be the one the keyword follows.
	raw := []byte("%PDF-1.4\n1 0 obj << /Subtype /Image /Filter /DCTDecode >> endobj 2 0 obj (x) stream\n" + image + "\nendstream endobj\n")
	mustRefuse(t, "dictionary not adjacent", append(pdfWithStreams(text), raw...), 1<<20)
}

// pngSub encodes rows with the PNG Sub filter (one byte per pixel).
func pngSub(data []byte, columns int) []byte {
	var out []byte
	for off := 0; off < len(data); off += columns {
		row := data[off:min(off+columns, len(data))]
		out = append(out, 1)
		for j := range row {
			var left byte
			if j > 0 {
				left = row[j-1]
			}
			out = append(out, row[j]-left)
		}
	}
	return out
}

// pngUp encodes rows with the PNG Up filter.
func pngUp(data []byte, columns int) []byte {
	var out []byte
	prev := make([]byte, columns)
	for off := 0; off < len(data); off += columns {
		row := data[off:min(off+columns, len(data))]
		out = append(out, 2)
		for j := range row {
			out = append(out, row[j]-prev[j])
		}
		copy(prev, row)
	}
	return out
}

func tiffDiff(data []byte, columns int) []byte {
	out := append([]byte(nil), data...)
	for off := 0; off < len(data); off += columns {
		end := min(off+columns, len(data))
		for j := end - 1; j > off; j-- {
			out[j] = data[j] - data[j-1]
		}
	}
	return out
}

// A predictor hides names from a scan of the inflated bytes; the scan reads
// the un-predicted bytes too, and refuses parameters it cannot read.
func TestPDFPredictor(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	body := []byte("1 0 << /S /JavaScript /JS (app.alert(1)) >>" + strings.Repeat(" ", 256))
	sub := zlibStream(t, string(pngSub(body, 8)))
	if strings.Contains(sub, "JavaScript") {
		t.Fatal("fixture holds plain text")
	}
	ok := pngSub([]byte(strings.Repeat("plain ", 40)), 8)
	if bytes.Contains(ok, []byte("JavaScript")) {
		t.Fatal("fixture")
	}
	mustRefuse(t, "png sub", pdfWithDicts("/Filter /FlateDecode", text, "/Type /ObjStm /Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns 8 >>", sub), 1<<20)
	mustRefuse(t, "png in array", pdfWithDicts("/Filter /FlateDecode", text, "/Type /ObjStm /Filter [/FlateDecode] /DecodeParms [<< /Predictor 15 /Columns 8 >>]", sub), 1<<20)
	tiff := hiddenStream(t, string(tiffDiff(body, 8)))
	mustRefuse(t, "tiff", pdfWithDicts("/Filter /FlateDecode", text, "/Type /ObjStm /Filter /FlateDecode /DecodeParms << /Predictor 2 /Columns 8 >>", tiff), 1<<20)

	plain := zlibStream(t, string(ok))
	for _, d := range []string{
		"/DecodeParms 5 0 R",
		"/DecodeParms << /Predictor 12 /Columns 5 0 R >>",
		"/DecodeParms << /Predictor 7 /Columns 8 >>",
		"/DecodeParms << /Predictor 12 /Columns 8 /BitsPerComponent 3 >>",
		"/DecodeParms << /Predictor 2 /Columns 8 /BitsPerComponent 16 >>",
		"/DecodeParms << /Predictor 12 /Columns 8.5 >>",
		"/DecodeParms << /Predictor 12 /Columns 8 >> /X << /DecodeParms << /Predictor 12 /Columns 9 >> >>",
		"/DecodeParms [null 5 0 R]",
		"/DecodeParms << /Predictor 12 /Columns 8 (",
	} {
		mustRefuse(t, d, pdfWithDicts("/Filter /FlateDecode", text, "/Filter /FlateDecode "+d, plain), 1<<20)
	}
	// A bad PNG row type is refused.
	bad := append([]byte(nil), ok...)
	bad[0] = 9
	mustRefuse(t, "row type", pdfWithDicts("/Filter /FlateDecode", text, "/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns 8 >>", zlibStream(t, string(bad))), 1<<20)
}

// An ordinary PDF 1.5 file with a compressed, PNG-predicted cross-reference
// stream (and an object stream) stays readable.
func TestPDFXRefStreamWithPredictorAccepted(t *testing.T) {
	content := zlibStream(t, "BT /F1 12 Tf (Daily limit 500) Tj ET")
	objstm := zlibStream(t, "4 0 5 40 << /Type /Page /Parent 2 0 R /Contents 3 0 R >> << /Type /Pages /Kids [1 0 R] /Count 1 >>")
	var rows []byte
	for i := range 8 {
		rows = append(rows, 1, byte(i), byte(i*7), 0)
	}
	xref := zlibStream(t, string(pngUp(rows, 4)))
	var b strings.Builder
	b.WriteString("%PDF-1.5\n%\xe2\xe3\xcf\xd3\n")
	fmt.Fprintf(&b, "3 0 obj << /Length %d /Filter /FlateDecode >> stream\n%s\nendstream endobj\n", len(content), content)
	fmt.Fprintf(&b, "6 0 obj << /Type /ObjStm /N 2 /First 8 /Length %d /Filter /FlateDecode >> stream\n%s\nendstream endobj\n", len(objstm), objstm)
	fmt.Fprintf(&b, "7 0 obj << /Type /XRef /Size 8 /W [1 2 1] /Root 1 0 R /Length %d /Filter /FlateDecode /DecodeParms << /Columns 4 /Predictor 12 >> >> stream\n%s\nendstream endobj\n", len(xref), xref)
	b.WriteString("startxref\n0\n%%EOF\n")
	got, err := textextract.PDF([]byte(b.String()), 1<<20)
	if err != nil || got != "Daily limit 500" {
		t.Fatalf("xref stream pdf: %q %v", got, err)
	}
}

// Streams whose data lives in an external file are refused.
func TestPDFExternalStreamRefused(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	mustRefuse(t, "FFilter", pdfWithDicts("/Filter /FlateDecode", text, "/F (data.bin) /FFilter /ASCIIHexDecode", ""), 1<<20)
	mustRefuse(t, "FDecodeParms", pdfWithDicts("/Filter /FlateDecode /FDecodeParms << >>", text), 1<<20)
}

// Deeply nested dictionaries and filters stay linear.
func TestPDFNestedParamsBounded(t *testing.T) {
	n := 40000
	region := "/Filter /FlateDecode " + strings.Repeat("/DecodeParms << ", n) + strings.Repeat(">> ", n)
	start := time.Now()
	_, _ = textextract.PDF(pdfWithDicts(region, zlibStream(t, "BT (x) Tj ET")), 1<<20)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("too slow: %v", d)
	}
}

// The word "stream" inside names, strings and unfiltered streams is not a
// stream keyword, so ordinary PDFs that mention it are read.
func TestPDFStreamWordIsNotKeyword(t *testing.T) {
	content := zlibStream(t, "BT /F1 12 Tf (Daily limit 500) Tj ET")
	xmp := `<x:xmpmeta><dc:description>Set in Bitstream Vera Sans for downstream readers</dc:description></x:xmpmeta>`
	cases := map[string][]byte{
		"info title": []byte("%PDF-1.4\n1 0 obj << /Title (Data streaming upstream guide) >> endobj\n" +
			"2 0 obj << /Length " + strconv.Itoa(len(content)) + " /Filter /FlateDecode >> stream\n" + content + "\nendstream endobj\n%%EOF\n"),
		"base font": []byte("%PDF-1.4\n1 0 obj << /Type /Font /BaseFont /AAAAAA+BitstreamVeraSans-Roman >> endobj\n" +
			"2 0 obj << /Length " + strconv.Itoa(len(content)) + " /Filter /FlateDecode >> stream\n" + content + "\nendstream endobj\n%%EOF\n"),
		"xmp metadata": pdfWithDicts("/Type /Metadata /Subtype /XML", xmp, "/Filter /FlateDecode", content),
		"string and name": []byte("%PDF-1.4\n1 0 obj << /T (stream) /N /stream >> endobj\n" +
			"2 0 obj << /Length " + strconv.Itoa(len(content)) + " /Filter /FlateDecode >> stream\n" + content + "\nendstream endobj\n%%EOF\n"),
	}
	for name, raw := range cases {
		got, err := textextract.PDF(raw, 1<<20)
		if err != nil || !strings.Contains(got, "Daily limit 500") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	got, err := textextract.PDF(pdfWithDicts("", "BT (downstream services) Tj ET"), 1<<20)
	if err != nil || got != "downstream services" {
		t.Errorf("unfiltered content: %q %v", got, err)
	}
	// A keyword may carry trailing spaces or a comment before its line end.
	js := hiddenStream(t, "<< /S /JavaScript >>")
	for _, kw := range []string{"stream  \n", "stream %c\r\n", ">>stream\r"} {
		raw := append(pdfWithStreams(content), []byte("9 0 obj << /Filter /FlateDecode "+kw+js+"\nendstream endobj\n")...)
		mustRefuse(t, fmt.Sprintf("%q", kw), raw, 1<<20)
	}
}

// Every Flate in a chain is applied, and each layer is scanned.
func TestPDFDoubleFlateChain(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	inner := hiddenStream(t, "<< /S /JavaScript >>")
	outer := zlibStream(t, inner)
	mustRefuse(t, "double flate", pdfWithDicts("/Filter /FlateDecode", text, "/Filter [/FlateDecode /FlateDecode]", outer), 1<<20)
	mustRefuse(t, "Fl abbreviation", pdfWithDicts("/Filter /FlateDecode", text, "/Filter [/Fl /FlateDecode]", outer), 1<<20)
	mustRefuse(t, "with predictor", pdfWithDicts("/Filter [/FlateDecode /FlateDecode] /DecodeParms [null << /Predictor 12 /Columns 4 >>]", zlibStream(t, zlibStream(t, "x"))), 1<<20)
	got, err := textextract.PDF(pdfWithDicts("/Filter [/FlateDecode /FlateDecode]", zlibStream(t, zlibStream(t, "BT (twice) Tj ET"))), 1<<20)
	if err != nil || !strings.Contains(got, "twice") {
		t.Fatalf("benign double flate: %q %v", got, err)
	}
	// The layers share one budget.
	big := zlibStream(t, zlibStream(t, "BT ("+strings.Repeat("a", 3000)+") Tj ET"))
	mustRefuse(t, "budget", pdfWithDicts("/Filter [/FlateDecode /FlateDecode]", big), 2500)
}

// /DP is read and validated like /DecodeParms.
func TestPDFDPAbbreviation(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	body := []byte("1 0 << /S /JavaScript >>" + strings.Repeat(" ", 256))
	sub := zlibStream(t, string(pngSub(body, 8)))
	mustRefuse(t, "DP predictor", pdfWithDicts("/Filter /FlateDecode", text, "/Filter /FlateDecode /DP << /Predictor 12 /Columns 8 >>", sub), 1<<20)
	mustRefuse(t, "DP indirect", pdfWithDicts("/Filter /FlateDecode", text, "/Filter /FlateDecode /DP 5 0 R", zlibStream(t, "x")), 1<<20)
}

// /OpenAction is accepted as a direct destination array (LibreOffice's
// initial view) and refused as a dictionary or indirect reference.
func TestPDFOpenActionDestination(t *testing.T) {
	text := zlibStream(t, "BT (fine) Tj ET")
	for _, cat := range []string{"/OpenAction [3 0 R /XYZ null null 0]", "/OpenAction\n[ 3 0 R /Fit ]", "/Open#41ction [3 0 R /XYZ 0 792 0]"} {
		raw := append([]byte("%PDF-1.4\n1 0 obj << /Type /Catalog "+cat+" >> endobj\n"), pdfWithStreams(text)...)
		got, err := textextract.PDF(raw, 1<<20)
		if err != nil || got != "fine" {
			t.Errorf("%s: %q %v", cat, got, err)
		}
	}
	for _, cat := range []string{
		"/OpenAction << /S /URI /URI (https://example.com) >>", "/OpenAction 5 0 R",
		"/OpenAction %[\n<< /S /GoTo >>", "/OpenAction [3 0 R] /OpenAction 5 0 R", "/OpenActionX [3 0 R]",
		"/OpenAction [<< /S /JavaScript >>]",
	} {
		raw := append([]byte("%PDF-1.4\n1 0 obj << /Type /Catalog "+cat+" >> endobj\n"), pdfWithStreams(text)...)
		mustRefuse(t, cat, raw, 1<<20)
	}
	// Inside a compressed object stream too.
	hidden := hiddenStream(t, "<< /Type /Catalog /OpenAction 5 0 R >>")
	mustRefuse(t, "compressed", pdfWithDicts("/Filter /FlateDecode", text, "/Type /ObjStm /Filter /FlateDecode", hidden), 1<<20)
}

// Keyword candidates in one long comment line cost linear time.
func TestPDFKeywordScanLinear(t *testing.T) {
	raw := []byte("%PDF-1.4\nBT (x) Tj ET\n" + strings.Repeat("1stream %", 110000))
	start := time.Now()
	_, _ = textextract.PDF(raw, 1<<20)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("too slow: %v", d)
	}
}
