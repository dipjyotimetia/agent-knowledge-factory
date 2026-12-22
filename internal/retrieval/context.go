package retrieval

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

const (
	// maxContextSections bounds the sections of one bundle, whatever the budget.
	maxContextSections = 8
	// maxPerItem bounds the sections one item contributes by relevance.
	maxPerItem = 2
	// maxReferences bounds the links followed from the selected text.
	maxReferences = 8
	// maxCandidates bounds the sections the assembler considers.
	maxCandidates = 100
	// caveatBatch is how many items' caveats one read looks up, and
	// caveatPool the rows it may return (the section reader's maximum).
	caveatBatch = 10
	caveatPool  = 500
)

// Tokens estimates the tokens of n UTF-8 bytes. It is conservative: it
// rounds up and assumes three bytes per token. It is an estimate for
// enforcing a bound, and no exact count is claimed.
func Tokens(n int) int { return (n + 2) / 3 }

func jsonTokens(v any) int {
	raw, err := json.Marshal(v)
	if err != nil {
		return 1 << 30
	}
	return Tokens(len(raw))
}

// entry is one section chosen for the bundle, with the citation it carries.
type entry struct {
	item ContextItem
	cite Citation
}

// Context answers knowledge_context: approved text for a query, bounded by a
// token budget, with provenance on every fragment. It reads sections of the
// active release (or the one release an evaluation source is bound to) through
// the same visibility statement as search, so a withdrawn, quarantined,
// revoked, expired or out-of-workspace item cannot enter a bundle. It makes no
// model call and executes nothing it returns.
func (e Engine) Context(ctx context.Context, src Source, req ContextRequest) (ContextBundle, error) {
	req, err := req.Validate()
	if err != nil {
		return ContextBundle{}, err
	}
	r, err := e.rank(ctx, src, rankRequest{Query: req.Query, Types: req.Types, Domain: req.Domain, Task: req.TaskKind, Session: req.ReleaseSessionID})
	if err != nil {
		return ContextBundle{}, fmt.Errorf("rank context: %w", err)
	}
	b := ContextBundle{
		ReleaseSHA: r.release.SHA, ReleaseID: r.release.ID, ReleaseSessionID: r.release.SessionID,
		PolicyVersion: src.PolicyVersion(), RankingVersion: RankingVersion, Mode: string(r.mode),
		Status: StatusOK, UntrustedContent: true, Notice: ContextNotice,
		Items: []ContextItem{}, Citations: []Citation{}, Warnings: []string{}, TokenBudget: req.TokenBudget, Estimator: Estimator,
	}
	for _, w := range r.warnings {
		b.Warnings = appendUnique(b.Warnings, w)
	}
	a := &assembler{bundle: b, budget: req.TokenBudget, conflicts: slices.Clone(r.conflicts), seen: map[string]bool{}, perItem: map[string]int{},
		caveated: map[string]bool{}, paths: map[string]string{}, base: append([]string(nil), b.Warnings...),
		via: map[string]index.Via{}, related: map[string]bool{}}
	// Counters and the status are priced at their widest, so the final values
	// can only be smaller than what every addition was checked against.
	a.bundle.BudgetUsed, a.bundle.OmittedCount, a.bundle.Status = req.TokenBudget, 9999, widestStatus
	a.used = jsonTokens(a.bundle)
	candidates := order(r.sections)
	if len(candidates) > maxCandidates {
		a.omitted += len(candidates) - maxCandidates
		candidates = candidates[:maxCandidates]
	}
	if len(candidates) == 0 {
		a.finish(src.PolicyVersion())
		return a.bundle, e.record(ctx, src, req.Query, a)
	}
	if req.IncludeStandardWork && !e.config().StandardWork.IsZero() && !r.query.Probe {
		if err := e.standardWork(ctx, src, a, req); err != nil {
			return ContextBundle{}, fmt.Errorf("context standard work: %w", err)
		}
	}
	var order []string
	for _, c := range candidates {
		order = append(order, c.hit.URI)
	}
	caveats := newCaveatReader(src, index.SectionQuery{Text: r.query.Text, Types: r.query.Types, Domain: r.query.Domain}, req.ReleaseSessionID, r.release.SHA, order)
	for _, c := range candidates {
		if a.ranked() >= maxContextSections {
			a.omitted++
			continue
		}
		if err := a.considerWithCaveats(ctx, caveats, c.hit, ReasonMatch); err != nil {
			return ContextBundle{}, fmt.Errorf("assemble context: %w", err)
		}
	}
	if e.config().Graph.on() {
		if err := e.expand(ctx, src, a, r, req, candidates); err != nil {
			return ContextBundle{}, fmt.Errorf("context graph expansion: %w", err)
		}
	}
	if err := e.references(ctx, src, a, req); err != nil {
		return ContextBundle{}, fmt.Errorf("context references: %w", err)
	}
	a.finish(src.PolicyVersion())
	return a.bundle, e.record(ctx, src, req.Query, a)
}

func (e Engine) record(ctx context.Context, src Source, query string, a *assembler) error {
	uris := make([]string, 0, len(a.bundle.Items))
	for _, it := range a.bundle.Items {
		uris = append(uris, it.URI)
	}
	return src.Record(ctx, index.ReadLog{Operation: "context", Query: query, Count: len(a.bundle.Items), URIs: uris})
}

// order puts the best section of each item first, in rank order, then the
// remaining sections in rank order. The bundle therefore covers distinct items
// before it spends budget on a second section of one.
func order(sections []section) []section {
	var first, rest []section
	seen := map[string]bool{}
	for _, s := range sections {
		if seen[s.hit.URI] {
			rest = append(rest, s)
			continue
		}
		seen[s.hit.URI] = true
		first = append(first, s)
	}
	return append(first, rest...)
}

// caveatReader reads the caveat sections (limitations, warnings, exceptions)
// of the items the bundle considers, on demand and in rank order, in batches of
// caveatBatch items. They are read by the same statement as every other
// section, so an item that stopped being served has none. Every item that
// contributes a fragment has its caveats looked up; a read that hits the row
// bound is retried one item at a time, and an item whose caveats still do not
// fit is reported incomplete rather than served without them.
type caveatReader struct {
	src        Source
	query      index.SectionQuery
	session    string
	release    string
	order      []string // URIs in rank order
	got        map[string][]index.SectionHit
	done       map[string]bool
	incomplete map[string]bool
	// conflicts are the open claim conflicts of the items read so far.
	conflicts []index.Conflict
}

func newCaveatReader(src Source, q index.SectionQuery, session, release string, order []string) *caveatReader {
	return &caveatReader{src: src, query: q, session: session, release: release, order: order,
		got: map[string][]index.SectionHit{}, done: map[string]bool{}, incomplete: map[string]bool{}}
}

// get returns the caveats of uri and whether they are complete.
func (c *caveatReader) get(ctx context.Context, uri string) ([]index.SectionHit, bool, error) {
	if !c.done[uri] {
		batch := []string{uri}
		seen := map[string]bool{uri: true}
		at := -1
		for i, u := range c.order {
			if u == uri {
				at = i
				break
			}
		}
		for i := at + 1; at >= 0 && i < len(c.order) && len(batch) < caveatBatch; i++ {
			if u := c.order[i]; !c.done[u] && !seen[u] {
				seen[u] = true
				batch = append(batch, u)
			}
		}
		if err := c.read(ctx, batch); err != nil {
			return nil, false, err
		}
	}
	return c.got[uri], !c.incomplete[uri], nil
}

func (c *caveatReader) read(ctx context.Context, uris []string) error {
	q := c.query
	q.Pool, q.Mode, q.URIs = caveatPool, "caveats", uris
	pool, err := c.src.Sections(ctx, q, c.session)
	if err != nil {
		return err
	}
	if pool.Release.SHA != c.release {
		return index.ErrRevisionChanged
	}
	if pool.Saturated {
		if len(uris) > 1 {
			for _, u := range uris {
				if err := c.read(ctx, []string{u}); err != nil {
					return err
				}
			}
			return nil
		}
		c.incomplete[uris[0]] = true
	}
	c.conflicts = append(c.conflicts, pool.Conflicts...)
	for _, u := range uris {
		c.done[u] = true
		c.got[u] = nil
	}
	for _, h := range pool.Hits {
		c.got[h.URI] = append(c.got[h.URI], h)
	}
	for _, u := range uris {
		slices.SortStableFunc(c.got[u], func(a, b index.SectionHit) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	}
	return nil
}

// considerWithCaveats looks up the caveats of h's item and considers h with
// them. An item whose caveats could not all be read is left out and named in
// a caveats-incomplete warning.
func (a *assembler) considerWithCaveats(ctx context.Context, caveats *caveatReader, h index.SectionHit, reason string) error {
	if a.seen[h.URI+"#"+h.SectionID] {
		return nil
	}
	if !a.fitsAlone(h, reason) {
		// consider would refuse it for the budget whatever its caveats are.
		a.omitted++
		return nil
	}
	list, complete, err := caveats.get(ctx, h.URI)
	if err != nil {
		return err
	}
	if !complete {
		a.omitted++
		w := "caveats-incomplete:" + h.URI
		a.base = appendUnique(a.base, w)
		a.bundle.Warnings = appendUnique(a.bundle.Warnings, w)
		return nil
	}
	// The ranked pool names the conflicts of the items it holds. An item that
	// a link, an edge or a vector brought was not in it.
	a.addConflicts(caveats.conflicts)
	a.consider(h, reason, list)
	return nil
}

// addConflicts adds the conflicts the bundle does not know yet.
func (a *assembler) addConflicts(list []index.Conflict) {
	for _, c := range list {
		if !slices.ContainsFunc(a.conflicts, func(have index.Conflict) bool { return have.ID == c.ID }) {
			a.conflicts = append(a.conflicts, c)
		}
	}
}

type assembler struct {
	bundle    ContextBundle
	budget    int
	used      int
	entries   []entry
	omitted   int
	conflicts []index.Conflict
	seen      map[string]bool // section text fingerprints and (uri, section) keys
	perItem   map[string]int  // match sections taken from an item
	caveated  map[string]bool // items whose caveat sections were considered
	paths     map[string]string
	shingles  []map[string]bool
	// sets holds the size of each set consider added, in order, so the final
	// budget guard removes a section together with its caveats.
	sets []int
	// base is the bundle's warnings before any item was added.
	base []string
	// via is the edge path of each related section, by (uri, section), and
	// related the items graph expansion added.
	via     map[string]index.Via
	related map[string]bool
	// standard counts the standard work sections at the front of entries.
	// They are not ranked and do not count against maxContextSections.
	standard int
}

// ranked is the number of sections the query itself brought into the bundle.
func (a *assembler) ranked() int { return len(a.entries) - a.standard }

// standardPool bounds the sections of the standard work skill read. The
// publication gate caps its body at 1536 bytes, so a full pool means the
// skill is not what the gate let through and it is left out.
const standardPool = 40

// standardWork prepends the workspace's standard work skill (ADR 0025): every
// section of the one configured URI, in document order, as one set with
// reason standard. It is read through the same visibility statement as every
// other section, from the bundle's release, so an unapproved, withdrawn or
// quarantined skill is not served; a skill the release does not hold is left
// out without a warning, as if none were configured. It is charged to the
// budget before any match, whole or not at all: a skill that does not fit is
// left out with a standard-work-omitted warning, never cut.
func (e Engine) standardWork(ctx context.Context, src Source, a *assembler, req ContextRequest) error {
	uri := e.config().StandardWork.URI
	pool, err := src.Sections(ctx, index.SectionQuery{Text: req.Query, Types: []string{TypeSkill}, Pool: standardPool, Mode: "all", URIs: []string{uri}}, req.ReleaseSessionID)
	if err != nil {
		return err
	}
	if pool.Release.SHA != a.bundle.ReleaseSHA {
		return index.ErrRevisionChanged
	}
	var hits []index.SectionHit
	for _, h := range pool.Hits {
		if h.URI == uri {
			hits = append(hits, h)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	omit := func() {
		a.omitted++
		a.base = appendUnique(a.base, "standard-work-omitted")
		a.bundle.Warnings = appendUnique(a.bundle.Warnings, "standard-work-omitted")
	}
	if pool.Saturated {
		omit()
		return nil
	}
	slices.SortStableFunc(hits, func(x, y index.SectionHit) int { return cmp.Compare(x.Ordinal, y.Ordinal) })
	a.addConflicts(pool.Conflicts)
	reasons := make([]string, len(hits))
	for i := range reasons {
		reasons[i] = ReasonStandard
	}
	next, cost := a.extend(hits, reasons)
	if cost > a.budget {
		omit()
		return nil
	}
	a.bundle, a.used = next, cost
	a.sets = append(a.sets, len(hits))
	for i, h := range hits {
		a.entries = append(a.entries, entry{item: next.Items[i], cite: next.Citations[i]})
		a.seen[h.URI+"#"+h.SectionID] = true
		a.paths[h.URI] = h.Path
	}
	a.caveated[uri] = true
	a.perItem[uri] = maxPerItem
	a.standard = len(hits)
	return nil
}

// widestStatus is the longest status a bundle with items can end with. Every
// addition is priced with it, so finish setting the real status never pushes
// a bundle that fitted over its budget.
const widestStatus = StatusConflicting

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

func (a *assembler) item(h index.SectionHit, reason string) ContextItem {
	warnings := append([]string(nil), h.Warnings...)
	if policy.InstructionLike(h.Text) {
		warnings = appendUnique(warnings, "instruction-like-text")
	}
	for _, c := range a.conflicts {
		for _, u := range c.URIs {
			if u == h.URI {
				warnings = appendUnique(warnings, "open-conflict")
			}
		}
	}
	slices.Sort(warnings)
	// Text stays the exact cited bytes. A section cut from a code block larger
	// than a section carries the fence lines a reader renders around it.
	before, after := sections.Wrap(h.Text, h.Fence)
	return ContextItem{
		URI: h.URI, Type: h.ItemType, Title: h.Title, Revision: h.Revision, SectionID: h.SectionID, HeadingPath: h.HeadingPath,
		Reason: reason, Text: h.Text, FenceOpen: strings.TrimSuffix(before, "\n"), FenceClose: after,
		SourceRefs: h.Sources, TrustTier: h.TrustTier, Stale: h.Stale, LastReviewed: h.LastReviewed,
		Warnings: warnings, DataAccess: h.DataAccess,
	}
}

// consider tries to add a section and the caveat sections of its item. The set
// is added whole or not at all: advice is never included without the caveats
// that qualify it, so a section whose caveats do not fit is left out.
func (a *assembler) consider(h index.SectionHit, reason string, caveats []index.SectionHit) {
	key := h.URI + "#" + h.SectionID
	if a.seen[key] {
		// Already in the bundle, for example as the caveat of a better section.
		return
	}
	if ((reason == ReasonMatch || reason == ReasonRelated) && a.perItem[h.URI] >= maxPerItem) || a.overlaps(h.Text) {
		a.omitted++
		return
	}
	set := []index.SectionHit{h}
	reasons := []string{reason}
	withCaveats := !a.caveated[h.URI]
	if withCaveats {
		for _, c := range caveats {
			if c.SectionID != h.SectionID && !a.seen[c.URI+"#"+c.SectionID] && !a.overlaps(c.Text) {
				set = append(set, c)
				reasons = append(reasons, ReasonCaveat)
			}
		}
	}
	next, cost := a.extend(set, reasons)
	if cost > a.budget {
		a.omitted++
		return
	}
	a.bundle, a.used = next, cost
	a.sets = append(a.sets, len(set))
	for i, s := range set {
		a.entries = append(a.entries, entry{item: next.Items[len(next.Items)-len(set)+i], cite: next.Citations[len(next.Citations)-len(set)+i]})
		a.seen[s.URI+"#"+s.SectionID] = true
		a.paths[s.URI] = s.Path
		a.shingles = append(a.shingles, shingle(s.Text))
	}
	if reason == ReasonRelated && a.perItem[h.URI] == 0 {
		// A further section of a match is not another related item.
		a.related[h.URI] = true
	}
	if reason == ReasonMatch || reason == ReasonRelated {
		a.perItem[h.URI]++
	}
	a.caveated[h.URI] = true
}

// extend returns the bundle with set appended and its priced size.
func (a *assembler) extend(set []index.SectionHit, reasons []string) (ContextBundle, int) {
	next := a.bundle
	next.Items = append([]ContextItem(nil), a.bundle.Items...)
	next.Citations = append([]Citation(nil), a.bundle.Citations...)
	next.Warnings = append([]string(nil), a.bundle.Warnings...)
	for i, s := range set {
		it := a.item(s, reasons[i])
		cite := Citation{ID: fmt.Sprintf("c%d", len(next.Items)+1), URI: s.URI, ReleaseSHA: s.Revision, SectionID: s.SectionID, ByteStart: s.ByteStart, ByteEnd: s.ByteEnd}
		if v, ok := a.via[s.URI+"#"+s.SectionID]; ok && reasons[i] == ReasonRelated && len(v.Kinds) > 0 {
			cite.EdgeKind, cite.SeedURI = v.Kinds[len(v.Kinds)-1], v.Seed
		}
		it.Citation = cite.ID
		next.Items = append(next.Items, it)
		next.Citations = append(next.Citations, cite)
		for _, w := range it.Warnings {
			next.Warnings = appendUnique(next.Warnings, w+":"+s.URI)
		}
	}
	return next, jsonTokens(next)
}

// fitsAlone reports whether h, without any caveat, still fits the budget. A
// set with caveats only costs more, so a section that does not fit alone is
// left out without reading its item's caveats.
func (a *assembler) fitsAlone(h index.SectionHit, reason string) bool {
	_, cost := a.extend([]index.SectionHit{h}, []string{reason})
	return cost <= a.budget
}

var wordSplit = func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

func shingle(text string) map[string]bool {
	words := strings.FieldsFunc(strings.ToLower(text), wordSplit)
	out := map[string]bool{}
	if len(words) < 4 {
		out[strings.Join(words, " ")] = true
		return out
	}
	for i := 0; i+4 <= len(words); i++ {
		out[strings.Join(words[i:i+4], " ")] = true
	}
	return out
}

// overlaps reports whether text repeats what the bundle already holds: the
// same words, or a candidate that is almost entirely contained in a selected
// section. Duplicated text is not spent on twice.
func (a *assembler) overlaps(text string) bool {
	s := shingle(text)
	for _, have := range a.shingles {
		shared := 0
		for k := range s {
			if have[k] {
				shared++
			}
		}
		union := len(s) + len(have) - shared
		if union > 0 && float64(shared)/float64(union) >= 0.8 {
			return true
		}
		if len(s) > 0 && float64(shared)/float64(len(s)) >= 0.9 {
			return true
		}
	}
	return false
}

// references adds the skills and data-access contracts the selected text links
// to, from the same release, in the order the bundle names them. Only what the
// selected sections point at is read, and the read goes through the same
// visibility statement. An item brings one section: the one the first link to
// it with a fragment names, or its first section when no link has one.
func (e Engine) references(ctx context.Context, src Source, a *assembler, req ContextRequest) error {
	wanted := map[string]bool{TypeSkill: true, TypeDataAccess: true}
	if len(req.Types) > 0 {
		for k := range wanted {
			wanted[k] = false
		}
		for _, t := range req.Types {
			if t == TypeSkill || t == TypeDataAccess {
				wanted[t] = true
			}
		}
	}
	var types []string
	for _, t := range []string{TypeSkill, TypeDataAccess} {
		if wanted[t] {
			types = append(types, t)
		}
	}
	if len(types) == 0 {
		return nil
	}
	var uris []string
	have, inBundle := map[string]bool{}, map[string]bool{}
	fragments := map[string]string{}
	for _, en := range a.entries {
		inBundle[en.item.URI] = true
	}
	pages, err := e.pageDefinitions(ctx, src, a, req)
	if err != nil {
		return err
	}
	for _, en := range a.entries {
		// Links are followed from what matched, not from what a link or an
		// edge brought in, so each stays one hop.
		if !followed(en.item.Reason) {
			continue
		}
		prefix, dir, ok := uriBase(en.item.URI, a.paths[en.item.URI])
		if !ok {
			continue
		}
		links, _ := sections.LinksWith(linkText(en.item), pages[en.item.URI])
		for _, l := range links {
			u, ok := resolveLink(prefix, dir, l.Target)
			if !ok || inBundle[u] {
				continue
			}
			if !have[u] {
				have[u] = true
				uris = append(uris, u)
			}
			if _, frag := sections.LinkPath(l.Target); frag != "" && fragments[u] == "" {
				fragments[u] = frag
			}
		}
	}
	if len(uris) > maxReferences {
		a.omitted += len(uris) - maxReferences
		uris = uris[:maxReferences]
	}
	if len(uris) == 0 {
		return nil
	}
	pool, err := src.Sections(ctx, index.SectionQuery{Text: req.Query, Types: types, Pool: 200, Mode: "refs", URIs: uris}, req.ReleaseSessionID)
	if err != nil {
		return err
	}
	if pool.Release.SHA != a.bundle.ReleaseSHA {
		return index.ErrRevisionChanged
	}
	first := map[string]index.SectionHit{}
	for _, h := range pool.Hits {
		if cur, ok := first[h.URI]; !ok || h.Ordinal < cur.Ordinal {
			first[h.URI] = h
		}
	}
	if err := e.linkedSections(ctx, src, a.bundle.ReleaseSHA, req, types, fragments, first); err != nil {
		return err
	}
	// A referenced item is advice too: its caveats come with it.
	caveats := newCaveatReader(src, index.SectionQuery{Text: req.Query, Types: types}, req.ReleaseSessionID, a.bundle.ReleaseSHA, uris)
	for _, u := range uris {
		if h, ok := first[u]; ok {
			if err := a.considerWithCaveats(ctx, caveats, h, ReasonReferenced); err != nil {
				return err
			}
		}
	}
	return nil
}

// linkedPool bounds the sections read to find the ones link fragments name,
// or the link definitions of the pages the bundle holds a part of.
const linkedPool = 500

// followed reports whether the links of an entry are followed.
func followed(reason string) bool {
	return reason != ReasonReferenced && reason != ReasonRelated && reason != ReasonStandard
}

// linkText is the text of an item as a link scanner must read it: a section
// cut from a long code block starts inside the fence.
func linkText(it ContextItem) string {
	if it.FenceOpen != "" {
		return it.FenceOpen + "\n" + it.Text
	}
	return it.Text
}

// pageDefinitions reads the link definitions of the pages whose text in the
// bundle uses one it does not define: "[the runbook][rb]" with "[rb]: ..." at
// the end of the page. Most bundles have none and make no read.
func (e Engine) pageDefinitions(ctx context.Context, src Source, a *assembler, req ContextRequest) (map[string]sections.Definitions, error) {
	var uris []string
	for _, en := range a.entries {
		if followed(en.item.Reason) && !slices.Contains(uris, en.item.URI) {
			if _, open := sections.LinksWith(linkText(en.item), nil); open {
				uris = append(uris, en.item.URI)
			}
		}
	}
	if len(uris) == 0 {
		return nil, nil
	}
	slices.Sort(uris)
	pool, err := src.Sections(ctx, index.SectionQuery{Text: req.Query, Pool: linkedPool, Mode: "all", URIs: uris}, req.ReleaseSessionID)
	if err != nil {
		return nil, err
	}
	if pool.Release.SHA != a.bundle.ReleaseSHA {
		return nil, index.ErrRevisionChanged
	}
	slices.SortStableFunc(pool.Hits, func(x, y index.SectionHit) int { return cmp.Compare(x.Ordinal, y.Ordinal) })
	pages := map[string]sections.Definitions{}
	for _, h := range pool.Hits {
		if pages[h.URI] == nil {
			pages[h.URI] = sections.Definitions{}
		}
		before, _ := sections.Wrap(h.Text, h.Fence)
		pages[h.URI].Add(before + h.Text)
	}
	return pages, nil
}

// linkedSections replaces, in first, the opening of each item a link names
// with a fragment by the section that fragment names. An item whose fragment
// names none of the sections read keeps its opening, as a link to the page.
func (e Engine) linkedSections(ctx context.Context, src Source, release string, req ContextRequest, types []string, fragments map[string]string, first map[string]index.SectionHit) error {
	var uris []string
	for u := range fragments {
		if _, served := first[u]; served {
			uris = append(uris, u)
		}
	}
	if len(uris) == 0 {
		return nil
	}
	slices.Sort(uris)
	pool, err := src.Sections(ctx, index.SectionQuery{Text: req.Query, Types: types, Pool: linkedPool, Mode: "all", URIs: uris}, req.ReleaseSessionID)
	if err != nil {
		return err
	}
	if pool.Release.SHA != release {
		return index.ErrRevisionChanged
	}
	named := map[string]index.SectionHit{}
	for _, h := range pool.Hits {
		if cur, ok := named[h.URI]; (!ok || h.Ordinal < cur.Ordinal) && sections.PathNames(h.HeadingPath, fragments[h.URI]) {
			named[h.URI] = h
		}
	}
	maps.Copy(first, named)
	return nil
}

// uriBase derives the URI prefix and the directory of an item from its URI and
// repository path, so a relative link can be mapped to another item's URI.
func uriBase(uri, itemPath string) (prefix, dir string, ok bool) {
	if itemPath == "" {
		return "", "", false
	}
	rel := strings.TrimSuffix(itemPath, ".md")
	if strings.HasSuffix(itemPath, "/SKILL.md") {
		rel = path.Dir(itemPath)
	}
	if !strings.HasSuffix(uri, "/"+rel) {
		return "", "", false
	}
	return strings.TrimSuffix(uri, "/"+rel), path.Dir(itemPath), true
}

func resolveLink(prefix, dir, target string) (string, bool) {
	if strings.Contains(target, "://") || strings.HasPrefix(target, "#") || strings.HasPrefix(target, "mailto:") {
		return "", false
	}
	target, _ = sections.LinkPath(target)
	var clean string
	if after, ok := strings.CutPrefix(target, "/"); ok {
		clean = path.Clean(after)
	} else {
		clean = path.Clean(path.Join(dir, target))
	}
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	switch {
	case strings.HasSuffix(clean, "/SKILL.md"):
		return prefix + "/" + path.Dir(clean), true
	case strings.HasSuffix(clean, ".md"):
		return prefix + "/" + strings.TrimSuffix(clean, ".md"), true
	}
	return "", false
}

// finish settles the status and warnings, enforces the budget one last time on
// the serialised bundle and records what was left out.
func (a *assembler) finish(policyVersion string) {
	b := &a.bundle
	b.PolicyVersion = policyVersion
	a.settle()
	// The serialised size is checked against the budget as a whole. This is a
	// guard: every addition was already priced as it was made, with the
	// widest status. It removes whole sets, so a caveat never leaves without
	// the section it qualifies, and recomputes the warnings and status.
	b.BudgetUsed, b.OmittedCount = a.budget, 9999
	for len(a.sets) > 0 && jsonTokens(*b) > a.budget {
		n := a.sets[len(a.sets)-1]
		a.sets = a.sets[:len(a.sets)-1]
		keep := len(b.Items) - n
		b.Items = b.Items[:keep]
		b.Citations = b.Citations[:keep]
		a.omitted++
		a.settle()
	}
	// Standard work is not an answer: a bundle that holds nothing else is
	// returned empty, with the status and warning it would have had without it.
	if standardOnly(b.Items) {
		b.Items, b.Citations, a.sets = b.Items[:0], b.Citations[:0], nil
		a.settle()
	}
	if len(b.Items) == 0 {
		b.Status = StatusNoAnswer
		if a.omitted > 0 {
			b.Warnings = appendUnique(b.Warnings, "budget-too-small")
		} else {
			b.Warnings = appendUnique(b.Warnings, "no-supported-context")
		}
	}
	slices.Sort(b.Warnings)
	b.OmittedCount = a.omitted
	// BudgetUsed is the estimate of the bundle that carries it: find the value
	// that is its own estimate.
	n := 0
	for range 4 {
		b.BudgetUsed = n
		m := jsonTokens(*b)
		if m == n {
			break
		}
		n = m
	}
	b.BudgetUsed = n
}

func standardOnly(items []ContextItem) bool {
	for _, it := range items {
		if it.Reason != ReasonStandard {
			return false
		}
	}
	return len(items) > 0
}

// settle derives the status and the item warnings from the items the bundle
// holds now.
func (a *assembler) settle() {
	b := &a.bundle
	b.Status = StatusOK
	b.Warnings = append([]string{}, a.base...)
	for _, it := range b.Items {
		for _, w := range it.Warnings {
			if w == "open-conflict" {
				b.Status = StatusConflicting
			}
			b.Warnings = appendUnique(b.Warnings, w+":"+it.URI)
		}
	}
}
