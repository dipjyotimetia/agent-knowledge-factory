package retrieval

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// Explain verdicts. Each names the first stage of the ranking that lost the
// target, or that it came back. A verdict is an observation of one run of the
// same ranking Search uses, never a guess at a cause the run did not see.
const (
	// ExplainReturned: the target is within the requested limit.
	ExplainReturned = "returned"
	// ExplainBelowLimit: the target is eligible but ranked past the limit.
	ExplainBelowLimit = "below-limit"
	// ExplainNotEligible: the target is in the candidate pool but no section
	// of it holds an exact symbol of the query or enough of its words
	// (MinCoverage), and the vector path did not bring it back.
	ExplainNotEligible = "not-eligible"
	// ExplainNotInPool: the target is served but no section of it matched the
	// query, or the pool was full before it was read (PoolSaturated).
	ExplainNotInPool = "not-in-pool"
	// ExplainNotVisible: the target is not served at this release: it is
	// unknown, withdrawn, superseded, expired, quarantined, cites a revoked
	// source, or is filtered out by the type or domain of the request.
	ExplainNotVisible = "not-visible"
)

// ExplainRequest asks why one item does or does not come back for a query.
type ExplainRequest struct {
	Query    string
	Target   string
	Type     string
	Domain   string
	TaskKind string
	Limit    int
}

// SectionTrace is what the ranker saw of one section of the target. The raw
// features are exposed here, and only here: Explain is an operator tool, and
// Search never returns them (KF-34).
type SectionTrace struct {
	SectionID      string  `json:"section_id"`
	HeadingPath    string  `json:"heading_path,omitempty"`
	TermsTotal     int     `json:"terms_total"`
	TermsMatched   int     `json:"terms_matched"`
	SectionMatched int     `json:"section_matched"`
	Coverage       float64 `json:"coverage"`
	ExactSymbols   int     `json:"exact_symbols"`
	Lexical        float64 `json:"lexical"`
	TitleSim       float64 `json:"title_similarity"`
	Eligible       bool    `json:"eligible"`
	Score          float64 `json:"score"`
	// Reason says why an ineligible section was dropped: no-section-match
	// (only the title matched), below-coverage, or no-terms.
	Reason string `json:"reason,omitempty"`
}

// VectorTrace is the target in the vector pool of a fused ranking.
type VectorTrace struct {
	// Ran is false when the mode does not fuse or the vector path was
	// unavailable; Warnings then says why.
	Ran bool `json:"ran"`
	// Rank is the 1-based position of the target's best section in the
	// vector pool, 0 when it is not there.
	Rank   int     `json:"rank,omitempty"`
	Cosine float64 `json:"cosine,omitempty"`
	// BelowMinCosine is set when the target was read but cut by
	// VectorMinCosine.
	BelowMinCosine bool `json:"below_min_cosine,omitempty"`
}

// Explanation is the trace of one query for one target.
type Explanation struct {
	Query          string         `json:"query"`
	Target         string         `json:"target"`
	ReleaseSHA     string         `json:"release_sha"`
	Mode           string         `json:"mode"`
	RankingVersion string         `json:"ranking_version"`
	Verdict        string         `json:"verdict"`
	Limit          int            `json:"limit"`
	Rank           int            `json:"rank,omitempty"`
	PoolSize       int            `json:"pool_size"`
	PoolSaturated  bool           `json:"pool_saturated,omitempty"`
	MinCoverage    float64        `json:"min_coverage"`
	Sections       []SectionTrace `json:"sections,omitempty"`
	Vector         *VectorTrace   `json:"vector,omitempty"`
	// Above names the items ranked immediately ahead of the target, at most
	// three, in rank order, when the target is below the limit.
	Above    []string `json:"above,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// maxTraceSections bounds the sections of the target an explanation lists.
const maxTraceSections = 10

// Explain runs the ranking Search uses for req.Query and reports where
// req.Target was lost, or its rank. It records nothing in the query log, it
// reads exactly what the source may read, and it is meant for an operator or
// an evaluation, not for an agent: it exposes the ranker's raw features.
func (e Engine) Explain(ctx context.Context, src Source, req ExplainRequest) (Explanation, error) {
	sreq, err := SearchRequest{Query: req.Query, Type: req.Type, Limit: req.Limit, Domain: req.Domain, TaskKind: req.TaskKind}.Validate()
	if err != nil {
		return Explanation{}, err
	}
	target := strings.TrimSpace(req.Target)
	if target == "" || len(target) > 1000 {
		return Explanation{}, &InvalidError{Field: "target"}
	}
	cfg := e.config()
	out := Explanation{Query: sreq.Query, Target: target, Mode: string(cfg.Mode), RankingVersion: RankingVersion,
		Limit: sreq.Limit, MinCoverage: cfg.MinCoverage}
	var types []string
	if sreq.Type != "" {
		types = []string{sreq.Type}
	}
	visible, err := e.visible(ctx, src, sreq.Query, types, sreq.Domain, target)
	if err != nil {
		return Explanation{}, err
	}
	if cfg.Mode == ModeLexical {
		return e.explainLexical(ctx, src, sreq, out, visible)
	}
	r, err := e.rank(ctx, src, rankRequest{Query: sreq.Query, Types: types, Domain: sreq.Domain, Task: sreq.TaskKind, trace: true})
	if err != nil {
		return Explanation{}, fmt.Errorf("rank explain: %w", err)
	}
	out.ReleaseSHA, out.Mode, out.Warnings = r.release.SHA, string(r.mode), r.warnings
	out.PoolSize, out.PoolSaturated = len(r.pool), r.saturated
	syms := symbols(sreq.Query)
	for _, h := range r.pool {
		if h.URI != target || len(out.Sections) == maxTraceSections {
			continue
		}
		out.Sections = append(out.Sections, cfg.traceSection(h, syms, sreq.TaskKind, e, r.weights))
	}
	if cfg.Mode == ModeVector || cfg.Mode == ModeHybridRRF {
		vt := &VectorTrace{Ran: r.vectorRan}
		for i, s := range r.vector {
			if s.hit.URI == target {
				vt.Rank, vt.Cosine = i+1, s.vec
				break
			}
		}
		if vt.Rank == 0 {
			for _, s := range r.vectorCut {
				if s.hit.URI == target {
					vt.BelowMinCosine, vt.Cosine = true, s.vec
					break
				}
			}
		}
		out.Vector = vt
	}
	// The item rank is the rank Search gives: the best section of each item,
	// in the final order.
	seen := map[string]bool{}
	var ahead []string
	for _, s := range r.sections {
		if seen[s.hit.URI] {
			continue
		}
		seen[s.hit.URI] = true
		if s.hit.URI == target {
			out.Rank = len(seen)
			break
		}
		ahead = append(ahead, s.hit.URI)
	}
	switch {
	case out.Rank > 0 && out.Rank <= sreq.Limit:
		out.Verdict = ExplainReturned
	case out.Rank > 0:
		out.Verdict = ExplainBelowLimit
		out.Above = ahead[max(0, len(ahead)-3):]
	case len(out.Sections) > 0:
		out.Verdict = ExplainNotEligible
	case visible:
		out.Verdict = ExplainNotInPool
	default:
		out.Verdict = ExplainNotVisible
	}
	return out, nil
}

// explainLexical traces the whole-item full-text search of ModeLexical, which
// has no section features: the target is ranked among at most MaxLimit items.
func (e Engine) explainLexical(ctx context.Context, src Source, sreq SearchRequest, out Explanation, visible bool) (Explanation, error) {
	hits, rel, err := src.Items(ctx, sreq.Query, index.Filter{Type: sreq.Type, Domain: sreq.Domain}, MaxLimit, "")
	if err != nil {
		return Explanation{}, fmt.Errorf("explain items: %w", err)
	}
	out.ReleaseSHA = rel.SHA
	out.PoolSize = len(hits)
	for i, h := range hits {
		if h.URI == out.Target {
			out.Rank = i + 1
			break
		}
	}
	switch {
	case out.Rank > 0 && out.Rank <= sreq.Limit:
		out.Verdict = ExplainReturned
	case out.Rank > 0:
		out.Verdict = ExplainBelowLimit
		for _, h := range hits[max(0, out.Rank-4) : out.Rank-1] {
			out.Above = append(out.Above, h.URI)
		}
	case visible:
		out.Verdict = ExplainNotInPool
	default:
		out.Verdict = ExplainNotVisible
	}
	return out, nil
}

// visible reports whether the target is served to this request at all: the
// same visibility statement and filters, restricted to its URI.
func (e Engine) visible(ctx context.Context, src Source, query string, types []string, domain, target string) (bool, error) {
	pool, err := src.Sections(ctx, index.SectionQuery{Text: query, Types: types, Domain: domain, Pool: 1, Mode: "refs", URIs: []string{target}}, "")
	if err != nil {
		return false, fmt.Errorf("explain visibility: %w", err)
	}
	return slices.ContainsFunc(pool.Hits, func(h index.SectionHit) bool { return h.URI == target }), nil
}

// traceSection reports the features lexicalScore combined for h.
func (c Config) traceSection(h index.SectionHit, syms []string, task string, e Engine, tw termWeights) SectionTrace {
	t := SectionTrace{SectionID: h.SectionID, HeadingPath: h.HeadingPath, TermsTotal: h.TermsTotal, TermsMatched: h.TermsMatched,
		SectionMatched: h.SectionMatched, Lexical: round6(h.Lex), TitleSim: round6(h.TitleSim),
		ExactSymbols: symbolMatches(h.Text+" "+h.HeadingPath+" "+h.Title, syms)}
	if h.TermsTotal > 0 {
		t.Coverage = round6(tw.coverage(h))
	}
	t.Score, t.Eligible = c.lexicalScore(h, syms, task, e.Now, tw)
	if !t.Eligible {
		switch {
		case h.TermsTotal == 0:
			t.Reason = "no-terms"
		case h.SectionMatched == 0:
			t.Reason = "no-section-match"
		default:
			t.Reason = "below-coverage"
		}
	}
	return t
}
