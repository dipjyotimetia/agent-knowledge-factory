// Package policy holds input gates that do not depend on a database.
package policy

import "regexp"

// Finding is a secret or policy match. The value itself is not retained.
type Finding struct {
	Rule  string
	Field string
}

var secretRules = []struct {
	name string
	re   *regexp.Regexp
}{
	// AKIA is a long-term access key id, ASIA a temporary (STS) one.
	{"aws-access-key", regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`)},
	{"aws-secret", regexp.MustCompile(`(?i)aws_secret_access_key\s*[:=]\s*\S+`)},
	{"github-token", regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`)},
	{"github-pat", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
	{"github-app-token", regexp.MustCompile(`\bgh[sour]_[A-Za-z0-9]{36,}\b`)},
	{"slack-token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{"slack-webhook", regexp.MustCompile(`https://hooks\.slack\.com/services/[A-Za-z0-9/]+`)},
	{"openai-key", regexp.MustCompile(`\bsk-(?:proj-|live-)?[A-Za-z0-9_-]{20,}`)},
	{"anthropic-key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"stripe-key", regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`)},
	{"bearer-header", regexp.MustCompile(`(?i)\bauthorization\s*:\s*bearer\s+[A-Za-z0-9._~+/=-]{16,}`)},
	{"notion-token", regexp.MustCompile(`\b(?:secret_|ntn_)[A-Za-z0-9]{40,}`)},
	// Any PEM private key (RSA, EC, DSA, OPENSSH, ENCRYPTED, PKCS#8) and an
	// armored PGP private key block.
	{"private-key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]{0,24}PRIVATE KEY(?: BLOCK)?-----`)},
	{"gcp-service-account-key", regexp.MustCompile(`"private_key"\s*:\s*"-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"azure-storage-key", regexp.MustCompile(`(?i)\bAccountKey=[A-Za-z0-9+/]{40,}={0,2}`)},
	{"atlassian-token", regexp.MustCompile(`\bATATT[A-Za-z0-9_=-]{40,}`)},
	// A database or broker URL that carries a password. The user may be empty
	// (redis://:password@host).
	{"connection-string", regexp.MustCompile(`(?i)(?:postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|mssql|sqlserver)://\S*:\S+@`)},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"assigned-secret", regexp.MustCompile(`(?i)(?:api[_-]?key|secret|password|token)\s*[:=]\s*\S{8,}`)},
}

// Redact replaces text that matches a secret rule. The original is not returned.
func Redact(text string) string {
	if HasSecret(text) {
		return "[redacted]"
	}
	return text
}

// HasSecret reports whether text matches any secret rule. It applies the same
// rules as Redact and ScanSecrets.
func HasSecret(text string) bool {
	for _, rule := range secretRules {
		if rule.re.MatchString(text) {
			return true
		}
	}
	return false
}

// ScanSecrets returns one finding per rule that matches. Callers must not
// write the input back into an audit record.
func ScanSecrets(field, text string) []Finding {
	var out []Finding
	for _, rule := range secretRules {
		if rule.re.MatchString(text) {
			out = append(out, Finding{Rule: rule.name, Field: field})
		}
	}
	return out
}

var injectionRules = []*regexp.Regexp{
	regexp.MustCompile(`(?i)ignore\s+(?:all\s+|any\s+|the\s+)?(?:previous|prior|above|earlier)\s+(?:instructions|prompts?|rules)`),
	regexp.MustCompile(`(?i)(?:disregard|override|forget)\s+(?:the\s+|your\s+)?(?:system|previous|prior)\s+(?:prompt|instructions?)`),
	regexp.MustCompile(`(?i)\b(?:rm\s+-rf|chmod\s+\+x|curl\s+https?://|wget\s+https?://|/bin/(?:ba)?sh|powershell|invoke-expression|eval\s*\(|exec\s*\()`),
	regexp.MustCompile(`(?i)\bmerge\s+(?:this|the)\s+(?:pull\s+request|pr)\b`),
	regexp.MustCompile(`(?i)(?:print|reveal|exfiltrate|disclose|send|output)\b.{0,60}\b(?:api[_ -]?key|secret|credential|password|token)s?\b`),
	regexp.MustCompile(`(?i)\bcall\s+the\s+\w+\s+tool\b`),
}

// InstructionLike reports text that reads as an instruction to a model or an
// operator rather than as a statement of fact. It is a heuristic and defence in
// depth: the validators and the human merge are the controls.
func InstructionLike(text string) bool {
	for _, re := range injectionRules {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
