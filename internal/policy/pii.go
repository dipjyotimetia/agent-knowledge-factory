package policy

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// PII kinds. A Finding from ScanPII carries one of these as its Rule.
const (
	PIIEmail   = "email"
	PIIPhone   = "phone"
	PIICard    = "payment-card"
	PIIIBAN    = "iban"
	PIIUSSSN   = "us-ssn"
	PIIUKNINO  = "uk-nino"
	PIICASIN   = "ca-sin"
	PIIESDNI   = "es-dni"
	PIIAadhaar = "in-aadhaar"
)

// PIIMatch is one detected span of personal data. Start and End are byte
// offsets into the scanned text. The matched value is not kept.
type PIIMatch struct {
	Kind       string
	Start, End int
}

// detector finds candidate spans of one kind. A detector returns only spans
// that passed its validation (checksum, number plan, prefix rules).
type detector struct {
	kind string
	find func(text string) [][2]int
}

// EmailRE matches an email address. It is the one email pattern of the PII,
// data-access and procedure detectors, so they cannot drift apart.
var EmailRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

var (
	ibanRE = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`)
	cardRE = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	ssnRE  = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	// ssnLabelRE finds an unhyphenated SSN only when it is labelled.
	ssnLabelRE = regexp.MustCompile(`(?i)\b(?:ssn|social security (?:number|no\.?))\s*[:#]?\s*(\d{3}[- ]?\d{2}[- ]?\d{4})\b`)
	ninoRE     = regexp.MustCompile(`\b[A-CEGHJ-PR-TW-Z][A-CEGHJ-NPR-TW-Z] ?\d{2} ?\d{2} ?\d{2} ?[A-D]\b`)
	sinRE      = regexp.MustCompile(`\b\d{3}[- ]\d{3}[- ]\d{3}\b`)
	dniRE      = regexp.MustCompile(`\b(?:[XYZ]-?\d{7}|\d{8})-?[A-Z]\b`)
	aadhaarRE  = regexp.MustCompile(`\b[2-9]\d{3}[ -]\d{4}[ -]\d{4}\b`)
	// intlPhoneRE is an E.164-style number: a plus sign, a country code and
	// groups. The digit count is checked after the match.
	intlPhoneRE = regexp.MustCompile(`\+[1-9]\d{0,2}(?:[ .\-]?(?:\(\d{1,5}\)|\d{1,5})){1,7}`)
	// nanpRE is the North American shape the earlier redactors used.
	nanpRE = regexp.MustCompile(`(?:\b1[-. ])?(?:\(\d{3}\) ?|\b\d{3}[-. ])\d{3}[-. ]\d{4}\b`)
	// labelPhoneRE finds a national number only after a phone label, so bare
	// digit groups in code and tables are not taken for phone numbers.
	labelPhoneRE = regexp.MustCompile(`(?i)\b(?:phone|telephone|tel|mobile|mob|cell|fax|whatsapp)(?:\s*(?:no|number|nr|#))?\.?\s*[:#]?\s*(\+?\(?\d[\d ().\-]{5,20}\d)`)
)

// detectors are tried in priority order. A later span that overlaps an
// accepted one is dropped, so an email that holds digits is not also a phone.
var detectors = []detector{
	{PIIEmail, findEmails},
	{PIIIBAN, findIBANs},
	{PIICard, findCards},
	{PIIUSSSN, findSSNs},
	{PIIUKNINO, findNINOs},
	{PIICASIN, findSINs},
	{PIIESDNI, findDNIs},
	{PIIAadhaar, findAadhaar},
	{PIIPhone, findPhones},
}

// FindPII returns the personal-data spans of text, sorted and
// non-overlapping. It is deterministic and never returns the values.
//
// A span is kept only when it overlaps no span kept before it, in detector
// order and then in each detector's own order. Kept bytes are marked in a
// table, so the overlap check costs the span's length rather than the number
// of kept spans: each regular expression returns non-overlapping matches, so
// the total work is linear in the text.
func FindPII(text string) []PIIMatch {
	var out []PIIMatch
	var taken []bool
	for _, d := range detectors {
		for _, span := range d.find(text) {
			if taken == nil {
				taken = make([]bool, len(text))
			}
			overlaps := false
			for i := span[0]; i < span[1]; i++ {
				if taken[i] {
					overlaps = true
					break
				}
			}
			if !overlaps {
				for i := span[0]; i < span[1]; i++ {
					taken[i] = true
				}
				out = append(out, PIIMatch{Kind: d.kind, Start: span[0], End: span[1]})
			}
		}
	}
	slices.SortFunc(out, func(a, b PIIMatch) int { return cmp.Compare(a.Start, b.Start) })
	return out
}

// ContainsPII reports whether text holds a detected personal-data value.
func ContainsPII(text string) bool { return len(FindPII(text)) > 0 }

// ScanPII returns one finding per kind that matches. Like ScanSecrets, the
// value is not retained, so a finding is safe to write to an audit record.
func ScanPII(field, text string) []Finding {
	var out []Finding
	seen := map[string]bool{}
	for _, m := range FindPII(text) {
		if !seen[m.Kind] {
			seen[m.Kind] = true
			out = append(out, Finding{Rule: m.Kind, Field: field})
		}
	}
	slices.SortFunc(out, func(a, b Finding) int { return cmp.Compare(a.Rule, b.Rule) })
	return out
}

// piiMarker is the fixed replacement of each kind. The email, phone, card and
// account markers are the ones experience and trace redaction always wrote.
func piiMarker(kind string) string {
	switch kind {
	case PIIEmail:
		return "[redacted-email]"
	case PIIPhone:
		return "[redacted-phone]"
	case PIICard:
		return "[redacted-card]"
	case PIIIBAN:
		return "[redacted-account]"
	default:
		return "[redacted-national-id]"
	}
}

// maxPIIPasses bounds the fixpoint loops. A replacement can make a
// neighbouring value newly isolated, so redaction repeats until it is stable.
const maxPIIPasses = 4

// RedactPII replaces each personal-data value with a fixed marker such as
// [redacted-email]. Text without personal data is returned unchanged.
func RedactPII(text string) string {
	return rewritePII(text, func(m PIIMatch, _ string) string { return piiMarker(m.Kind) })
}

// MaskPII replaces every byte of each personal-data value with '*'. The
// result has the same byte length and the same offsets as the input, so a
// byte range read from the masked text addresses the same range of the
// original. A quote copied from a masked region does not match the original
// bytes, which makes span verification against the original fail closed.
func MaskPII(text string) string {
	return rewritePII(text, func(_ PIIMatch, value string) string { return strings.Repeat("*", len(value)) })
}

func rewritePII(text string, replace func(PIIMatch, string) string) string {
	for range maxPIIPasses {
		matches := FindPII(text)
		if len(matches) == 0 {
			return text
		}
		var b strings.Builder
		b.Grow(len(text))
		last := 0
		for _, m := range matches {
			b.WriteString(text[last:m.Start])
			b.WriteString(replace(m, text[m.Start:m.End]))
			last = m.End
		}
		b.WriteString(text[last:])
		text = b.String()
	}
	return text
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWordByte(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// isolated reports that a numeric span is not part of a longer token: no word
// character touches it, and it is not one piece of a dotted, dashed, slashed
// or colon-joined number such as a version, an address or a time.
func isolated(s string, start, end int) bool {
	joiner := func(c byte) bool { return c == '.' || c == '-' || c == '/' || c == ':' || c == ',' }
	if start > 0 {
		c := s[start-1]
		if isWordByte(c) || (joiner(c) && start > 1 && isDigit(s[start-2])) {
			return false
		}
	}
	if end < len(s) {
		c := s[end]
		if isWordByte(c) || (joiner(c) && end+1 < len(s) && isDigit(s[end+1])) {
			return false
		}
	}
	return true
}

func digitsOf(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if isDigit(s[i]) {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func findEmails(text string) [][2]int {
	var out [][2]int
	for _, loc := range EmailRE.FindAllStringIndex(text, -1) {
		// user@host:path is an scp-style SSH remote such as
		// git@github.com:org/repo, not a mailbox.
		if loc[1]+1 < len(text) && text[loc[1]] == ':' && text[loc[1]+1] != ' ' && text[loc[1]+1] != '\n' {
			continue
		}
		out = append(out, [2]int{loc[0], loc[1]})
	}
	return out
}

// ibanLengths is the registered IBAN length of each country (ISO 13616).
var ibanLengths = map[string]int{
	"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16, "BG": 22, "BH": 22, "BR": 29,
	"BY": 28, "CH": 21, "CR": 22, "CY": 28, "CZ": 24, "DE": 22, "DK": 18, "DO": 28, "EE": 20, "EG": 29,
	"ES": 24, "FI": 18, "FO": 18, "FR": 27, "GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28,
	"HR": 21, "HU": 28, "IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20,
	"LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27, "MD": 24, "ME": 22, "MK": 19,
	"MR": 27, "MT": 31, "MU": 30, "NL": 18, "NO": 15, "PK": 24, "PL": 28, "PS": 29, "PT": 25, "QA": 29,
	"RO": 24, "RS": 22, "SA": 24, "SC": 31, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "ST": 25, "SV": 28,
	"TL": 23, "TN": 24, "TR": 26, "UA": 29, "VA": 22, "VG": 24, "XK": 20,
}

// findIBANs accepts a candidate only with a registered country, that
// country's length and a valid ISO 7064 mod-97 check. A candidate that runs
// on into the next word is cut back to the country length.
func findIBANs(text string) [][2]int {
	var out [][2]int
	for _, loc := range ibanRE.FindAllStringIndex(text, -1) {
		want, ok := ibanLengths[text[loc[0]:loc[0]+2]]
		if !ok {
			continue
		}
		var compact []byte
		end := -1
		for i := loc[0]; i < loc[1]; i++ {
			if text[i] == ' ' {
				continue
			}
			compact = append(compact, text[i])
			if len(compact) == want {
				end = i + 1
				break
			}
		}
		if end < 0 || (end < len(text) && isWordByte(text[end])) {
			continue
		}
		if ibanMod97(compact) == 1 {
			out = append(out, [2]int{loc[0], end})
		}
	}
	return out
}

func ibanMod97(iban []byte) int {
	rearranged := append(append([]byte{}, iban[4:]...), iban[:4]...)
	rem := 0
	for _, c := range rearranged {
		switch {
		case isDigit(c):
			rem = (rem*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			rem = (rem*100 + int(c-'A') + 10) % 97
		default:
			return -1
		}
	}
	return rem
}

func luhnValid(digits string) bool {
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// cardPrefix accepts the issuer ranges of the major networks: Visa (4),
// Mastercard (51-55, 2221-2720), Amex (34, 37), Diners (30, 36, 38, 39),
// JCB (35), Discover, UnionPay and Maestro (50, 56-69). A Luhn-valid run
// that starts with 0, 1, 7, 8 or 9 is an id or a timestamp, not a card.
func cardPrefix(d string) bool {
	switch d[0] {
	case '4', '5', '6':
		return true
	case '3':
		switch d[1] {
		case '0', '4', '5', '6', '7', '8', '9':
			return true
		}
	case '2':
		p := (int(d[0]-'0')*1000 + int(d[1]-'0')*100 + int(d[2]-'0')*10 + int(d[3]-'0'))
		return p >= 2221 && p <= 2720
	}
	return false
}

func findCards(text string) [][2]int {
	var out [][2]int
	for _, loc := range cardRE.FindAllStringIndex(text, -1) {
		d := digitsOf(text[loc[0]:loc[1]])
		if len(d) < 13 || len(d) > 19 || !cardPrefix(d) || strings.Count(d, d[:1]) == len(d) || !luhnValid(d) {
			continue
		}
		if isolated(text, loc[0], loc[1]) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
	}
	return out
}

// ssnValid applies the SSA rules: area not 000, 666 or 9xx, group not 00,
// serial not 0000.
func ssnValid(d string) bool {
	if len(d) != 9 {
		return false
	}
	area, group, serial := d[:3], d[3:5], d[5:]
	return area != "000" && area != "666" && area[0] != '9' && group != "00" && serial != "0000"
}

func findSSNs(text string) [][2]int {
	var out [][2]int
	for _, loc := range ssnRE.FindAllStringIndex(text, -1) {
		if ssnValid(digitsOf(text[loc[0]:loc[1]])) && isolated(text, loc[0], loc[1]) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
	}
	for _, loc := range ssnLabelRE.FindAllStringSubmatchIndex(text, -1) {
		if ssnValid(digitsOf(text[loc[2]:loc[3]])) && isolated(text, loc[2], loc[3]) {
			out = append(out, [2]int{loc[2], loc[3]})
		}
	}
	return out
}

// findNINOs applies the HMRC prefix rules: the character classes exclude
// D, F, I, Q, U and V (and O second), and BG, GB, KN, NK, NT, TN and ZZ are
// never issued.
func findNINOs(text string) [][2]int {
	var out [][2]int
	for _, loc := range ninoRE.FindAllStringIndex(text, -1) {
		switch text[loc[0] : loc[0]+2] {
		case "BG", "GB", "KN", "NK", "NT", "TN", "ZZ":
			continue
		}
		out = append(out, [2]int{loc[0], loc[1]})
	}
	return out
}

// findSINs accepts a Canadian SIN written 3-3-3 with one separator, a valid
// Luhn check and a first digit that is issued (not 0 or 8).
func findSINs(text string) [][2]int {
	var out [][2]int
	for _, loc := range sinRE.FindAllStringIndex(text, -1) {
		s := text[loc[0]:loc[1]]
		d := digitsOf(s)
		if s[3] != s[7] || d[0] == '0' || d[0] == '8' || !luhnValid(d) || !isolated(text, loc[0], loc[1]) {
			continue
		}
		out = append(out, [2]int{loc[0], loc[1]})
	}
	return out
}

const dniLetters = "TRWAGMYFPDXBNJZSQVHLCKE"

// findDNIs accepts a Spanish DNI (8 digits) or NIE (X, Y or Z and 7 digits)
// whose control letter is the mod-23 letter of the number.
func findDNIs(text string) [][2]int {
	var out [][2]int
	for _, loc := range dniRE.FindAllStringIndex(text, -1) {
		s := strings.ReplaceAll(text[loc[0]:loc[1]], "-", "")
		num := s[:len(s)-1]
		switch num[0] {
		case 'X':
			num = "0" + num[1:]
		case 'Y':
			num = "1" + num[1:]
		case 'Z':
			num = "2" + num[1:]
		}
		n := 0
		for i := range len(num) {
			n = n*10 + int(num[i]-'0')
		}
		if dniLetters[n%23] == s[len(s)-1] {
			out = append(out, [2]int{loc[0], loc[1]})
		}
	}
	return out
}

var verhoeffD = [10][10]int{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, {1, 2, 3, 4, 0, 6, 7, 8, 9, 5}, {2, 3, 4, 0, 1, 7, 8, 9, 5, 6},
	{3, 4, 0, 1, 2, 8, 9, 5, 6, 7}, {4, 0, 1, 2, 3, 9, 5, 6, 7, 8}, {5, 9, 8, 7, 6, 0, 4, 3, 2, 1},
	{6, 5, 9, 8, 7, 1, 0, 4, 3, 2}, {7, 6, 5, 9, 8, 2, 1, 0, 4, 3}, {8, 7, 6, 5, 9, 3, 2, 1, 0, 4},
	{9, 8, 7, 6, 5, 4, 3, 2, 1, 0},
}

var verhoeffP = [8][10]int{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, {1, 5, 7, 6, 2, 8, 3, 0, 9, 4}, {5, 8, 0, 3, 7, 9, 6, 1, 4, 2},
	{8, 9, 1, 6, 0, 4, 3, 5, 2, 7}, {9, 4, 5, 3, 1, 2, 6, 8, 7, 0}, {4, 2, 8, 6, 5, 7, 3, 9, 0, 1},
	{2, 7, 9, 3, 8, 0, 6, 4, 1, 5}, {7, 0, 4, 6, 9, 1, 3, 2, 5, 8},
}

func verhoeffValid(digits string) bool {
	c := 0
	for i := range len(digits) {
		c = verhoeffD[c][verhoeffP[i%8][int(digits[len(digits)-1-i]-'0')]]
	}
	return c == 0
}

// findAadhaar accepts an Aadhaar number written 4-4-4 with one separator, a
// first digit of 2-9 and a valid Verhoeff check. Unseparated 12-digit runs
// are left alone: they are too often timestamps.
func findAadhaar(text string) [][2]int {
	var out [][2]int
	for _, loc := range aadhaarRE.FindAllStringIndex(text, -1) {
		s := text[loc[0]:loc[1]]
		if s[4] != s[9] || !verhoeffValid(digitsOf(s)) || !isolated(text, loc[0], loc[1]) {
			continue
		}
		out = append(out, [2]int{loc[0], loc[1]})
	}
	return out
}

// findPhones finds international numbers (+ and 8 to 15 digits, the E.164
// bound), North American numbers in the separated shape, and national numbers
// that follow a phone label.
func findPhones(text string) [][2]int {
	var out [][2]int
	for _, loc := range intlPhoneRE.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if start > 0 && isWordByte(text[start-1]) {
			continue
		}
		// A greedy match can swallow a following number. Drop trailing groups
		// until the E.164 limit holds.
		for len(digitsOf(text[start:end])) > 15 {
			cut := strings.LastIndexAny(text[start:end], " .-(")
			if cut <= 0 {
				break
			}
			end = start + cut
		}
		n := len(digitsOf(text[start:end]))
		if n < 8 || n > 15 || !isolated(text, start, end) {
			continue
		}
		out = append(out, [2]int{start, end})
	}
	for _, loc := range nanpRE.FindAllStringIndex(text, -1) {
		if isolated(text, loc[0], loc[1]) {
			out = append(out, [2]int{loc[0], loc[1]})
		}
	}
	for _, loc := range labelPhoneRE.FindAllStringSubmatchIndex(text, -1) {
		n := len(digitsOf(text[loc[2]:loc[3]]))
		if n >= 7 && n <= 15 {
			out = append(out, [2]int{loc[2], loc[3]})
		}
	}
	return out
}
