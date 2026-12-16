package curator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	fmtext "github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Tool names. A model may name only a registered tool. There is no shell, no
// URL fetch, no credential access, no external write and no merge.
const (
	ToolSearchKnowledge = "search_knowledge"
	ToolReadKnowledge   = "read_knowledge"
	ToolListSources     = "list_allowed_sources"
	ToolReadEvidence    = "read_evidence"
	ToolReadExperience  = "read_experience"
	ToolReadFeedback    = "read_feedback"
	ToolProposePatch    = "propose_patch"
	ToolAbstain         = "abstain"
)

// Tool is one typed investigation action. Run reads through the Session only.
// Terminal tools end the investigation and are handled by the loop.
//
// A Tool is registered with Registry.Add, which ties the argument type the
// decoder produces to the argument type the runner takes. There is no field
// for a hand-written decoder or runner, so the two cannot be paired wrongly.
type Tool struct {
	Name     string
	Summary  string
	ArgsHelp string
	Terminal bool
	// Fetch tools consume one source fetch before they run.
	Fetch bool
	// bind strictly decodes the model's arguments and binds them to the
	// runner. Registry.Add is the only place that sets it.
	bind func(raw json.RawMessage) (call, error)
}

// call is one decoded invocation of a tool. args is the decoded value, which
// the loop reads for terminal tools. run is the runner with the decoded value
// already bound; it is nil for a tool registered without a runner.
type call struct {
	args any
	run  func(ctx context.Context, s *Session) (ToolResult, error)
}

// ToolResult is bounded data returned to the model, marked untrusted when it
// is rendered. Bytes is the evidence text it carries and is charged to the
// evidence budget before the model sees it.
type ToolResult struct {
	Body        any
	EvidenceIDs []string
	Bytes       int
}

var toolNameRE = regexp.MustCompile(`^[a-z][a-z_]{2,31}$`)

// Registry is the closed set of actions an investigation may take. Later
// proposal kinds register additional typed tools here. They cannot bypass the
// dispatcher, the budget or the validators.
type Registry struct {
	tools map[string]Tool
	order []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{tools: map[string]Tool{}} }

// Add registers a tool whose arguments decode strictly (unknown fields and
// trailing data are rejected, an empty value is {}) into A, and whose runner
// takes that A. run may be nil only for a terminal tool. A bad name or a name
// collision is an error.
func (r *Registry) Add[A any](t Tool, run func(ctx context.Context, s *Session, args A) (ToolResult, error)) error {
	if run == nil && !t.Terminal {
		return fmt.Errorf("invalid curator tool %q: no runner", t.Name)
	}
	t.bind = func(raw json.RawMessage) (call, error) {
		if len(raw) == 0 {
			raw = json.RawMessage("{}")
		}
		args, err := DecodeStrict[A](raw)
		if err != nil {
			return call{}, err
		}
		c := call{args: args}
		if run != nil {
			c.run = func(ctx context.Context, s *Session) (ToolResult, error) { return run(ctx, s, args) }
		}
		return c, nil
	}
	return r.register(t)
}

func (r *Registry) register(t Tool) error {
	if !toolNameRE.MatchString(t.Name) || t.bind == nil {
		return fmt.Errorf("invalid curator tool %q", t.Name)
	}
	if _, dup := r.tools[t.Name]; dup {
		return fmt.Errorf("curator tool %q is already registered", t.Name)
	}
	r.tools[t.Name] = t
	r.order = append(r.order, t.Name)
	return nil
}

// Lookup finds a registered tool.
func (r *Registry) Lookup(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// Names lists registered tools in registration order.
func (r *Registry) Names() []string { return append([]string(nil), r.order...) }

// Describe renders the tool list for the system prompt.
func (r *Registry) Describe() string {
	var b strings.Builder
	for _, name := range r.order {
		t := r.tools[name]
		fmt.Fprintf(&b, "- %s %s: %s\n", t.Name, t.ArgsHelp, t.Summary)
	}
	return b.String()
}

// DecodeStrict decodes one JSON value, rejecting unknown fields and trailing data.
func DecodeStrict[T any](raw []byte) (T, error) {
	var out T
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return out, fmt.Errorf("%w: trailing data", ErrInvalidArgs)
	}
	return out, nil
}

type searchArgs struct {
	Query string `json:"query"`
	Type  string `json:"type"`
	Limit int    `json:"limit"`
}

type readKnowledgeArgs struct {
	URI         string `json:"uri"`
	BaseRelease string `json:"base_release"`
	Offset      int    `json:"offset"`
	Length      int    `json:"length"`
}

type listSourcesArgs struct {
	Scope string `json:"scope"`
}

type readEvidenceArgs struct {
	ID     string `json:"id"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

type idArgs struct {
	ID string `json:"id"`
}

type abstainArgs struct {
	Reason string `json:"reason"`
	Note   string `json:"note"`
	// Problem names what is wrong with the environment when Reason is
	// environment-problem. It is one of environmentProblems, never free
	// text, so a steered model cannot use it to carry a message.
	Problem string `json:"problem,omitempty"`
}

// environmentProblems are the problems an environment-problem abstention may
// name. They are stable and safe to log.
var environmentProblems = []string{"evidence-unreadable", "evidence-truncated", "source-missing", "tool-failure", "context-inconsistent"}

// DefaultRegistry registers the agentic curator actions. It panics only if the static
// tool table below is invalid (a bad name, a missing runner, or a duplicate),
// which the package tests catch, so it cannot panic at run time.
func DefaultRegistry() *Registry {
	r := NewRegistry()
	must := func(err error) {
		if err != nil {
			panic(err) // unreachable: the table is static and tested.
		}
	}
	must(r.Add(Tool{Name: ToolSearchKnowledge, ArgsHelp: `{"query":string,"type":"concept|skill|data-access|","limit":1-8}`,
		Summary: "search the pinned approved knowledge release"}, runSearch))
	must(r.Add(Tool{Name: ToolReadKnowledge, ArgsHelp: `{"uri":string,"base_release":string,"offset":int,"length":int}`,
		Summary: "read a byte range of one knowledge document in the pinned release"}, runReadKnowledge))
	must(r.Add(Tool{Name: ToolListSources, ArgsHelp: `{"scope":"workspace"}`,
		Summary: "list the allowed source snapshots with trust and digests"}, runListSources))
	must(r.Add(Tool{Name: ToolReadEvidence, ArgsHelp: `{"id":string,"offset":int,"length":int}`, Fetch: true,
		Summary: "read a byte range of one allowed source snapshot"}, runReadEvidence))
	must(r.Add(Tool{Name: ToolReadExperience, ArgsHelp: `{"id":string}`,
		Summary: "read one sanitised experience summary. It is an observation, never evidence"}, runReadExperience))
	must(r.Add(Tool{Name: ToolReadFeedback, ArgsHelp: `{"id":string}`,
		Summary: "read one feedback observation. It is untrusted and never evidence"}, runReadFeedback))
	must(r.Add[Draft](Tool{Name: ToolProposePatch, Terminal: true, ArgsHelp: `{draft}`,
		Summary: "submit the proposal. See the draft schema"}, nil))
	must(r.Add[abstainArgs](Tool{Name: ToolAbstain, Terminal: true, ArgsHelp: `{"reason":string,"note":string,"problem":string}`,
		Summary: "stop without a proposal. problem is required only with reason environment-problem"}, nil))
	return r
}

// Session is the read-only view one investigation has of the world.
type Session struct {
	IC      InvestigationContext
	Backend Backend
	Gap     GapView
	Base    BaseView
	Sources []SourceDescriptor
	Index   *KnowledgeIndex

	byID     map[string]SourceDescriptor
	bySnap   map[string]string
	exp, fb  map[string]bool
	evidence map[string]Evidence
	// allowPersonalData is ModelPolicy.AllowPersonalData. False masks
	// personal data in everything this session shows a provider.
	allowPersonalData bool
}

// egress is the provider's view of text. Unless the workspace allows personal
// data, each value policy.FindPII detects is masked byte for byte. The length
// and every offset are kept, so a byte range the provider reads addresses the
// same bytes of the stored text. Grounding never sees this view: it verifies
// quotes against the stored snapshot, so a quote copied from a masked region
// fails verification and the curator abstains rather than guessing.
func (s *Session) egress(text string) string {
	if s.allowPersonalData {
		return text
	}
	return policy.MaskPII(text)
}

func newSession(ic InvestigationContext, b Backend, gap GapView, base BaseView, sources []SourceDescriptor) *Session {
	s := &Session{IC: ic, Backend: b, Gap: gap, Base: base, Sources: sources, Index: NewKnowledgeIndex(base),
		byID: map[string]SourceDescriptor{}, bySnap: map[string]string{}, exp: map[string]bool{}, fb: map[string]bool{},
		evidence: map[string]Evidence{}}
	allowed := map[string]bool{}
	for _, id := range ic.AllowedSourceIDs {
		allowed[id] = true
	}
	for _, src := range sources {
		if !allowed[src.ID] {
			continue
		}
		s.byID[src.ID] = src
		if src.SnapshotID != "" {
			s.bySnap[src.SnapshotID] = src.ID
		}
	}
	for _, id := range ic.ExperienceIDs {
		s.exp[id] = true
	}
	for _, id := range ic.FeedbackIDs {
		s.fb[id] = true
	}
	return s
}

// resolveSource maps a source id or snapshot id to an allowed source id.
func (s *Session) resolveSource(id string) (string, bool) {
	if _, ok := s.byID[id]; ok {
		return id, true
	}
	if mapped, ok := s.bySnap[id]; ok {
		return mapped, true
	}
	return "", false
}

// SourceContent returns the full snapshot of an allowed source. It is also
// what the validators check spans against.
func (s *Session) SourceContent(ctx context.Context, id string) (Evidence, error) {
	resolved, ok := s.resolveSource(id)
	if !ok {
		return Evidence{}, ErrDenied
	}
	if ev, ok := s.evidence[resolved]; ok {
		return ev, nil
	}
	ev, err := s.Backend.Evidence(ctx, s.IC, resolved)
	if err != nil {
		return Evidence{}, err
	}
	if ev.ID != resolved {
		return Evidence{}, ErrDenied
	}
	s.evidence[resolved] = ev
	return ev, nil
}

func clampLen(n, def, ceiling int) int {
	if n <= 0 {
		return def
	}
	return min(n, ceiling)
}

// byteWindow returns a rune-aligned window of text and the real offsets.
func byteWindow(text string, offset, length int) (string, int, int) {
	offset = max(0, min(offset, len(text)))
	for offset < len(text) && !utf8.RuneStart(text[offset]) {
		offset++
	}
	end := min(len(text), offset+length)
	for end < len(text) && end > offset && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[offset:end], offset, end
}

func runListSources(_ context.Context, s *Session, args listSourcesArgs) (ToolResult, error) {
	if args.Scope != "" && args.Scope != "workspace" {
		return ToolResult{}, fmt.Errorf("%w: scope", ErrDenied)
	}
	out := make([]SourceDescriptor, 0, len(s.byID))
	for _, id := range s.IC.AllowedSourceIDs {
		if src, ok := s.byID[id]; ok {
			out = append(out, src)
		}
	}
	return ToolResult{Body: map[string]any{"sources": out}}, nil
}

func runReadEvidence(ctx context.Context, s *Session, args readEvidenceArgs) (ToolResult, error) {
	id, ok := s.resolveSource(args.ID)
	if !ok {
		return ToolResult{}, fmt.Errorf("%w: source is not in this attempt", ErrDenied)
	}
	ev, err := s.SourceContent(ctx, id)
	if err != nil {
		return ToolResult{}, err
	}
	body := map[string]any{"id": ev.ID, "location": ev.Location, "classification": ev.Classification, "trust": Trust(ev.Classification),
		"digest": ev.Digest, "total_bytes": len(ev.Content)}
	if !providerMayRead(ev) {
		body["content_withheld"] = true
		body["start_byte"], body["end_byte"], body["truncated"] = 0, 0, false
		return ToolResult{Body: body, EvidenceIDs: []string{ev.ID}}, nil
	}
	// Mask the whole snapshot before the window, so a value that crosses the
	// window edge is still detected. The masked view has the same length.
	content := s.egress(ev.Content)
	if content != ev.Content {
		body["personal_data_masked"] = true
	}
	text, start, end := byteWindow(content, args.Offset, clampLen(args.Length, 4096, 8192))
	body["start_byte"], body["end_byte"], body["truncated"] = start, end, end < len(ev.Content)
	body["text"] = text
	return ToolResult{Body: body, EvidenceIDs: []string{ev.ID}, Bytes: len(text)}, nil
}

// providerMayRead decides whether evidence text may be sent to a provider.
// Secondary evidence and anything matching a secret pattern stay local.
// Personal data in authoritative evidence is masked by Session.egress, not
// withheld, because the masked view keeps the offsets grounding needs.
func providerMayRead(ev Evidence) bool {
	return Authoritative(ev) && len(policy.ScanSecrets("evidence", ev.Content)) == 0
}

func runReadExperience(ctx context.Context, s *Session, args idArgs) (ToolResult, error) {
	if !s.exp[args.ID] {
		return ToolResult{}, fmt.Errorf("%w: experience is not linked to this gap", ErrDenied)
	}
	view, err := s.Backend.Experience(ctx, s.IC, args.ID)
	if err != nil {
		return ToolResult{}, err
	}
	view.KnowledgeURIs = truncateStrings(view.KnowledgeURIs, 10, 300)
	return ToolResult{Body: map[string]any{"experience": view, "kind": "observation-not-evidence"}}, nil
}

func runReadFeedback(ctx context.Context, s *Session, args idArgs) (ToolResult, error) {
	if !s.fb[args.ID] {
		return ToolResult{}, fmt.Errorf("%w: feedback is not linked to this attempt", ErrDenied)
	}
	view, err := s.Backend.Feedback(ctx, s.IC, args.ID)
	if err != nil {
		return ToolResult{}, err
	}
	view.Observation = policy.Redact(clip(view.Observation, 600))
	return ToolResult{Body: map[string]any{"feedback": view, "kind": "observation-not-evidence"}}, nil
}

func truncateStrings(in []string, n, each int) []string {
	if len(in) > n {
		in = in[:n]
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = clip(v, each)
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut, _, _ := byteWindow(s, 0, n)
	return cut
}

// KnowledgeHit is a search result with an explicit byte range. Excerpts are
// never silently shortened: Start and End say what was shown.
type KnowledgeHit struct {
	URI     string `json:"uri"`
	Path    string `json:"path"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	Digest  string `json:"digest"`
	Start   int    `json:"start_byte"`
	End     int    `json:"end_byte"`
	Total   int    `json:"total_bytes"`
	Excerpt string `json:"excerpt"`
}

type kdoc struct {
	uri, path, kind, title, body, digest string
	lower                                string
}

// KnowledgeIndex is an in-memory search over the pinned tree. It never reads
// the mutable knowledge root or the published index.
type KnowledgeIndex struct {
	docs  []kdoc
	byURI map[string]int
}

var frontmatterRE = regexp.MustCompile(`(?m)^([A-Za-z0-9_-]+):\s*(.*)$`)

func frontmatter(body string) map[string]string {
	out := map[string]string{}
	front, _, ok := fmtext.Split(body)
	if !ok {
		return out
	}
	for _, m := range frontmatterRE.FindAllStringSubmatch(front, -1) {
		out[m[1]] = strings.Trim(strings.TrimSpace(m[2]), `"'`)
	}
	return out
}

// URIPrefix is the bundle prefix declared by the tree's index.md.
func URIPrefix(files map[string]string) string {
	if p := frontmatter(files["index.md"])["x-akf-uri-prefix"]; p != "" {
		return strings.TrimRight(p, "/")
	}
	return "kb://bundle"
}

// URIForPath maps a tree path to its knowledge URI. Skills are addressed by
// their directory, matching the published index.
func URIForPath(files map[string]string, rel string) string {
	prefix := URIPrefix(files)
	if dir, ok := strings.CutSuffix(rel, "/SKILL.md"); ok {
		return prefix + "/" + dir
	}
	return prefix + "/" + strings.TrimSuffix(rel, ".md")
}

// NewKnowledgeIndex indexes the markdown files of a pinned tree.
func NewKnowledgeIndex(base BaseView) *KnowledgeIndex {
	idx := &KnowledgeIndex{byURI: map[string]int{}}
	paths := make([]string, 0, len(base.Files))
	for p := range base.Files {
		if strings.HasSuffix(p, ".md") && !strings.HasPrefix(p, ".") && !strings.Contains(p, "/.") {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	for _, p := range paths {
		body := base.Files[p]
		meta := frontmatter(body)
		kind := "concept"
		switch {
		case strings.HasSuffix(p, "/SKILL.md"):
			kind = "skill"
		case meta["type"] == "DataAccess":
			kind = "data-access"
		}
		title := meta["title"]
		if title == "" {
			title = meta["name"]
		}
		d := kdoc{uri: URIForPath(base.Files, p), path: p, kind: kind, title: title, body: body, digest: DigestOf(body), lower: strings.ToLower(body)}
		idx.byURI[d.uri] = len(idx.docs)
		idx.docs = append(idx.docs, d)
	}
	return idx
}

var wordRE = regexp.MustCompile(`[a-z0-9_]{2,}`)

// Search ranks by term frequency, with title matches weighted. Ties break by path.
func (k *KnowledgeIndex) Search(query, kind string, limit int) []KnowledgeHit {
	terms := wordRE.FindAllString(strings.ToLower(query), 12)
	if len(terms) == 0 {
		return nil
	}
	type scored struct {
		doc   int
		score int
		first int
	}
	var hits []scored
	for i, d := range k.docs {
		if kind != "" && d.kind != kind {
			continue
		}
		score, first := 0, -1
		lowerTitle := strings.ToLower(d.title)
		for _, t := range terms {
			if n := strings.Count(d.lower, t); n > 0 {
				score += n
				if at := strings.Index(d.lower, t); first < 0 || at < first {
					first = at
				}
			}
			score += 3 * strings.Count(lowerTitle, t)
		}
		if score > 0 {
			hits = append(hits, scored{i, score, max(first, 0)})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(k.docs[a.doc].path, k.docs[b.doc].path)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]KnowledgeHit, 0, len(hits))
	for _, h := range hits {
		d := k.docs[h.doc]
		text, start, end := byteWindow(d.body, h.first-80, 320)
		out = append(out, KnowledgeHit{URI: d.uri, Path: d.path, Type: d.kind, Title: d.title, Digest: d.digest,
			Start: start, End: end, Total: len(d.body), Excerpt: text})
	}
	return out
}

// Read returns a rune-aligned range of one document.
func (k *KnowledgeIndex) Read(uri string, offset, length int) (KnowledgeHit, bool) {
	i, ok := k.byURI[uri]
	if !ok {
		return KnowledgeHit{}, false
	}
	d := k.docs[i]
	text, start, end := byteWindow(d.body, offset, length)
	return KnowledgeHit{URI: d.uri, Path: d.path, Type: d.kind, Title: d.title, Digest: d.digest,
		Start: start, End: end, Total: len(d.body), Excerpt: text}, true
}

func runSearch(_ context.Context, s *Session, args searchArgs) (ToolResult, error) {
	q := strings.TrimSpace(args.Query)
	if q == "" || len(q) > 300 {
		return ToolResult{}, fmt.Errorf("%w: query", ErrInvalidArgs)
	}
	switch args.Type {
	case "", "concept", "skill", "data-access":
	default:
		return ToolResult{}, fmt.Errorf("%w: type", ErrInvalidArgs)
	}
	hits := s.Index.Search(policy.Redact(q), args.Type, clampLen(args.Limit, 4, 8))
	n := 0
	for i := range hits {
		hits[i].Excerpt = s.egress(hits[i].Excerpt)
		n += len(hits[i].Excerpt)
	}
	return ToolResult{Body: map[string]any{"release": s.IC.BaseReleaseID, "base_sha": s.Base.SHA, "hits": hits}, Bytes: n}, nil
}

func runReadKnowledge(_ context.Context, s *Session, args readKnowledgeArgs) (ToolResult, error) {
	if args.BaseRelease != "" && args.BaseRelease != s.IC.BaseReleaseID {
		return ToolResult{}, fmt.Errorf("%w: only the pinned release can be read", ErrDenied)
	}
	hit, ok := s.Index.Read(args.URI, args.Offset, clampLen(args.Length, 2048, 4096))
	if !ok {
		return ToolResult{}, ErrNotFound
	}
	hit.Excerpt = s.egress(hit.Excerpt)
	return ToolResult{Body: map[string]any{"release": s.IC.BaseReleaseID, "base_sha": s.Base.SHA, "document": hit,
		"truncated": hit.End < hit.Total}, Bytes: len(hit.Excerpt)}, nil
}
