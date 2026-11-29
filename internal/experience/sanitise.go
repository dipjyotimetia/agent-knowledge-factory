package experience

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

var (
	emailPattern = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phonePattern = regexp.MustCompile(`\b\d{3}[-. ]\d{3}[-. ]\d{4}\b`)
	ibanPattern  = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`)
	cardPattern  = regexp.MustCompile(`\b(?:\d[ -]?){13,19}\b`)
	credPattern  = regexp.MustCompile(`(?i)\b(?:authorization|proxy-authorization|cookie|set-cookie|password|passwd|token|secret|(?:x-)?api[-_ ]?key)["']?\s*[:=]\s*\S|\bbearer\s+[a-z0-9._~+/-]{8,}`)
)

// secretFindings returns the rule names that match. The matched text is never
// returned or logged.
func secretFindings(text string) []string {
	var rules []string
	for _, finding := range policy.ScanSecrets("text", text) {
		rules = append(rules, finding.Rule)
	}
	if credPattern.MatchString(text) {
		rules = append(rules, "credential-assignment")
	}
	return rules
}

// sanitiseText prepares untrusted correction text for storage. It refuses text
// that contains a credential rather than storing a partial redaction, and it
// replaces customer identifiers (email, phone, card and IBAN shapes) with fixed
// markers. It never executes or interprets the text.
func sanitiseText(text string) (string, []string, *RejectError) {
	return SanitiseText(text, MaxCorrectionBytes)
}

// SanitiseText is sanitiseText with a caller-chosen size bound. KF-29 feedback
// uses it so human text passes the same redaction as correction text.
func SanitiseText(text string, maxBytes int) (string, []string, *RejectError) {
	if !utf8.ValidString(text) {
		return "", nil, reject(ReasonInvalidField)
	}
	if len(text) > maxBytes {
		return "", nil, reject(ReasonTextTooLong)
	}
	for _, r := range text {
		if r == 0 || r == utf8.RuneError || (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return "", nil, reject(ReasonInvalidField)
		}
	}
	if rules := secretFindings(text); len(rules) > 0 {
		return "", rules, reject(ReasonSecretDetected)
	}
	text = emailPattern.ReplaceAllString(text, "[redacted-email]")
	text = phonePattern.ReplaceAllString(text, "[redacted-phone]")
	text = cardPattern.ReplaceAllStringFunc(text, func(match string) string {
		if luhnValid(match) {
			return "[redacted-card]"
		}
		return match
	})
	text = ibanPattern.ReplaceAllString(text, "[redacted-account]")
	return strings.TrimSpace(text), nil, nil
}

func luhnValid(candidate string) bool {
	sum, double, digits := 0, false, 0
	for i := len(candidate) - 1; i >= 0; i-- {
		c := candidate[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
		digits++
	}
	return digits >= 13 && sum%10 == 0
}
