package policy

import (
	"strings"
	"testing"
)

func TestFindPIIDetectsEachKind(t *testing.T) {
	cases := []struct {
		kind, value string
	}{
		{PIIEmail, "jane.doe@example.test"},
		{PIIEmail, "ops+alerts@bank.example.co.uk"},
		{PIIPhone, "+44 20 7946 0958"},
		{PIIPhone, "+1 (415) 555-1212"},
		{PIIPhone, "+61 2 9374 4000"},
		{PIIPhone, "+919876543210"},
		{PIIPhone, "415-555-1212"},
		{PIIPhone, "555-123-4567"},
		{PIIPhone, "(415) 555-1212"},
		{PIIPhone, "1-800-555-0199"},
		{PIICard, "4111 1111 1111 1111"},
		{PIICard, "4111111111111111"},
		{PIICard, "5500-0000-0000-0004"},
		{PIICard, "3782 822463 10005"},
		{PIIIBAN, "GB82 WEST 1234 5698 7654 32"},
		{PIIIBAN, "GB82WEST12345698765432"},
		{PIIIBAN, "DE89 3704 0044 0532 0130 00"},
		{PIIIBAN, "FR14 2004 1010 0505 0001 3M02 606"},
		{PIIUSSSN, "123-45-6789"},
		{PIIUKNINO, "AB123456C"},
		{PIIUKNINO, "AB 12 34 56 C"},
		{PIICASIN, "130 692 544"},
		{PIIESDNI, "12345678Z"},
		{PIIESDNI, "X1234567L"},
	}
	for _, tc := range cases {
		text := "Customer record: " + tc.value + ", see ticket."
		got := FindPII(text)
		if len(got) != 1 || got[0].Kind != tc.kind || text[got[0].Start:got[0].End] != tc.value {
			t.Errorf("%s %q: got %+v", tc.kind, tc.value, got)
		}
	}
}

func TestFindPIILabelledForms(t *testing.T) {
	for _, tc := range []struct{ text, kind, value string }{
		{"phone: 020 7946 0958", PIIPhone, "020 7946 0958"},
		{"Tel. 07700 900123", PIIPhone, "07700 900123"},
		{"Mobile number 0412 345 678", PIIPhone, "0412 345 678"},
		{"SSN: 123456789", PIIUSSSN, "123456789"},
	} {
		got := FindPII(tc.text)
		if len(got) != 1 || got[0].Kind != tc.kind || tc.text[got[0].Start:got[0].End] != tc.value {
			t.Errorf("%q: got %+v", tc.text, got)
		}
	}
}

func TestAadhaarVerhoeff(t *testing.T) {
	// The published Verhoeff example: 236 has check digit 3.
	if !verhoeffValid("2363") || verhoeffValid("2364") {
		t.Fatal("verhoeff check is wrong")
	}
	base := "23456789012"
	var valid string
	for d := '0'; d <= '9'; d++ {
		if verhoeffValid(base + string(d)) {
			valid = base + string(d)
		}
	}
	formatted := valid[:4] + " " + valid[4:8] + " " + valid[8:]
	if got := FindPII("id " + formatted); len(got) != 1 || got[0].Kind != PIIAadhaar {
		t.Fatalf("aadhaar %q: %+v", formatted, got)
	}
	wrong := valid[:11] + string('0'+(valid[11]-'0'+1)%10)
	if got := FindPII("id " + wrong[:4] + " " + wrong[4:8] + " " + wrong[8:]); len(got) != 0 {
		t.Fatalf("aadhaar with a bad check digit matched: %+v", got)
	}
}

func TestFindPIIRejectsInvalidChecksums(t *testing.T) {
	for _, text := range []string{
		"GB82 WEST 1234 5698 7654 33", // mod-97 fails
		"AB12 CDEF GHIJ KLMN",         // not an IBAN country
		"4111 1111 1111 1112",         // Luhn fails
		"0000 0000 0000 0000",         // repeated digit
		"1234567812345670",            // Luhn-valid, no issuer prefix
		"000-12-3456", "666-12-3456",  // SSN areas never issued
		"900-12-3456", "123-00-4567", // SSN area 9xx, group 00
		"BG123456A", "QQ123456C", // NINO prefixes never issued
		"12345678A",                             // DNI letter wrong
		"046 454 287",                           // SIN Luhn fails
		"+12 34",                                // too short for E.164
		"+1234567890123456789012",               // too long for E.164
		"git clone git@github.com:org/repo.git", // scp-style SSH remote
	} {
		if got := FindPII(text); len(got) != 0 {
			t.Errorf("%q: unexpected %+v", text, got)
		}
	}
}

func TestFindPIIFalsePositives(t *testing.T) {
	for _, text := range []string{
		"commit 4ebcf17a2fb2a42f2b6c8d9e0f1a2b3c4d5e6f70",
		"4111111111111111deadbeefdeadbeefdeadbeef",
		"digest sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"nginx@sha256:9f86d081884c7d659a2feaa0c55ad015",
		"release v1.22.3 and 1.2.3-rc.1 built with go1.25.0",
		"golang.org/x/mod@v0.1.0 and @types/node",
		"2026-12-06 and 2026-12-06T10:20:30Z and 06/12/2026 and 20261206",
		"20261206T102030Z",
		"id 123e4567-e89b-12d3-a456-426614174000",
		"hosts 192.168.100.200 and 10.0.0.1:8080 and 2001:db8::1",
		"unix 1733480000 and millis 1733480000000 and max 4294967295",
		"amount 1,234,567.89 and 12.345.678,90",
		"@@ -12,7 +12,8 @@ func main() {",
		"x := a+12345678",
		"version 1.415.555.1212.3",
		"port 5432 timeout 30s retries 3",
		"ISBN 978-3-16-148410-0",
		"error code 0x8007000E at offset 123456789",
		"uuid 550e8400e29b41d4a716446655440000",
	} {
		if got := FindPII(text); len(got) != 0 {
			var found []string
			for _, m := range got {
				found = append(found, m.Kind+":"+text[m.Start:m.End])
			}
			t.Errorf("%q: false positive %v", text, found)
		}
	}
}

func TestRedactAndMaskPII(t *testing.T) {
	text := "Wrong key. Contact jane.doe@example.test or 555-123-4567, card 4111 1111 1111 1111, IBAN GB82 WEST 1234 5698 7654 32, SSN 123-45-6789."
	red := RedactPII(text)
	want := "Wrong key. Contact [redacted-email] or [redacted-phone], card [redacted-card], IBAN [redacted-account], SSN [redacted-national-id]."
	if red != want {
		t.Fatalf("RedactPII = %q", red)
	}
	masked := MaskPII(text)
	if len(masked) != len(text) || ContainsPII(masked) {
		t.Fatalf("MaskPII = %q", masked)
	}
	for _, leaked := range []string{"jane.doe", "555-123", "4111", "GB82", "6789"} {
		if strings.Contains(masked, leaked) || strings.Contains(red, leaked) {
			t.Fatalf("leaked %q", leaked)
		}
	}
	// Unmasked bytes keep their offsets.
	if i := strings.Index(text, "Wrong key"); masked[i:i+9] != "Wrong key" {
		t.Fatal("offsets moved")
	}
	clean := "dedupe by eventId in v1.2.3"
	if RedactPII(clean) != clean || MaskPII(clean) != clean {
		t.Fatal("clean text was changed")
	}
}

func TestScanPIIReturnsKindsOnly(t *testing.T) {
	findings := ScanPII("observed", "mail a@b.example or b@c.example, call +44 20 7946 0958")
	if len(findings) != 2 || findings[0].Rule != PIIEmail || findings[1].Rule != PIIPhone || findings[0].Field != "observed" {
		t.Fatalf("findings = %+v", findings)
	}
	for _, f := range findings {
		if strings.Contains(f.Rule, "@") || strings.Contains(f.Rule, "7946") {
			t.Fatal("finding carries the value")
		}
	}
}

func FuzzMaskPIIKeepsLength(f *testing.F) {
	f.Add("call +44 20 7946 0958 or jane@example.test")
	f.Add("4111 1111 1111 1111")
	f.Fuzz(func(t *testing.T, s string) {
		m := MaskPII(s)
		if len(m) != len(s) {
			t.Fatalf("length changed: %d != %d", len(m), len(s))
		}
	})
}
