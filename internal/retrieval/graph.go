package retrieval

import (
	"context"
	"maps"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// related is a neighbour section with its score and the path it was
// reached by.
type related struct {
	hit   index.SectionHit
	score float64
	via   index.Via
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
	seeds := map[string]float64{}
	for _, en := range a.entries {
		if en.item.Reason != ReasonMatch {
			continue
		}
		s := scored[en.item.URI+"#"+en.item.SectionID]
		if cur, ok := seeds[en.item.URI]; !ok || s > cur {
			seeds[en.item.URI] = s
		}
	}
	if len(seeds) == 0 {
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
	q.Mode, q.URIs, q.Kinds, q.Depth, q.Pool = "neighbours", slices.Sorted(maps.Keys(seeds)), kinds, g.depth(), index.NeighbourPool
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
		best, path := 0.0, index.Via{}
		for _, v := range h.Via {
			w := seeds[v.Seed]
			for _, k := range v.Kinds {
				w *= weights[k]
			}
			if w > best {
				best, path = w, v
			}
		}
		if best <= 0 {
			continue
		}
		// The citation names the relation that chose this section: a path
		// whose link fragment points at it, when one followed kinds with
		// weight, over a heavier path that merely reached the page.
		for _, v := range h.Via {
			if v.TargetSection != h.SectionID || seeds[v.Seed] <= 0 {
				continue
			}
			w := 1.0
			for _, k := range v.Kinds {
				w *= weights[k]
			}
			if w > 0 {
				path = v
				break
			}
		}
		lex, _ := cfg.lexicalScore(h, syms, req.TaskKind, e.Now)
		list = append(list, related{hit: h, score: round6(g.Weight*best + lex), via: path})
	}
	slices.SortStableFunc(list, func(x, y related) int {
		return compareSections(section{hit: x.hit, score: x.score}, section{hit: y.hit, score: y.score})
	})
	// One section of each neighbour first, then the rest, as for matches.
	// A neighbour's first is the section a link to it points at, when one
	// does, so a link to "page.md#backoff" brings that section before the
	// page's opening; otherwise it is its best-scored section. Neighbours
	// keep the order of their best score.
	head := map[string]int{}
	var neighbours []string
	for i, n := range list {
		at, ok := head[n.hit.URI]
		if !ok {
			neighbours = append(neighbours, n.hit.URI)
			head[n.hit.URI] = i
		} else if pointed(n.hit) && !pointed(list[at].hit) {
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
		if a.ranked() >= maxContextSections || (g.MaxRelated > 0 && !a.related[n.hit.URI] && len(a.related) >= g.MaxRelated) {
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

// pointed reports whether a path to h's item has a link fragment that names
// h's section.
func pointed(h index.SectionHit) bool {
	for _, v := range h.Via {
		if v.TargetSection != "" && v.TargetSection == h.SectionID {
			return true
		}
	}
	return false
}
