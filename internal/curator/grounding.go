package curator

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Violation is a stable, content-free validation failure. Detail never carries
// source text, a quote or model output.
type Violation struct {
	Code   string
	Detail string
}

func (v *Violation) Error() string {
	if v.Detail == "" {
		return "curator validation: " + v.Code
	}
	return "curator validation: " + v.Code + " (" + v.Detail + ")"
}

func violate(code, format string, args ...any) *Violation {
	return &Violation{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Violation codes that end the investigation instead of inviting a revision.
const (
	CodeSecret          = "secret-in-output"
	CodeInjection       = "suspicious-content"
	CodeScript          = "script-content"
	CodePathDenied      = "path-denied"
	CodeStaleBase       = "stale-base"
	CodeSecondaryOnly   = "secondary-only"
	CodeConflict        = "conflicting-claims"
	CodeScopeViolation  = "scope-violation"
	CodePII             = "pii-in-output"
	CodeSpanDigest      = "span-digest-mismatch"
	CodeSpanUnverified  = "span-unverifiable-digest"
	CodeSpanRange       = "span-range"
	CodeSpanQuote       = "span-quote-mismatch"
	CodeSpanAmbiguous   = "span-ambiguous"
	CodeSpanUnresolved  = "span-unresolved"
	CodeUnsupported     = "unsupported-sentence"
	CodeValueNotInQuote = "claim-value-not-in-quote"
)

// Fatal reports whether the model gets no second try.
func (v *Violation) Fatal() bool {
	switch v.Code {
	case CodeSecret, CodeInjection, CodeScript, CodePathDenied, CodeStaleBase, CodeSecondaryOnly, CodeConflict, CodePII:
		return true
	}
	return false
}

// Limits bound a proposal. They are hard-coded ceilings, not configuration.
type Limits struct {
	MaxEdits         int
	MaxClaims        int
	MaxSpansPerClaim int
	MaxQuoteBytes    int
	MaxFileBytes     int
	MaxTotalBytes    int
	MaxSentenceBytes int
	MaxAck           int
	MinHunkBytes     int
}

// DefaultLimits returns the ceilings used by every proposal path.
func DefaultLimits() Limits {
	return Limits{MaxEdits: 8, MaxClaims: 8, MaxSpansPerClaim: 4, MaxQuoteBytes: 2048, MaxFileBytes: 16 << 10,
		MaxTotalBytes: 32 << 10, MaxSentenceBytes: 1000, MaxAck: 5, MinHunkBytes: 8}
}

// PathPolicy decides which knowledge paths a proposal may touch. With no
// allowed prefix, any visible markdown path in the tree is allowed.
type PathPolicy struct {
	AllowedPrefixes []string
}

var pathRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// CheckPath rejects traversal, absolute and hidden paths, non-markdown files
// and script directories. Skill scripts are indexed as bytes elsewhere. The
// curator never writes one.
func (p PathPolicy) CheckPath(rel string) *Violation {
	if !pathRE.MatchString(rel) || strings.Contains(rel, "//") || path.Clean(rel) != rel {
		return violate(CodePathDenied, "path is not a clean relative path")
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == ".." || strings.HasPrefix(seg, ".") {
			return violate(CodePathDenied, "path has a hidden or relative segment")
		}
		if strings.EqualFold(seg, "scripts") {
			return violate(CodePathDenied, "script directories are not editable")
		}
	}
	if !strings.HasSuffix(rel, ".md") {
		return violate(CodePathDenied, "only markdown paths are editable")
	}
	if len(p.AllowedPrefixes) > 0 {
		for _, prefix := range p.AllowedPrefixes {
			if underPrefix(rel, prefix) {
				return nil
			}
		}
		return violate(CodePathDenied, "path is outside the allowed prefixes")
	}
	return nil
}

// underPrefix matches on a path-segment boundary, so the prefix "runbooks"
// (or "runbooks/") admits "runbooks/x.md" but not "runbooks-private/x.md".
// A prefix that names a file admits only that file.
func underPrefix(rel, prefix string) bool {
	dir := strings.TrimSuffix(prefix, "/")
	if dir == "" {
		return false
	}
	return rel == dir || strings.HasPrefix(rel, dir+"/")
}

// GroundEnv is everything the validator may consult. It holds no provider.
type GroundEnv struct {
	Files    map[string]string
	Evidence []Evidence
	Paths    PathPolicy
	Limits   Limits
	// StrictDigest requires every cited digest to be the SHA-256 of the
	// snapshot bytes. spans-v1 proposals always use it.
	StrictDigest bool
	// DataAccess configures the structured data-access contract check (data-access contracts).
	// Nil means the default policy and no registry: structure, content and
	// evidence grounding are still enforced. The publication gate supplies the
	// source registry.
	DataAccess *DataAccessGate
}

type evidenceLookup struct {
	byID   map[string]Evidence
	bySnap map[string]string
}

func newLookup(evidence []Evidence, snapshots map[string]string) evidenceLookup {
	l := evidenceLookup{byID: map[string]Evidence{}, bySnap: snapshots}
	for _, ev := range evidence {
		l.byID[ev.ID] = ev
	}
	return l
}

func (l evidenceLookup) resolve(span EvidenceSpan) (Evidence, bool) {
	if span.EvidenceID != "" {
		ev, ok := l.byID[span.EvidenceID]
		return ev, ok
	}
	if ev, ok := l.byID[span.SnapshotID]; ok {
		return ev, true
	}
	if id, ok := l.bySnap[span.SnapshotID]; ok {
		ev, ok := l.byID[id]
		return ev, ok
	}
	return Evidence{}, false
}

var scopeRE = regexp.MustCompile(`^workspace(/[a-z0-9][a-z0-9._-]{0,63}){0,3}$`)

var sha256DigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// VerifySpan checks one span against its snapshot and returns the quoted
// bytes. It never trusts the span's own claims about the content.
func VerifySpan(span EvidenceSpan, ev Evidence, strict bool, limits Limits) (string, *Violation) {
	if span.Digest == "" || span.Digest != ev.Digest {
		return "", violate(CodeSpanDigest, "span digest does not match the snapshot")
	}
	if sha256DigestRE.MatchString(ev.Digest) {
		if DigestOf(ev.Content) != ev.Digest {
			return "", violate(CodeSpanDigest, "snapshot content does not match its digest")
		}
	} else if strict {
		return "", violate(CodeSpanUnverified, "snapshot digest is not a content hash")
	}
	if span.StartByte < 0 || span.EndByte <= span.StartByte || span.EndByte > len(ev.Content) {
		return "", violate(CodeSpanRange, "byte range is outside the snapshot")
	}
	if span.EndByte-span.StartByte > limits.MaxQuoteBytes {
		return "", violate(CodeSpanRange, "span is longer than %d bytes", limits.MaxQuoteBytes)
	}
	if !utf8.RuneStart(ev.Content[span.StartByte]) || (span.EndByte < len(ev.Content) && !utf8.RuneStart(ev.Content[span.EndByte])) {
		return "", violate(CodeSpanRange, "byte range splits a character")
	}
	quote := ev.Content[span.StartByte:span.EndByte]
	if span.QuoteSHA256 == "" || Sha256Hex([]byte(quote)) != span.QuoteSHA256 {
		return "", violate(CodeSpanQuote, "quote hash does not match the snapshot bytes")
	}
	if span.StartLine > 0 && span.StartLine != 1+strings.Count(ev.Content[:span.StartByte], "\n") {
		return "", violate(CodeSpanRange, "line range does not match the byte range")
	}
	return quote, nil
}

// fillLines sets the line numbers from the byte range.
func fillLines(span EvidenceSpan, content string) EvidenceSpan {
	span.StartLine = 1 + strings.Count(content[:span.StartByte], "\n")
	span.EndLine = span.StartLine + strings.Count(content[span.StartByte:span.EndByte], "\n")
	return span
}

// GroundEdits validates edits and claims as one unit. It is the single
// grounding check used for model proposals, for persisted proposals during
// publication and by every later proposal kind. A nil result means every
// substantive added sentence is tied to a verified authoritative quote, a
// proven token swap or an explicit reviewer acknowledgement.
func GroundEdits(env GroundEnv, edits []Edit, claims []Claim) *Violation {
	lim := env.Limits
	if lim.MaxEdits == 0 {
		lim = DefaultLimits()
	}
	if len(edits) == 0 || len(edits) > lim.MaxEdits {
		return violate(CodeUnsupported, "edit count must be between 1 and %d", lim.MaxEdits)
	}
	if len(claims) == 0 || len(claims) > lim.MaxClaims {
		return violate("no-claims", "claim count must be between 1 and %d", lim.MaxClaims)
	}
	lookup := newLookup(env.Evidence, nil)
	quotes, whole, v := verifyClaims(claims, lookup, env.StrictDigest, lim)
	if v != nil {
		return v
	}
	if v := checkConflicts(claims); v != nil {
		return v
	}
	if v := checkEdits(env, lim, edits); v != nil {
		return v
	}
	referenced := map[string]bool{}
	ackUsed := map[string]bool{}
	ackTotal := 0
	for _, c := range claims {
		ackTotal += len(c.Ack)
	}
	if ackTotal > lim.MaxAck {
		return violate("ack-invalid", "more than %d sentences need acknowledgement", lim.MaxAck)
	}
	byEdit := make([][]string, len(edits))
	for i, edit := range edits {
		if len(edit.ClaimIDs) == 0 {
			return violate("claim-unmapped", "edit %d cites no claim", i)
		}
		var mine []Claim
		for _, id := range edit.ClaimIDs {
			c, ok := claimByID(claims, id)
			if !ok {
				return violate("claim-unmapped", "edit %d cites an unknown claim", i)
			}
			referenced[id] = true
			mine = append(mine, c)
		}
		if v := supportEdit(edit, env.Files[edit.Path], mine, quotes, whole, ackUsed, lim); v != nil {
			return v
		}
		for _, c := range mine {
			byEdit[i] = append(byEdit[i], quotes[c.ID]...)
		}
	}
	if v := checkDataAccess(env, edits, byEdit); v != nil {
		return v
	}
	for _, c := range claims {
		if !referenced[c.ID] {
			return violate("claim-unmapped", "claim %s changes nothing", c.ID)
		}
		for _, a := range c.Ack {
			if !ackUsed[c.ID+"\x00"+normSpace(a)] {
				return violate("ack-invalid", "acknowledged sentence is not in the diff")
			}
		}
	}
	return nil
}

func claimByID(claims []Claim, id string) (Claim, bool) {
	for _, c := range claims {
		if c.ID == id {
			return c, true
		}
	}
	return Claim{}, false
}

// verifyClaims checks the structure of each claim and every span. It returns
// the verified quotes keyed by claim id, and the whole source sentences each
// claim's quotes contain (see wholeSentences).
func verifyClaims(claims []Claim, lookup evidenceLookup, strict bool, lim Limits) (map[string][]string, map[string][]string, *Violation) {
	quotes := map[string][]string{}
	whole := map[string][]string{}
	seen := map[string]bool{}
	secondaryOnly := false
	for _, c := range claims {
		if c.ID == "" || seen[c.ID] {
			return nil, nil, violate("claim-id", "claim ids must be unique and non-empty")
		}
		seen[c.ID] = true
		for _, field := range []string{c.Subject, c.Predicate, c.Value} {
			if strings.TrimSpace(field) == "" || len(field) > 300 {
				return nil, nil, violate("claim-shape", "claim %s needs a bounded subject, predicate and value", c.ID)
			}
		}
		if !scopeRE.MatchString(c.Scope) {
			return nil, nil, violate("scope-mismatch", "claim %s has an invalid scope", c.ID)
		}
		if len(c.Spans) == 0 || len(c.Spans) > lim.MaxSpansPerClaim {
			return nil, nil, violate(CodeSpanUnresolved, "claim %s needs between 1 and %d spans", c.ID, lim.MaxSpansPerClaim)
		}
		authoritative, valueFound := false, false
		for _, span := range c.Spans {
			ev, ok := lookup.resolve(span)
			if !ok {
				return nil, nil, violate(CodeSpanUnresolved, "claim %s cites an unknown or out-of-scope source", c.ID)
			}
			if !Authoritative(ev) {
				// Secondary evidence can corroborate but never authorise.
				continue
			}
			quote, v := VerifySpan(span, ev, strict, lim)
			if v != nil {
				return nil, nil, v
			}
			authoritative = true
			if strings.Contains(normSpace(quote), normSpace(c.Value)) {
				valueFound = true
			}
			quotes[c.ID] = append(quotes[c.ID], quote)
			whole[c.ID] = append(whole[c.ID], wholeSentences(ev.Content, span.StartByte, span.EndByte)...)
		}
		if !authoritative {
			secondaryOnly = true
			continue
		}
		if !valueFound {
			return nil, nil, violate(CodeValueNotInQuote, "claim %s value is not inside an authoritative quote", c.ID)
		}
	}
	if secondaryOnly {
		return nil, nil, violate(CodeSecondaryOnly, "a claim has no authoritative span")
	}
	return quotes, whole, nil
}

// wholeSentences returns the sentences of content[start:end] that are whole
// sentences of the source, not fragments of one. A sentence counts only when
// the span covers it from its first to its last byte, so a span that starts
// or ends inside a sentence contributes nothing for that sentence. Without
// this, a span over "deduplicate by `x` alone" would authorise that text as a
// statement even though the source says "must never deduplicate by `x`
// alone". Sentences are read over the paragraph (see logicalSentences), so a
// hard-wrapped source line is not a sentence start.
func wholeSentences(content string, start, end int) []string {
	var out []string
	for _, r := range logicalSentences(content) {
		if r.start >= start && r.end <= end {
			out = append(out, strings.TrimRight(r.text, "."))
		}
	}
	return out
}

// sentRange is one normalised sentence and its byte range in the text.
type sentRange struct {
	text       string
	start, end int
}

type lineSeg struct {
	text string
	off  int
}

// logicalSentences splits text into sentences as splitSentences does, but
// over paragraphs: a line that does not begin a list item, heading, fence,
// table row, rule or blank-line separated block continues the sentence of
// the line before it (a soft line break). Lines of a leading frontmatter
// block and of a fenced code block each stand alone. Each sentence carries
// its byte range in text.
func logicalSentences(text string) []sentRange {
	frontEnd := -1
	if _, end, ok := splitFront(text); ok {
		frontEnd = end
	}
	var out []sentRange
	var cur []lineSeg
	flush := func() {
		out = append(out, splitLogical(cur)...)
		cur = nil
	}
	inFence, open, quote := false, false, false
	off := 0
	for raw := range strings.SplitAfterSeq(text, "\n") {
		lineOff := off
		off += len(raw)
		line := strings.TrimRight(raw, "\r\n")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			open = false
			continue
		}
		pos := lineOff + strings.Index(line, trimmed)
		fence := isFenceStart(trimmed)
		if inFence || fence || lineOff < frontEnd {
			if fence {
				inFence = !inFence
			}
			flush()
			cur = []lineSeg{{trimmed, pos}}
			flush()
			open = false
			continue
		}
		marker := listMarkerRE.FindString(trimmed)
		body := strings.TrimLeft(trimmed[len(marker):], " \t")
		bodyPos := pos + len(trimmed) - len(body)
		quoteOnly := marker != "" && strings.Trim(marker, "> \t") == ""
		if open && body != "" && (marker == "" || (quoteOnly && quote)) && !blockStart(body) {
			cur = append(cur, lineSeg{body, bodyPos})
			continue
		}
		flush()
		if body == "" {
			open = false
			continue
		}
		cur = []lineSeg{{body, bodyPos}}
		quote = quoteOnly
		open = !blockStart(body)
		if !open {
			flush()
		}
	}
	flush()
	return out
}

// blockStart reports a line that is a statement of its own: a heading, a
// fence, a table row or rule, or a thematic break.
func blockStart(s string) bool {
	return headingRE.MatchString(s) || isFenceStart(s) || tableRuleRE.MatchString(s) || s == "---" || strings.HasPrefix(s, "|")
}

func isFenceStart(s string) bool {
	return strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~")
}

// splitLogical splits one logical line, given as trimmed physical pieces with
// their offsets, the way splitSentences splits a line.
func splitLogical(segs []lineSeg) []sentRange {
	if len(segs) == 0 {
		return nil
	}
	var b strings.Builder
	var pos []int
	for i, s := range segs {
		if i > 0 {
			b.WriteByte(' ')
			pos = append(pos, -1)
		}
		b.WriteString(s.text)
		for j := range len(s.text) {
			pos = append(pos, s.off+j)
		}
	}
	joined := b.String()
	emit := func(out []sentRange, a, z int) []sentRange {
		for a < z && (joined[a] == ' ' || joined[a] == '\t') {
			a++
		}
		for z > a && (joined[z-1] == ' ' || joined[z-1] == '\t') {
			z--
		}
		if a >= z {
			return out
		}
		return append(out, sentRange{text: normSpace(joined[a:z]), start: pos[a], end: pos[z-1] + 1})
	}
	// The same whole-line statements as splitSentences.
	if len(segs) == 1 && (headingRE.MatchString(joined) || strings.HasPrefix(joined, "```") || tableRuleRE.MatchString(joined) || joined == "---") {
		return emit(nil, 0, len(joined))
	}
	var out []sentRange
	start, ticks := 0, false
	for i := range len(joined) {
		switch c := joined[i]; {
		case c == '`':
			ticks = !ticks
		case !ticks && (c == '.' || c == '!' || c == '?') && (i+1 == len(joined) || joined[i+1] == ' '):
			out = emit(out, start, i+1)
			start = i + 1
		}
	}
	return emit(out, start, len(joined))
}

// evidenceSentences returns every whole sentence of content, without its
// trailing full stop.
func evidenceSentences(content string) map[string]bool {
	out := map[string]bool{}
	for _, r := range logicalSentences(content) {
		out[strings.TrimRight(r.text, ".")] = true
	}
	return out
}

// checkConflicts finds two claims about the same subject, predicate and scope
// with different values. That is a disagreement between sources, not an edit.
func checkConflicts(claims []Claim) *Violation {
	type key struct{ subject, predicate, scope string }
	values := map[key]string{}
	for _, c := range claims {
		k := key{strings.ToLower(normSpace(c.Subject)), strings.ToLower(normSpace(c.Predicate)), c.Scope}
		value := normSpace(c.Value)
		if prior, ok := values[k]; ok && prior != value {
			return violate(CodeConflict, "claims disagree about one subject")
		}
		values[k] = value
	}
	return nil
}

func checkEdits(env GroundEnv, lim Limits, edits []Edit) *Violation {
	total := 0
	creates := map[string]bool{}
	hunks := map[string][][2]int{}
	for _, edit := range edits {
		if v := env.Paths.CheckPath(edit.Path); v != nil {
			return v
		}
		if strings.ContainsRune(edit.New, 0) || strings.ContainsRune(edit.Old, 0) || !utf8.ValidString(edit.New) {
			return violate(CodePathDenied, "content is not UTF-8 text")
		}
		total += len(edit.New)
		if len(edit.New) > lim.MaxFileBytes || total > lim.MaxTotalBytes {
			return violate("size-limit", "proposal is larger than the allowed size")
		}
		body, exists := env.Files[edit.Path]
		switch {
		case edit.Old == "" && !exists:
			if creates[edit.Path] {
				return violate("duplicate-op", "a file is created twice")
			}
			creates[edit.Path] = true
			if strings.TrimSpace(edit.New) == "" {
				return violate("empty-edit", "new file is empty")
			}
		case edit.Old == "" && exists:
			return violate("path-exists", "file already exists, use a replace hunk")
		case !exists:
			return violate("path-missing", "replace targets a file that is not in the pinned tree")
		default:
			if creates[edit.Path] {
				return violate("conflicting-edit", "file is both created and replaced")
			}
			if edit.Old == edit.New {
				return violate("empty-edit", "edit does not change the file")
			}
			if strings.Count(body, edit.Old) != 1 {
				return violate("hunk-no-match", "hunk must match exactly one place in the pinned file")
			}
			start := strings.Index(body, edit.Old)
			span := [2]int{start, start + len(edit.Old)}
			for _, other := range hunks[edit.Path] {
				if span[0] < other[1] && other[0] < span[1] {
					return violate("conflicting-edit", "hunks overlap")
				}
			}
			hunks[edit.Path] = append(hunks[edit.Path], span)
			if len(edit.New) < lim.MinHunkBytes || strings.Count(strings.Replace(body, edit.Old, edit.New, 1), edit.New) != 1 {
				return violate("hunk-ambiguous", "replacement text must be unique in the resulting file")
			}
		}
	}
	return nil
}

var (
	listMarkerRE    = regexp.MustCompile(`^(?:[-*+]\s+|\d{1,3}[.)]\s+|>\s*)+`)
	headingRE       = regexp.MustCompile(`^#{1,6}\s+\S`)
	frontKeyRE      = regexp.MustCompile(`^([a-z][a-z0-9_-]*):(?:\s|$)`)
	generatedLineRE = regexp.MustCompile(`^generated: \{by: '[a-z:-]+', at: "[0-9TZ:+-]+"\}$`)
	tableRuleRE     = regexp.MustCompile(`^\|?[\s:|-]+\|?$`)
	emailRE         = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

// structural keys carry no normative statement. title, name and description
// are bounded and still pass the unsafe-content scan. status, verified,
// generated and stale_after are not here: they assert freshness or lifecycle
// state, so the curator may write them only when a cited quote carries them.
// The exceptions are the two exact lines the data-access page renderer
// writes: `status: stable` and its generated stamp.
// A key-shaped line is exempt only inside the file's YAML frontmatter.
var structuralKeys = map[string]bool{
	"type": true, "title": true, "name": true, "description": true, "tags": true,
	"okf_version": true, "license": true, "resource": true, "sources": true,
	"id": true, "author": true, "last_modified": true,
	// owner and review_by are the accountable person and the review date of a
	// mined skill (procedure mining). Like the keys above they hold bounded metadata.
	"owner": true, "review_by": true,
}

// unsafeText reports secrets, instruction injection, shebangs and email
// addresses that no cited quote contains. It is defence in depth. The
// validators above are what authorise an edit.
func unsafeText(text string, quotes []string) *Violation {
	if len(policy.ScanSecrets("proposal", text)) > 0 {
		return violate(CodeSecret, "proposal text matches a secret pattern")
	}
	if policy.InstructionLike(text) {
		return violate(CodeInjection, "proposal text contains instruction-like content")
	}
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#!") {
			return violate(CodeScript, "proposal text starts an executable script")
		}
	}
	for _, email := range emailRE.FindAllString(text, -1) {
		found := false
		for _, q := range quotes {
			if strings.Contains(q, email) {
				found = true
				break
			}
		}
		if !found {
			return violate(CodePII, "proposal text contains an address that no cited source contains")
		}
	}
	return nil
}

// splitSentences returns the normalised statements of a text. Lines come
// first. Inside a line a sentence ends at ., ! or ? followed by a space, and
// never inside backticks.
func splitSentences(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		stripped := strings.TrimSpace(listMarkerRE.ReplaceAllString(line, ""))
		if stripped == "" {
			continue
		}
		if headingRE.MatchString(stripped) || strings.HasPrefix(stripped, "```") || tableRuleRE.MatchString(stripped) || stripped == "---" {
			out = append(out, normSpace(stripped))
			continue
		}
		start, ticks := 0, false
		for i := range len(stripped) {
			switch c := stripped[i]; {
			case c == '`':
				ticks = !ticks
			case !ticks && (c == '.' || c == '!' || c == '?') && (i+1 == len(stripped) || stripped[i+1] == ' '):
				if s := normSpace(stripped[start : i+1]); s != "" {
					out = append(out, s)
				}
				start = i + 1
			}
		}
		if rest := normSpace(stripped[start:]); rest != "" {
			out = append(out, rest)
		}
	}
	return out
}

// fenceLineRE is a bare code fence with at most a short language tag. Text
// after a fence marker is not structural and must be grounded like prose.
var fenceLineRE = regexp.MustCompile("^(?:```|~~~)[A-Za-z0-9_+-]{0,20}$")

// isStructural reports a line that carries no statement. A heading is
// structural only when it is a short label (see labelHeading); any other
// heading can assert something, so supportEdit requires it to be grounded or
// already present in the base file.
func isStructural(s string, front map[string]bool) bool {
	if s == "---" || fenceLineRE.MatchString(s) || tableRuleRE.MatchString(s) {
		return true
	}
	if headingRE.MatchString(s) {
		return labelHeading(s)
	}
	if m := frontKeyRE.FindStringSubmatch(s); m != nil && front[s] && (structuralKeys[m[1]] || generatedLineRE.MatchString(s) || s == "status: stable") {
		return len(s) <= 400
	}
	return false
}

// frontSentences returns the sentences of a hunk that lies wholly inside the
// frontmatter block of the file it is applied to, at offset start. Only the
// part of the hunk inside the block counts, so key-shaped lines in the body
// are prose.
func frontSentences(doc, hunk string, start int) map[string]bool {
	out := map[string]bool{}
	_, end, ok := splitFront(doc)
	if !ok || start < 0 || start >= end {
		return out
	}
	if start+len(hunk) > end {
		hunk = hunk[:end-start]
	}
	for _, s := range splitSentences(hunk) {
		out[s] = true
	}
	return out
}

// normativeWords make a heading a statement rather than a label: a modal, a
// negation, a quantifier or an instruction about what is allowed.
var normativeWords = map[string]bool{
	"must": true, "should": true, "shall": true, "always": true, "may": true, "might": true, "can": true,
	"can't": true, "need": true, "needs": true, "required": true, "require": true, "requires": true, "ok": true,
	"okay": true, "safe": true, "unsafe": true, "allowed": true, "allow": true, "permitted": true, "forbidden": true,
	"do": true, "avoid": true, "skip": true, "disable": true, "retry": true, "bypass": true, "ignore": true,
	"freely": true, "only": true, "any": true, "every": true, "all": true, "instead": true, "deprecated": true,
}

// labelHeading reports a heading that only names a section: at most six
// short words, no backtick token, no negation and no normative word, such
// as "## Steps" or "# Payout dedupe". A heading that could carry a rule
// ("## Payouts may be retried by payment_id alone") is not a label.
func labelHeading(s string) bool {
	text := strings.TrimSpace(strings.TrimLeft(s, "#"))
	words := strings.Fields(strings.ToLower(text))
	if len(text) > 64 || len(words) == 0 || len(words) > 6 || strings.ContainsAny(text, "`.!?:;") || len(negationSet(text)) > 0 {
		return false
	}
	for _, w := range words {
		if normativeWords[strings.Trim(w, ",()\"'")] {
			return false
		}
	}
	return true
}

func multisetDiff(a, b []string) []string {
	have := map[string]int{}
	for _, s := range b {
		have[s]++
	}
	var out []string
	for _, s := range a {
		if have[s] > 0 {
			have[s]--
			continue
		}
		out = append(out, s)
	}
	return out
}

var negations = map[string]bool{
	"not": true, "never": true, "no": true, "cannot": true, "without": true, "don't": true, "doesn't": true,
	"shouldn't": true, "won't": true, "isn't": true, "aren't": true, "dont": true, "doesnt": true,
}

func negationSet(s string) map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsSeq(strings.ToLower(tokenRE.ReplaceAllString(s, " "))) {
		w = strings.Trim(w, ".,;:!?()\"'")
		if negations[w] {
			out[w] = true
		}
	}
	return out
}

func tokenSkeleton(s string) string {
	return normSpace(tokenRE.ReplaceAllString(s, " § "))
}

// supportEdit demands a reason for every sentence an edit adds and for every
// sentence it removes. An added sentence is supported when it is structural, is
// a whole sentence of a verified authoritative quote, is a token swap of the
// sentence it replaces, or is explicitly listed for reviewer acknowledgement
// against a claim whose value it contains. A removed non-structural sentence is
// supported only when a proven token swap rewrites it or a supported added
// sentence keeps all of its text: a claim about something else does not
// authorise deleting a statement.
func supportEdit(edit Edit, base string, claims []Claim, quotes, whole map[string][]string, ackUsed map[string]bool, lim Limits) *Violation {
	var allQuotes, wholeQuoted []string
	for _, c := range claims {
		allQuotes = append(allQuotes, quotes[c.ID]...)
		wholeQuoted = append(wholeQuoted, whole[c.ID]...)
	}
	if v := unsafeText(edit.New, allQuotes); v != nil {
		return v
	}
	// The data_access block of a whole data-access page is not prose. It is
	// parsed, validated and grounded field by field by checkDataAccess, so it
	// is not read as sentences here. Nothing outside the frontmatter block is
	// exempted, and a body line shaped like the block is still reviewed.
	// Only a hunk that begins at offset 0 of the resulting file (a new file,
	// or a replace hunk at the very start) can hold that file's frontmatter.
	// A block-shaped prefix of any other hunk is body text, which
	// checkDataAccess never parses, so it stays prose here.
	newText, oldText := edit.New, edit.Old
	if edit.Old == "" || strings.Index(base, edit.Old) == 0 {
		newText = dataaccess.StripBlock(edit.New, dataaccess.FrontmatterKey)
		oldText = dataaccess.StripBlock(edit.Old, dataaccess.FrontmatterKey)
	}
	added := multisetDiff(splitSentences(newText), splitSentences(oldText))
	removed := multisetDiff(splitSentences(oldText), splitSentences(newText))
	replaced := make([]bool, len(removed))
	var kept []string
	newFront, oldFront := frontSentences(edit.New, edit.New, 0), map[string]bool{}
	if edit.Old != "" {
		start := strings.Index(base, edit.Old)
		newFront = frontSentences(strings.Replace(base, edit.Old, edit.New, 1), edit.New, start)
		oldFront = frontSentences(base, edit.Old, start)
	}
	var baseHeadings map[string]bool
	for _, sentence := range added {
		if len(sentence) > lim.MaxSentenceBytes {
			return violate(CodeUnsupported, "a sentence is longer than %d bytes", lim.MaxSentenceBytes)
		}
		if isStructural(sentence, newFront) {
			continue
		}
		if headingRE.MatchString(sentence) {
			// A heading the base file already has is not new text, and a
			// level-one heading that repeats the resulting file's frontmatter
			// title (as dataaccess.Render writes) says nothing the bounded
			// title key does not.
			if baseHeadings == nil {
				baseHeadings = map[string]bool{}
				for _, s := range splitSentences(base) {
					if headingRE.MatchString(s) {
						baseHeadings[s] = true
					}
				}
				result := edit.New
				if edit.Old != "" {
					result = strings.Replace(base, edit.Old, edit.New, 1)
				}
				if title := normSpace(frontScalar(result, "title")); title != "" {
					baseHeadings["# "+title] = true
				}
			}
			if baseHeadings[sentence] {
				continue
			}
		}
		if i := tokenSwap(sentence, removed, replaced, claims, allQuotes); i >= 0 {
			replaced[i] = true
			continue
		}
		if quoted(sentence, wholeQuoted) || acknowledged(sentence, claims, ackUsed) {
			kept = append(kept, sentence)
			continue
		}
		return violate(CodeUnsupported, "a new sentence is not tied to a cited quote")
	}
	for i, sentence := range removed {
		// Removing a heading drops no statement of its own, as before.
		if !replaced[i] && !isStructural(sentence, oldFront) && !headingRE.MatchString(sentence) && !extended(sentence, kept) {
			return violate(CodeUnsupported, "a removed sentence has no grounded replacement")
		}
	}
	// The generated stamp anchors which verifications are current. An
	// ungrounded rewrite may move it forward, never back.
	for _, gone := range removed {
		if !generatedLineRE.MatchString(gone) {
			continue
		}
		for _, add := range added {
			if generatedLineRE.MatchString(add) && generatedAt(add) < generatedAt(gone) {
				return violate(CodeUnsupported, "the generated stamp moves backwards")
			}
		}
	}
	return nil
}

func generatedAt(line string) string {
	_, at, _ := strings.Cut(line, `at: "`)
	return strings.TrimSuffix(at, `"}`)
}

// extended reports whether a supported added sentence keeps every word of a
// removed one, so the edit extends the statement instead of dropping it.
func extended(removed string, kept []string) bool {
	trimmed := strings.TrimRight(removed, ".")
	if trimmed == "" {
		return false
	}
	for _, s := range kept {
		if strings.Contains(s, trimmed) {
			return true
		}
	}
	return false
}

// quoted reports whether sentence is, after normalisation, a whole sentence of
// a cited quote. A fragment of a quoted sentence is not accepted: dropping the
// words around it can drop a "never" or a "not".
func quoted(sentence string, wholeQuoted []string) bool {
	trimmed := strings.TrimRight(sentence, ".")
	if len(trimmed) < 12 {
		return false
	}
	return slices.Contains(wholeQuoted, trimmed)
}

// tokenSwap accepts a sentence that differs from a removed sentence only in
// backtick tokens, where every new token is the value of a claim and lies
// inside a verified quote, and where the sentence and that quote agree on
// negation. A swap that introduces or drops "not" relative to the authority
// is a different statement and needs a reviewer.
//
// It returns the index of the removed sentence the swap replaces, or -1. A
// removed sentence another swap already replaced is not used again.
func tokenSwap(sentence string, removed []string, replaced []bool, claims []Claim, quotes []string) int {
	skeleton := tokenSkeleton(sentence)
	for i, old := range removed {
		if replaced[i] || tokenSkeleton(old) != skeleton {
			continue
		}
		oldTokens := backtickTokens(old)
		newTokens := backtickTokens(sentence)
		if len(oldTokens) != len(newTokens) || len(newTokens) == 0 {
			continue
		}
		ok, changed := true, false
		var changedTokens []string
		for i, tok := range newTokens {
			if tok == oldTokens[i] {
				continue
			}
			changed = true
			changedTokens = append(changedTokens, tok)
			if !tokenIsClaimValue(tok, claims) {
				ok = false
				break
			}
		}
		if !ok || !changed {
			continue
		}
		want := negationSet(sentence)
		for _, q := range quotes {
			if containsAll(q, changedTokens) && sameSet(negationSet(q), want) {
				return i
			}
		}
	}
	return -1
}

func containsAll(text string, tokens []string) bool {
	for _, tok := range tokens {
		if !strings.Contains(text, tok) {
			return false
		}
	}
	return true
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func tokenIsClaimValue(token string, claims []Claim) bool {
	for _, c := range claims {
		if strings.Trim(normSpace(c.Value), "`") == token {
			return true
		}
	}
	return false
}

func acknowledged(sentence string, claims []Claim, used map[string]bool) bool {
	for _, c := range claims {
		for _, a := range c.Ack {
			if normSpace(a) == sentence && strings.Contains(sentence, strings.Trim(normSpace(c.Value), "`")) {
				used[c.ID+"\x00"+sentence] = true
				return true
			}
		}
	}
	return false
}

// AckSentences lists every sentence a reviewer must confirm, sorted.
func AckSentences(claims []Claim) []string {
	var out []string
	for _, c := range claims {
		out = append(out, c.Ack...)
	}
	slices.Sort(out)
	return out
}
