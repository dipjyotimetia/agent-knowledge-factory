package procedure

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"go.yaml.in/yaml/v3"
)

// Abstain codes of deterministic synthesis. They are stable and low
// cardinality. None carries source text.
const (
	AbstainNoEvidence     = "no-evidence"
	AbstainConflict       = "conflicting-sources"
	AbstainAlreadyCovered = "already-correct"
	AbstainNotDiscovered  = "not-discoverable"
	AbstainOverbroad      = "overbroad-match"
	AbstainSlugTaken      = "slug-collision"
	AbstainUpdateShape    = "update-not-minimal"
)

// DefaultReviewAfter is how long a mined skill is trusted before its review
// date.
const DefaultReviewAfter = 180 * 24 * time.Hour

// Synth builds a minimal skill proposal from a procedure view and
// authoritative sources. It is deterministic: the same input and clock give the
// same draft. It reads bytes and writes text. It never executes a script, never
// emits one and never grants a tool permission.
//
// Every numbered step is a verbatim sentence of an authoritative source that
// names the step's tool, with an exact byte span. A step with no such sentence
// stops the synthesis: running successfully is not a reason to claim a step is
// right. The few sections no source can state (access, expected output, abort
// conditions, safety) are fixed sentences listed for reviewer acknowledgement,
// so they are flagged and never described as verified.
type Synth struct {
	Policy      Policy
	Owner       string
	ReviewAfter time.Duration
	Clock       func() time.Time
	// NegativeQueries are tasks the skill must not be suggested for, in
	// addition to the titles of the other knowledge in the pinned release.
	NegativeQueries []string
}

var _ curator.ProcedureSynth = Synth{}

func (s Synth) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// SkillSlug is the stable name of the skill of a task and scope: the task kind
// plus the tail of the first cited knowledge entity.
func SkillSlug(task string, entities []string) string {
	if len(entities) > 0 {
		if tail := path.Base(strings.TrimRight(entities[0], "/")); tail != "" && tail != "." {
			return Slug(task + " " + tail)
		}
	}
	return Slug(task)
}

type stepSource struct {
	evidence curator.Evidence
	start    int
	end      int
	value    string
	quote    string
}

// Synthesize implements curator.ProcedureSynth.
func (s Synth) Synthesize(in curator.ProcedureInput) curator.ProcedureOutcome {
	v := in.View
	abstain := func(decision, code, detail string) curator.ProcedureOutcome {
		return curator.ProcedureOutcome{Decision: decision, Abstain: code, Detail: detail}
	}
	if v.Escalated || v.Counterexamples > 0 {
		return abstain(curator.DecisionEscalate, AbstainConflict, "unresolved counterexample")
	}
	if len(v.Steps) == 0 {
		return abstain(curator.DecisionInsufficient, AbstainNoEvidence, "no steps")
	}
	var authoritative []curator.Evidence
	for _, ev := range in.Evidence {
		if curator.Authoritative(ev) && len(policy.ScanSecrets("evidence", ev.Content)) == 0 {
			authoritative = append(authoritative, ev)
		}
	}
	slices.SortStableFunc(authoritative, func(a, b curator.Evidence) int { return cmp.Compare(a.ID, b.ID) })
	if len(authoritative) == 0 {
		return abstain(curator.DecisionInsufficient, AbstainNoEvidence, "no authoritative source")
	}
	sources := make([]stepSource, len(v.Steps))
	for i, st := range v.Steps {
		src, ok := s.findSupport(st, authoritative)
		if !ok {
			return abstain(curator.DecisionInsufficient, AbstainNoEvidence, fmt.Sprintf("step %d has no authoritative statement", i+1))
		}
		sources[i] = src
	}
	slug := SkillSlug(v.TaskKind, v.Entities)
	if slug == "" {
		return abstain(curator.DecisionInsufficient, AbstainNoEvidence, "no task slug")
	}
	existing := skillsInTree(in.Files)
	overlaps := FindOverlaps(v.TaskKind, stepShapes(v.Steps), existing)
	target := "skills/" + slug + "/SKILL.md"
	for _, o := range overlaps {
		if o.Strong {
			target = o.Path
			break
		}
	}
	var draft curator.Draft
	if body, exists := in.Files[target]; exists {
		d, outcome, ok := s.update(in, target, body, sources, v)
		if !ok {
			return outcome
		}
		draft = d
	} else {
		draft = s.create(in, slug, target, sources, v)
	}
	if out, ok := s.checkDiscoverable(in, draft, target, slug, v); !ok {
		return out
	}
	return curator.ProcedureOutcome{Draft: &draft}
}

func stepShapes(steps []curator.ProcedureStep) []ActionShape {
	out := make([]ActionShape, len(steps))
	for i, st := range steps {
		out[i] = ActionShape{Index: st.Index, Tool: st.Tool, Purpose: st.Purpose, ParamSchema: st.ParamSchema, After: st.After}
	}
	return out
}

// create builds a new skill.
func (s Synth) create(in curator.ProcedureInput, slug, target string, sources []stepSource, v curator.ProcedureView) curator.Draft {
	var steps []string
	seen := map[string]bool{}
	for _, src := range sources {
		if !seen[src.quote] {
			seen[src.quote] = true
			steps = append(steps, src.quote)
		}
	}
	first, last := sources[0].value, sources[len(sources)-1].value
	acks := map[string][]string{
		"first": {
			fmt.Sprintf("Confirm that you already hold the access that `%s` needs, and do not request wider access to run it.", first),
			fmt.Sprintf("Run only the steps listed here, starting with `%s`, and never use them to bypass an approval or to copy data out.", first),
		},
		"last": {
			fmt.Sprintf("After `%s` finishes, record its reported result and compare it with the check named in the cited source.", last),
			fmt.Sprintf("If `%s` or any earlier step reports an error or an unexpected result, stop and ask the owner before you continue.", last),
		},
	}
	owner := s.Owner
	if owner == "" {
		owner = "knowledge-reviewers"
	}
	review := s.now().Add(firstNonZero(s.ReviewAfter, DefaultReviewAfter)).Format("2006-01-02")
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\n", slug)
	fmt.Fprintf(&b, "description: \"Use when running the verified procedure for task kind %s, which lists the ordered steps that the cited sources state\"\n", v.TaskKind)
	fmt.Fprintf(&b, "tags: [%s, %s]\n", skills.ProcedureTag, v.TaskKind)
	fmt.Fprintf(&b, "owner: %s\nreview_by: %s\nsources:\n", owner, review)
	listed := map[string]bool{}
	for _, src := range sources {
		ref := src.evidence.Location + "?revision=" + src.evidence.Revision
		if !listed[ref] {
			listed[ref] = true
			fmt.Fprintf(&b, "  - resource: %s\n", ref)
		}
	}
	fmt.Fprintf(&b, "---\n\n# Procedure for %s\n\n", v.TaskKind)
	b.WriteString("## Prerequisites and access\n\n" + acks["first"][0] + "\n\n")
	b.WriteString("## Steps\n\n")
	for i, quote := range steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, quote)
	}
	b.WriteString("\n## Expected outputs and checks\n\n" + acks["last"][0] + "\n\n")
	b.WriteString("## Failure and abort conditions\n\n" + acks["last"][1] + "\n\n")
	b.WriteString("## Safety constraints\n\n" + acks["first"][1] + "\n")
	content := b.String()
	claims := s.claims(slug, sources)
	claims[0].Acknowledge = append(claims[0].Acknowledge, acks["first"]...)
	last0 := len(claims) - 1
	claims[last0].Acknowledge = append(claims[last0].Acknowledge, acks["last"]...)
	ids := claimIDs(claims)
	return curator.Draft{
		Decision: curator.DecisionCreateSkill, BaseSHA: in.BaseSHA, BaseTreeDigest: in.TreeHash,
		Operations: []curator.DraftOp{{Op: "create", Path: target, NewContent: content, ClaimIDs: ids}},
		Claims:     claims,
		Rationale:  rationale(v),
		Uncertainty: "The order of the steps comes from observed runs, not from a source. " +
			"Each step is quoted from an authoritative source.",
		EvaluationIntent: curator.EvaluationIntent{Queries: []string{strings.ReplaceAll(v.TaskKind, "-", " ")}},
		Risk:             "medium",
	}
}

// update adds only the steps an existing skill lacks. It changes one place in
// the file and never rewrites it.
func (s Synth) update(in curator.ProcedureInput, target, body string, sources []stepSource, v curator.ProcedureView) (curator.Draft, curator.ProcedureOutcome, bool) {
	norm := func(t string) string { return strings.Join(strings.Fields(t), " ") }
	have := norm(body)
	var missing []stepSource
	seen := map[string]bool{}
	for _, src := range sources {
		if !strings.Contains(have, norm(src.quote)) && !seen[src.quote] {
			seen[src.quote] = true
			missing = append(missing, src)
		}
	}
	if len(missing) == 0 {
		return curator.Draft{}, curator.ProcedureOutcome{Decision: curator.DecisionNoChange, Abstain: AbstainAlreadyCovered, Detail: "existing skill covers the steps"}, false
	}
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	anchor := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			anchor = lines[i]
			break
		}
	}
	if len(anchor) < 8 || strings.Count(body, anchor) != 1 {
		return curator.Draft{}, curator.ProcedureOutcome{Decision: curator.DecisionEscalate, Abstain: AbstainUpdateShape, Detail: "no unique place to add steps"}, false
	}
	var add strings.Builder
	add.WriteString(anchor + "\n\n## Additional verified steps\n\n")
	for i, src := range missing {
		fmt.Fprintf(&add, "%d. %s\n", i+1, src.quote)
	}
	slug := strings.TrimSuffix(strings.TrimPrefix(target, "skills/"), "/SKILL.md")
	claims := s.claims(slug, missing)
	return curator.Draft{
		Decision: curator.DecisionUpdate, BaseSHA: in.BaseSHA, BaseTreeDigest: in.TreeHash,
		Operations: []curator.DraftOp{{Op: "replace", Path: target, OldDigest: curator.DigestOf(body),
			Hunks: []curator.DraftHunk{{Old: anchor, New: strings.TrimRight(add.String(), "\n")}}, ClaimIDs: claimIDs(claims)}},
		Claims:    claims,
		Rationale: "An existing skill overlaps this procedure, so only its missing steps are added. " + rationale(v),
		Uncertainty: "The order of the added steps comes from observed runs, not from a source. " +
			"Each added step is quoted from an authoritative source.",
		EvaluationIntent: curator.EvaluationIntent{Queries: []string{strings.ReplaceAll(v.TaskKind, "-", " ")}},
		Risk:             "medium",
	}, curator.ProcedureOutcome{}, true
}

func rationale(v curator.ProcedureView) string {
	return fmt.Sprintf("Mined from %d distinct runs with independent checks and %d counterexample(s). Observed correlation only.", v.SupportRuns, v.Counterexamples)
}

func firstNonZero(a, b time.Duration) time.Duration {
	if a != 0 {
		return a
	}
	return b
}

func (s Synth) claims(slug string, sources []stepSource) []curator.DraftClaim {
	out := make([]curator.DraftClaim, len(sources))
	for i, src := range sources {
		out[i] = curator.DraftClaim{
			ID: fmt.Sprintf("c%d", i+1), Subject: "procedure " + slug, Predicate: fmt.Sprintf("step %d uses", i+1), Value: src.value, Scope: "workspace",
			EvidenceSpans: []curator.DraftSpan{{SnapshotID: src.evidence.ID, Digest: src.evidence.Digest, StartByte: src.start, EndByte: src.end, Quote: src.quote}},
		}
	}
	return out
}

func claimIDs(claims []curator.DraftClaim) []string {
	ids := make([]string, len(claims))
	for i, c := range claims {
		ids[i] = c.ID
	}
	return ids
}

// findSupport finds the first sentence of an authoritative source that names
// the step's tool as a whole token. Sources are tried in ID order and
// sentences in document order, so the choice is stable.
func (s Synth) findSupport(st curator.ProcedureStep, evidence []curator.Evidence) (stepSource, bool) {
	var res []*regexp.Regexp
	for _, name := range s.Policy.Names(st.Tool) {
		parts := strings.Split(name, "_")
		for i, p := range parts {
			parts[i] = regexp.QuoteMeta(p)
		}
		res = append(res, regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(`+strings.Join(parts, `[-_ .]?`)+`)(?:[^A-Za-z0-9]|$)`))
	}
	for _, ev := range evidence {
		for _, sent := range rawSentences(ev.Content) {
			for _, re := range res {
				m := re.FindStringSubmatch(sent.text)
				if m == nil {
					continue
				}
				if len(policy.ScanSecrets("quote", sent.text)) > 0 || policy.InstructionLike(sent.text) {
					continue
				}
				return stepSource{evidence: ev, start: sent.start, end: sent.end, value: m[1], quote: sent.text}, true
			}
		}
	}
	return stepSource{}, false
}

type rawSentence struct {
	start, end int
	text       string
}

var (
	markerRE = regexp.MustCompile(`^(?:[-*+]\s+|\d{1,3}[.)]\s+|>\s*)+`)
	skipLine = regexp.MustCompile("^(#{1,6}\\s|```|~~~|\\||---|<)")
)

// rawSentences lists the prose sentences of a source with their byte ranges.
// Headings, code fences, tables and markup lines are skipped, because their
// text is not a statement the skill can quote.
func rawSentences(content string) []rawSentence {
	var out []rawSentence
	offset := 0
	inFence := false
	for _, line := range strings.SplitAfter(content, "\n") {
		lineStart := offset
		offset += len(line)
		trimmed := strings.TrimRight(line, "\r\n")
		stripped := strings.TrimLeft(trimmed, " \t")
		if strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || stripped == "" || skipLine.MatchString(stripped) {
			continue
		}
		base := lineStart + (len(trimmed) - len(stripped))
		if loc := markerRE.FindStringIndex(stripped); loc != nil {
			base += loc[1]
			stripped = stripped[loc[1]:]
		}
		start, ticks := 0, false
		for i := 0; i < len(stripped); i++ {
			c := stripped[i]
			switch {
			case c == '`':
				ticks = !ticks
			case !ticks && (c == '.' || c == '!' || c == '?') && (i+1 == len(stripped) || stripped[i+1] == ' '):
				out = appendSentence(out, stripped, base, start, i+1)
				start = i + 1
			}
		}
		out = appendSentence(out, stripped, base, start, len(stripped))
	}
	return out
}

func appendSentence(out []rawSentence, text string, base, from, to int) []rawSentence {
	seg := text[from:to]
	lead := len(seg) - len(strings.TrimLeft(seg, " "))
	seg = strings.TrimSpace(seg)
	if len(seg) < 12 || len(seg) > 400 || !utf8.ValidString(seg) || strings.ContainsAny(seg, "\x00|") {
		return out
	}
	return append(out, rawSentence{start: base + from + lead, end: base + from + lead + len(seg), text: seg})
}

// skillsInTree lists the skills of the pinned tree for overlap matching.
func skillsInTree(files map[string]string) []SkillSummary {
	var out []SkillSummary
	paths := make([]string, 0, len(files))
	for p := range files {
		if strings.HasPrefix(p, "skills/") && strings.HasSuffix(p, "/SKILL.md") {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	prefix := curator.URIPrefix(files)
	for _, p := range paths {
		front, body := splitFront(files[p])
		sum := SkillSummary{URI: prefix + "/" + strings.TrimSuffix(p, "/SKILL.md"), Path: p, Body: body}
		sum.Name, _ = front["name"].(string)
		sum.Description, _ = front["description"].(string)
		if list, ok := front["tags"].([]any); ok {
			for _, t := range list {
				if str, ok := t.(string); ok {
					sum.Tags = append(sum.Tags, strings.ToLower(str))
				}
			}
		}
		out = append(out, sum)
	}
	return out
}

func splitFront(text string) (map[string]any, string) {
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return map[string]any{}, text
	}
	front, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return map[string]any{}, text
	}
	out := map[string]any{}
	if err := yaml.Unmarshal([]byte(front), &out); err != nil {
		return map[string]any{}, body
	}
	return out, body
}

// checkDiscoverable proves, before any pull request, that the proposed skill is
// found for its own task and is not the best match for the title of unrelated
// knowledge. It searches the pinned tree with the draft applied, using the same
// deterministic index the curator reads with.
func (s Synth) checkDiscoverable(in curator.ProcedureInput, draft curator.Draft, target, slug string, v curator.ProcedureView) (curator.ProcedureOutcome, bool) {
	files := make(map[string]string, len(in.Files)+1)
	for k, val := range in.Files {
		files[k] = val
	}
	op := draft.Operations[0]
	switch op.Op {
	case "create":
		files[target] = op.NewContent
	case "replace":
		files[target] = strings.Replace(files[target], op.Hunks[0].Old, op.Hunks[0].New, 1)
	}
	idx := curator.NewKnowledgeIndex(curator.BaseView{Files: files})
	uri := curator.URIForPath(files, target)
	found := false
	for _, hit := range idx.Search(strings.ReplaceAll(v.TaskKind, "-", " "), "skill", 3) {
		if hit.URI == uri {
			found = true
		}
	}
	if !found {
		return curator.ProcedureOutcome{Decision: curator.DecisionInsufficient, Abstain: AbstainNotDiscovered, Detail: "task query does not retrieve the skill"}, false
	}
	var negatives []string
	negatives = append(negatives, s.NegativeQueries...)
	for p, body := range in.Files {
		if p == target || !strings.HasSuffix(p, ".md") {
			continue
		}
		front, _ := splitFront(body)
		if title, ok := front["title"].(string); ok && title != "" {
			negatives = append(negatives, title)
		}
	}
	slices.Sort(negatives)
	if len(negatives) > 12 {
		negatives = negatives[:12]
	}
	for _, q := range negatives {
		hits := idx.Search(q, "", 1)
		if len(hits) > 0 && hits[0].URI == uri {
			return curator.ProcedureOutcome{Decision: curator.DecisionEscalate, Abstain: AbstainOverbroad, Detail: "skill is the top match for unrelated knowledge"}, false
		}
	}
	return curator.ProcedureOutcome{}, true
}
