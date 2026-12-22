package retrieval

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// related is a neighbour section with its score, the path it was reached by,
// that path's standing, and the standing of the best path whose link fragment
// names the section (the zero standing for none).
type related struct {
	hit     index.SectionHit
	score   float64
	via     index.Via
	reached standing
	pointed standing
}

// standing is how closely a path ties a neighbour to what the agent reads.
// Fewer hops come first, then a relation the agent can see over a link in a
// section that is not in the bundle, then the weight. The first two are an
// order and not factors of a score, so a page two links away that repeats the
// query words does not displace the page the text points at.
type standing struct {
	hops   int
	unread bool
	weight float64
}

// class orders standings by hops and visibility alone.
func (s standing) class(o standing) int {
	if c := cmp.Compare(s.hops, o.hops); c != 0 || s.unread == o.unread {
		return c
	}
	if s.unread {
		return 1
	}
	return -1
}

// before reports whether s is a path (it has weight) and a better one than o.
func (s standing) before(o standing) bool {
	if s.weight <= 0 || o.weight <= 0 {
		return s.weight > 0
	}
	if c := s.class(o); c != 0 {
		return c < 0
	}
	return s.weight > o.weight
}

// seedSet is what the bundle holds of the matches: the best score of each
// item and the score of each of its sections in the bundle.
type seedSet struct {
	items    map[string]float64
	sections map[string]float64
}

func (s seedSet) add(uri, section string, score float64) {
	s.items[uri] = max(s.items[uri], score)
	s.sections[uri+"#"+section] = score
}

// standing weighs a path by the score of the text that makes its first edge,
// times the weight of each kind followed. A link of a section that is not in
// the bundle, and an edge that belongs to the whole item (a shared entity),
// take the item's best score.
func (s seedSet) standing(v index.Via, kinds map[string]float64) standing {
	out := standing{hops: len(v.Kinds), weight: s.items[v.Seed]}
	if v.SeedSection != "" {
		if own, read := s.sections[v.Seed+"#"+v.SeedSection]; read {
			out.weight = own
		} else {
			out.unread = true
		}
	}
	for _, k := range v.Kinds {
		out.weight *= kinds[k]
	}
	return out
}

// expand is graph expansion (ADR 0024). Seeds are the items of the sections
// the bundle took as matches. Their neighbours are read through the one
// visibility statement, from the same release, and considered after every
// match candidate: they compete for what budget, section count and per-item
// bound the matches left, and can never replace a match. A neighbour comes
// with its caveats, like any advice. Nothing is fetched and no model is
// called.
func (e Engine) expand(ctx context.Context, src Source, a *assembler, r ranking, req ContextRequest, candidates []section) error {
	cfg := e.config()
	g := cfg.Graph
	// A bundle the matches already filled to the section limit has no room
	// for a neighbour, so the read is not made.
	if r.query.Probe || a.ranked() >= maxContextSections {
		return nil
	}
	scored := map[string]float64{}
	for _, c := range candidates {
		if _, ok := scored[c.hit.URI+"#"+c.hit.SectionID]; !ok {
			scored[c.hit.URI+"#"+c.hit.SectionID] = c.score
		}
	}
	seeds := seedSet{items: map[string]float64{}, sections: map[string]float64{}}
	for _, en := range a.entries {
		if en.item.Reason == ReasonMatch {
			seeds.add(en.item.URI, en.item.SectionID, scored[en.item.URI+"#"+en.item.SectionID])
		}
	}
	for _, en := range a.entries {
		// A match's caveat is read too: its links count as the item's.
		if best, ok := seeds.items[en.item.URI]; ok && en.item.Reason == ReasonCaveat {
			seeds.add(en.item.URI, en.item.SectionID, best)
		}
	}
	if len(seeds.items) == 0 {
		return nil
	}
	weights := g.kinds()
	var kinds []string
	for k, w := range weights {
		if w > 0 {
			kinds = append(kinds, k)
		}
	}
	slices.Sort(kinds)
	q := r.query
	q.Mode, q.URIs, q.Kinds, q.Depth, q.Pool = "neighbours", slices.Sorted(maps.Keys(seeds.items)), kinds, g.depth(), index.NeighbourPool
	q.PageSections = g.PageSections
	pool, err := src.Sections(ctx, q, req.ReleaseSessionID)
	if err != nil {
		return err
	}
	if pool.Release.SHA != a.bundle.ReleaseSHA {
		return index.ErrRevisionChanged
	}
	if !pool.EdgesIndexed {
		a.warn("graph-index-incomplete")
		return nil
	}
	if pool.Saturated {
		a.warn("graph-pool-capped")
	}
	syms := symbols(req.Query)
	var list []related
	for _, h := range pool.Hits {
		// The citation names the relation that chose this section: the best
		// path whose link fragment points at it, when there is one, over a
		// better path that merely reached the page.
		var best, pointed standing
		var path, at index.Via
		for _, v := range h.Via {
			st := seeds.standing(v, weights)
			if st.before(best) {
				best, path = st, v
			}
			if v.TargetSection == h.SectionID && st.before(pointed) {
				pointed, at = st, v
			}
		}
		if best.weight <= 0 {
			continue
		}
		if pointed.weight > 0 {
			path = at
		}
		lex, _ := cfg.lexicalScore(h, syms, req.TaskKind, e.Now)
		list = append(list, related{hit: h, score: round6(g.Weight*best.weight + lex), via: path, reached: best, pointed: pointed})
	}
	slices.SortStableFunc(list, func(x, y related) int {
		if c := x.reached.class(y.reached); c != 0 {
			return c
		}
		return compareSections(section{hit: x.hit, score: x.score}, section{hit: y.hit, score: y.score})
	})
	// One section of each neighbour first, then the rest, as for matches.
	// A neighbour's first is the section the best link with a fragment
	// points at, when one does, so a link to "page.md#backoff" brings that
	// section before the page's opening; otherwise it is its best-scored
	// section. Neighbours keep the order of their best section.
	head := map[string]int{}
	var neighbours []string
	for i, n := range list {
		at, ok := head[n.hit.URI]
		if !ok {
			neighbours = append(neighbours, n.hit.URI)
			head[n.hit.URI] = i
		} else if n.pointed.before(list[at].pointed) {
			head[n.hit.URI] = i
		}
	}
	first := make([]related, 0, len(list))
	for _, uri := range neighbours {
		first = append(first, list[head[uri]])
	}
	for i, n := range list {
		if head[n.hit.URI] != i {
			first = append(first, n)
		}
	}
	list = first
	order := make([]string, 0, len(list))
	for _, n := range list {
		order = append(order, n.hit.URI)
	}
	caveats := newCaveatReader(src, index.SectionQuery{Text: q.Text, Types: q.Types, Domain: q.Domain}, req.ReleaseSessionID, a.bundle.ReleaseSHA, order)
	for _, n := range list {
		if a.seen[n.hit.URI+"#"+n.hit.SectionID] {
			continue // a link between two matches named a section the bundle has
		}
		if a.ranked() >= maxContextSections || (g.MaxRelated > 0 && !a.related[n.hit.URI] && a.perItem[n.hit.URI] == 0 && len(a.related) >= g.MaxRelated) {
			a.omitted++
			continue
		}
		a.via[n.hit.URI+"#"+n.hit.SectionID] = n.via
		if err := a.considerWithCaveats(ctx, caveats, n.hit, ReasonRelated); err != nil {
			return err
		}
	}
	return nil
}

// warn adds a bundle-level warning that survives settle.
func (a *assembler) warn(w string) {
	a.base = appendUnique(a.base, w)
	a.bundle.Warnings = appendUnique(a.bundle.Warnings, w)
}
