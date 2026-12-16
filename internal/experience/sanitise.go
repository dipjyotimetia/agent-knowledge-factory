package experience

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

var credPattern = regexp.MustCompile(`(?i)\b(?:authorization|proxy-authorization|cookie|set-cookie|password|passwd|token|secret|(?:x-)?api[-_ ]?key)["']?\s*[:=]\s*\S|\bbearer\s+[a-z0-9._~+/-]{8,}`)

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
// replaces personal data that policy.RedactPII detects (email, phone, card,
// IBAN and national identifiers) with fixed markers. It never executes or
// interprets the text.
func sanitiseText(text string) (string, []string, *RejectError) {
	return SanitiseText(text, MaxCorrectionBytes)
}

// SanitiseText is sanitiseText with a caller-chosen size bound. feedback classification feedback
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
	text = policy.RedactPII(text)
	return strings.TrimSpace(text), nil, nil
}
