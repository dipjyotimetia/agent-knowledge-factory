// Package steering mines in-band human steering from a sanitised transcript
// into a skill proposal. The proposal quotes the human span and always needs
// a person's review. Raw chat is not served knowledge, and a span that matches
// a secret rule is dropped rather than redacted into the skill.
package steering

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

const (
	maxSpans = 32
	maxText  = 2048
	maxQuote = 400
)

// Span is one turn of a sanitised transcript. Text is untrusted.
type Span struct {
	ID    string
	RunID string
	Role  string
	Event string
	Text  string
}

// Result is a skill proposal. NeedsHumanReview is always true. The body quotes
// the human span and does not contain a dropped secret.
type Result struct {
	Decision         string
	Path             string
	Body             string
	Quote            string
	SpanID           string
	RunID            string
	Dropped          int
	NeedsHumanReview bool
}

var instructionRE = regexp.MustCompile(`(?i)(?:\bno[,:]?\s+do\b|\buse this [a-z0-9][a-z0-9 _-]{0,40}\b|\binstead[,:]?\s+(?:use|do|write|set)\b)`)

// Mine reads a bounded transcript. It returns false when no human instruction
// survives the secret scan. An approval with no instruction is not a skill.
func Mine(spans []Span) (Result, bool) {
	all := MineAll(spans)
	if len(all) == 0 {
		return Result{Dropped: dropped(spans), NeedsHumanReview: true}, false
	}
	return all[0], true
}

// dropped counts the spans Mine would drop for a secret match.
func dropped(spans []Span) int {
	if len(spans) > maxSpans {
		spans = spans[:maxSpans]
	}
	n := 0
	for _, span := range spans {
		text := clip(strings.TrimSpace(span.Text), maxText)
		if text != "" && len(policy.ScanSecrets("span", text)) > 0 {
			n++
		}
	}
	return n
}

// MineAll returns every proposal the transcript supports, in span order, so a
// caller can skip the ones it already filed and take the next.
func MineAll(spans []Span) []Result {
	if len(spans) > maxSpans {
		spans = spans[:maxSpans]
	}
	var dropped int
	var kept []Span
	for _, span := range spans {
		span.Text = clip(strings.TrimSpace(span.Text), maxText)
		span.Role = strings.ToLower(strings.TrimSpace(span.Role))
		if span.Text == "" {
			continue
		}
		if len(policy.ScanSecrets("span", span.Text)) > 0 {
			dropped++
			continue
		}
		kept = append(kept, span)
	}
	var results []Result
	for _, span := range kept {
		if !human(span) || !instructionRE.MatchString(span.Text) {
			continue
		}
		quote := clip(norm(span.Text), maxQuote)
		name := skillName(quote)
		body := skillBody(name, span.ID, quote)
		if len(policy.ScanSecrets("skill", body)) > 0 {
			dropped++
			continue
		}
		result := Result{
			Decision: curator.DecisionCreateSkill, Path: "skills/" + name + "/SKILL.md", Body: body,
			Quote: quote, SpanID: span.ID, RunID: span.RunID, Dropped: dropped, NeedsHumanReview: true,
		}
		if !curator.SignOffRequired(result.Proposal()) {
			continue
		}
		results = append(results, result)
	}
	return results
}

// Proposal is the curator proposal. It is a skill, so it cannot auto-merge.
func (r Result) Proposal() curator.Proposal {
	return curator.Proposal{
		Decision:    curator.DecisionCreateSkill,
		TargetPaths: []string{r.Path},
		Risk:        "medium",
		Model:       "steering",
		Edits:       []curator.Edit{{Path: r.Path, New: r.Body}},
		Claims: []curator.Claim{{
			Claim: "A person steered the run. The skill quotes that span and is not verified.",
			Ack:   []string{r.Quote}, ID: "steering", Subject: r.Path, Predicate: "human-steering", Value: r.Quote, Scope: "workspace",
		}},
	}
}

// Report files the proposal as a gap the existing investigation path can pick
// up. The quote is the gap's observed text, not served knowledge.
func (r Result) Report(workspace string) domain.GapReport {
	run := r.RunID
	if run == "" {
		run = "steering"
	}
	sum := sha256.Sum256([]byte(r.Quote))
	return domain.GapReport{
		WorkspaceID:   workspace,
		AgentRunID:    clip(run, 120),
		TaskKind:      "human-steering",
		Category:      domain.CategoryMissingProcedure,
		Summary:       "Human steering proposed a skill that needs review",
		Observed:      r.Quote,
		Expected:      "A reviewed skill records the instruction. It is not served before that review.",
		ClientEventID: "steering:" + hex.EncodeToString(sum[:20]),
		Suggested:     &domain.SuggestedEdit{Path: r.Path, New: r.Body},
	}
}

func human(span Span) bool {
	return span.Role == "human" || span.Event == "human.corrected"
}

func skillBody(name, spanID, quote string) string {
	if spanID == "" {
		spanID = "unspecified"
	}
	return "---\nname: " + name + "\ndescription: Human steering recorded for review. It is not verified knowledge.\n---\n\n" +
		"# Human steering\n\nA person said, in span " + spanID + ":\n\n> " + quote + "\n\n" +
		"This proposal quotes that span and needs a human review. It is not served until that review merges it. Nothing here is executed.\n"
}

func skillName(quote string) string {
	var b strings.Builder
	b.WriteString("steering")
	n := 0
	for _, field := range strings.Fields(strings.ToLower(quote)) {
		var word strings.Builder
		for _, r := range field {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				word.WriteRune(r)
			}
		}
		w := word.String()
		if len(w) < 3 || n >= 4 {
			continue
		}
		b.WriteByte('-')
		b.WriteString(w)
		n++
		if b.Len() > 48 {
			break
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "steering" {
		sum := sha256.Sum256([]byte(quote))
		name = "steering-" + hex.EncodeToString(sum[:4])
	}
	return name
}

func norm(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}
