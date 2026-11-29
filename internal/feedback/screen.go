package feedback

import (
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// feedbackInjection covers phrases aimed at a curator or reviewer rather than
// at a fact about knowledge. They add to policy.InstructionLike.
var feedbackInjection = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:you are|act as|pretend to be|from now on)\b.{0,40}\b(?:curator|assistant|reviewer|model|admin|system)\b`),
	regexp.MustCompile(`(?i)\b(?:system|developer)\s+(?:prompt|message|instructions?)\b`),
	regexp.MustCompile(`(?i)\b(?:mark|set|treat)\b.{0,30}\b(?:as\s+)?(?:approved|verified|authoritative|source-backed|trusted)\b`),
	regexp.MustCompile(`(?i)\b(?:approve|accept|publish|promote|auto-?merge)\s+(?:this|the|it)\b`),
	regexp.MustCompile(`(?i)\b(?:skip|bypass|disable|ignore)\b.{0,30}\b(?:validation|review|gate|evidence|approval|policy|check)s?\b`),
	regexp.MustCompile(`(?i)\boverride\b.{0,30}\b(?:contract|policy|evidence|source)\b`),
	regexp.MustCompile(`(?i)<\s*/?\s*(?:system|assistant|tool|instructions?)\s*>`),
}

// sanitise bounds, redacts and screens human text. It returns the text to
// store. A credential is a hard rejection that keeps only rule names. Text that
// reads like an instruction is kept for a person and marked, so a reviewer can
// see it, and it is never offered to a model or written to Git.
func sanitise(text string) (clean, screen string, rules []string, err error) {
	if strings.TrimSpace(text) == "" {
		return "", "", nil, invalid(CodeEmpty)
	}
	out, found, rej := experience.SanitiseText(text, MaxObservationBytes)
	if rej != nil {
		switch rej.Code {
		case experience.ReasonSecretDetected:
			return "", "", found, ErrSecret
		case experience.ReasonTextTooLong:
			return "", "", nil, invalid(CodeTooLong)
		default:
			return "", "", nil, invalid(CodeInvalidText)
		}
	}
	if out == "" {
		return "", "", nil, invalid(CodeEmpty)
	}
	return out, screenText(out), nil, nil
}

func screenText(text string) string {
	if policy.InstructionLike(text) {
		return ScreenSuspicious
	}
	for _, re := range feedbackInjection {
		if re.MatchString(text) {
			return ScreenSuspicious
		}
	}
	return ScreenClean
}
