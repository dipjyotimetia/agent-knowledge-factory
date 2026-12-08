package curator

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	fmtext "github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Retire reasons. The set is closed. A retire rewrites the item into a
// tombstone. It never deletes the file.
const (
	RetireStale        = "stale"
	RetireSuperseded   = "superseded"
	RetireLowValue     = "low-value"
	RetireContradicted = "contradicted"
)

// RetireSpec is the server-owned description of one retirement. The model may
// choose the reason and the replacement path. It does not write the tombstone.
type RetireSpec struct {
	Path         string
	Reason       string
	SupersededBy string
	// LastVerified is the server clock at the decision, not a model-supplied date.
	LastVerified time.Time
	// Query is the evaluation query the retirement is checked against.
	Query string
	// Original is the pinned file. It must already exist.
	Original string
}

// ValidRetireReason reports whether reason is in the closed set.
func ValidRetireReason(reason string) bool {
	switch reason {
	case RetireStale, RetireSuperseded, RetireLowValue, RetireContradicted:
		return true
	default:
		return false
	}
}

// BuildRetire rewrites one existing item into a tombstone and returns the
// grounded retire decision. The file stays in the tree. A skill tombstone is
// still a valid SKILL.md so the bundle loads, and the index stops serving it.
func BuildRetire(files map[string]string, spec RetireSpec) (ProposalDecision, *Violation) {
	spec.Path = path.Clean(spec.Path)
	if spec.Path == "." || strings.HasPrefix(spec.Path, "../") || strings.HasPrefix(spec.Path, "/") {
		return ProposalDecision{}, violate(CodePathDenied, "retire path is not a clean relative path")
	}
	original, ok := files[spec.Path]
	if !ok || strings.TrimSpace(original) == "" {
		if spec.Original != "" {
			original, ok = spec.Original, true
		}
	}
	if !ok {
		return ProposalDecision{}, violate("path-missing", "retire targets a file that is not in the pinned tree")
	}
	if !ValidRetireReason(spec.Reason) {
		return ProposalDecision{}, violate("retire-reason", "retire reason is not in the closed set")
	}
	if spec.LastVerified.IsZero() {
		return ProposalDecision{}, violate("retire-stamp", "retire needs a last-verified stamp")
	}
	spec.LastVerified = spec.LastVerified.UTC()
	query := strings.TrimSpace(spec.Query)
	if query == "" || utf8.RuneCountInString(query) > 200 {
		return ProposalDecision{}, violate("retire-eval", "retire needs one evaluation query")
	}
	if spec.Reason == RetireSuperseded {
		repl := path.Clean(spec.SupersededBy)
		if repl == "." || strings.HasPrefix(repl, "../") || strings.HasPrefix(repl, "/") || repl == spec.Path {
			return ProposalDecision{}, violate(CodePathDenied, "superseded_by must be a different file in the tree")
		}
		if _, exists := files[repl]; !exists {
			return ProposalDecision{}, violate("path-missing", "superseded_by is not in the pinned tree")
		}
		spec.SupersededBy = repl
	} else if strings.TrimSpace(spec.SupersededBy) != "" {
		return ProposalDecision{}, violate("retire-reason", "superseded_by is only set when the reason is superseded")
	}
	var body string
	var err error
	if isSkillPath(spec.Path) {
		body, err = tombstoneSkill(original, spec)
	} else {
		body, err = tombstoneConcept(original, spec)
	}
	if err != nil {
		return ProposalDecision{}, violate("retire-shape", "tombstone could not be built")
	}
	if len(policy.ScanSecrets("retire", body)) > 0 || len(policy.ScanSecrets("retire", original)) > 0 {
		return ProposalDecision{}, violate(CodeSecret, "retire text matches a secret pattern")
	}
	if v := CheckRetire(spec.Path, body, spec); v != nil {
		return ProposalDecision{}, v
	}
	stamp := spec.LastVerified.Format(time.RFC3339)
	claimText := fmt.Sprintf("Retire %s because %s. Last verified %s.", spec.Path, spec.Reason, stamp)
	edit := Edit{Path: spec.Path, Old: original, New: body, ClaimIDs: []string{"retire"}}
	dec := ProposalDecision{
		SchemaVersion: SchemaVersion, Decision: DecisionRetire, Method: "retire", Risk: "medium",
		Summary:          fmt.Sprintf("retire %s (%s), last verified %s", spec.Path, spec.Reason, stamp),
		Rationale:        "tombstone kept in git; the item is not deleted",
		BaseSHA:          "",
		Edits:            []Edit{edit},
		TargetPaths:      []string{spec.Path},
		EvaluationIntent: EvaluationIntent{Queries: []string{query}},
		Claims: []Claim{{
			ID: "retire", Claim: claimText, EvidenceIDs: []string{"pinned-tree"},
			Subject: spec.Path, Predicate: "retired-because", Value: spec.Reason, Scope: "workspace",
			Ack: []string{claimText},
		}},
		Operations: []Operation{{
			Kind: "replace", Path: spec.Path, OldDigest: DigestOf(original), NewDigest: DigestOf(body), Bytes: len(body),
			ClaimIDs: []string{"retire"},
		}},
	}
	return dec, nil
}

// CheckRetire is the structural eval of a tombstone: the file remains, the
// reason and stamp are present, a skill is marked retired, and a concept is
// deprecated. It does not delete.
func CheckRetire(itemPath, body string, spec RetireSpec) *Violation {
	if strings.TrimSpace(body) == "" {
		return violate("retire-shape", "retire must leave a tombstone, not an empty file")
	}
	if !strings.Contains(body, spec.Reason) {
		return violate("retire-shape", "tombstone must record the reason")
	}
	stamp := spec.LastVerified.UTC().Format(time.RFC3339)
	if !strings.Contains(body, stamp) {
		return violate("retire-stamp", "tombstone must record the last-verified stamp")
	}
	if !strings.Contains(body, "Evaluation query:") || !strings.Contains(body, spec.Query) {
		return violate("retire-eval", "tombstone must record the evaluation query")
	}
	if strings.Contains(body, "#!") {
		return violate(CodeScript, "a tombstone must not contain a script")
	}
	if isSkillPath(itemPath) {
		if !strings.Contains(body, "x-akf-status: retired") {
			return violate("retire-shape", "a retired skill must set x-akf-status retired")
		}
		return nil
	}
	if !strings.Contains(body, "status: deprecated") {
		return violate("retire-shape", "a retired concept must set status deprecated")
	}
	if spec.Reason == RetireSuperseded && !strings.Contains(body, "superseded_by:") {
		return violate("retire-shape", "a superseded item must name its replacement")
	}
	return nil
}

func isSkillPath(p string) bool {
	return strings.HasPrefix(p, "skills/") || strings.HasSuffix(p, "/SKILL.md") || p == "SKILL.md"
}

func tombstoneConcept(original string, spec RetireSpec) (string, error) {
	title := frontScalar(original, "title")
	if title == "" {
		title = "Retired knowledge"
	}
	typ := frontScalar(original, "type")
	if typ == "" {
		typ = "Reference"
	}
	owner := frontScalar(original, "x-akf-owner")
	stamp := spec.LastVerified.UTC().Format(time.RFC3339)
	day := spec.LastVerified.UTC().Format("2006-01-02")
	var b strings.Builder
	fmt.Fprintf(&b, "---\ntype: %s\ntitle: %s\ndescription: %s\nstatus: deprecated\n", yamlQuote(typ), yamlQuote(title), yamlQuote("Retired: "+spec.Reason))
	if spec.SupersededBy != "" {
		fmt.Fprintf(&b, "superseded_by: %s\n", yamlQuote(spec.SupersededBy))
	}
	fmt.Fprintf(&b, "x-akf-retire-reason: %s\nx-akf-last-verified: %s\nx-akf-valid-until: %s\n", spec.Reason, yamlQuote(stamp), yamlQuote(day))
	if owner != "" {
		fmt.Fprintf(&b, "x-akf-owner: %s\n", yamlQuote(owner))
	}
	b.WriteString("---\n\n")
	fmt.Fprintf(&b, "This item is retired (%s). It is not served. Last verified %s.\nEvaluation query: %s\n", spec.Reason, stamp, spec.Query)
	if spec.SupersededBy != "" {
		fmt.Fprintf(&b, "Superseded by %s.\n", spec.SupersededBy)
	}
	return b.String(), nil
}

func tombstoneSkill(original string, spec RetireSpec) (string, error) {
	name := frontScalar(original, "name")
	if name == "" {
		name = path.Base(path.Dir(spec.Path))
	}
	if name == "" || name == "." || name == "/" {
		return "", errors.New("skill name")
	}
	stamp := spec.LastVerified.UTC().Format(time.RFC3339)
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %s\nmetadata:\n  x-akf-status: retired\n  x-akf-retire-reason: %s\n  x-akf-last-verified: %s\n---\n\n",
		yamlQuote(name), yamlQuote("Retired skill ("+spec.Reason+"). Not served. A person reviews this change."), spec.Reason, yamlQuote(stamp))
	fmt.Fprintf(&b, "This skill is retired (%s). It is not served. Last verified %s.\nEvaluation query: %s\nScripts in this directory are untrusted bytes and are not run.\n", spec.Reason, stamp, spec.Query)
	return b.String(), nil
}

func frontScalar(doc, key string) string {
	fm, _, ok := splitFront(doc)
	if !ok {
		return ""
	}
	prefix := key + ":"
	for _, line := range strings.Split(fm, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		return unquoteYAML(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
	}
	return ""
}

// splitFront returns the frontmatter lines of doc and the byte offset in doc
// just past the closing "---", through the shared frontmatter reader, so a
// byte order mark or blank lines before the block are handled as everywhere
// else and offsets stay offsets into the stored bytes.
func splitFront(doc string) (fm string, end int, ok bool) {
	start, stop, _, ok := fmtext.Bounds(doc)
	if !ok {
		return "", 0, false
	}
	return doc[start:stop], stop + len("---"), true
}

func unquoteYAML(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return strings.ReplaceAll(v[1:len(v)-1], `\"`, `"`)
	}
	return v
}

func yamlQuote(v string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`) + `"`
}
