package retrieval

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Engine ranks and assembles. The zero Engine is not usable: construct it with
// a validated Config. It holds no state between calls and no cache, so a read
// never outlives the revocation that should have ended it.
type Engine struct {
	Config Config
	// Embedder is optional and used only by ModeVector.
	Embedder Embedder
	// Now is the clock of the freshness signal. Nil is time.Now. It is read
	// only when Weights.Freshness is above 0.
	Now func() time.Time
}

// NewEngine validates cfg.
func NewEngine(cfg Config, embedder Embedder) (Engine, error) {
	if err := cfg.Validate(); err != nil {
		return Engine{}, err
	}
	return Engine{Config: cfg, Embedder: embedder}, nil
}

func (e Engine) config() Config {
	if e.Config.Mode == "" {
		return DefaultConfig()
	}
	return e.Config
}

// section is a candidate with its final, comparable score.
type section struct {
	hit   index.SectionHit
	score float64
	vec   float64
}

// ranking is the ordered, eligible sections of one query and what the query
// learned about its own release.
type ranking struct {
	release   index.ReleaseInfo
	sections  []section
	mode      Mode
	warnings  []string
	conflicts []index.Conflict
	saturated bool
	query     index.SectionQuery
	// syms are the exact symbols the sections were scored with.
	syms []string
	// The fields below are filled only for a traced rank (Explain): the
	// whole pool as read, and the vector pool before and after its cut.
	pool      []index.SectionHit
	vectorRan bool
	vector    []section
	vectorCut []section
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// lexicalScore combines a section's features. Raw database ranks are inputs to
// this sum and are never returned to a caller.
func (c Config) lexicalScore(h index.SectionHit, syms []string, task string, now func() time.Time) (score float64, eligible bool) {
	coverage := termCoverage(h)
	enough := coverage >= c.MinCoverage
	exact := symbolMatches(nameText(h), syms)
	switch {
	case exact > 0:
		eligible = true
	case h.TermsTotal > 0 && h.SectionMatched > 0 && enough:
		eligible = true
	}
	if !eligible {
		return 0, false
	}
	w := c.Weights
	score = w.Lexical*h.Lex + w.Title*h.TitleSim + w.Coverage*coverage
	if n := len(syms); n > 0 {
		score += w.Identifier * float64(exact) / float64(min(n, 3))
	}
	if task != "" && ((task == TaskProcedure && h.ItemType == TypeSkill) || (task == TaskDataAccess && h.ItemType == TypeDataAccess)) {
		score += w.TaskKind
	}
	// Freshness and authority only reorder sections that are already
	// eligible, and add nothing at their default weight of 0.
	if w.Freshness > 0 {
		score += w.Freshness * freshness(h.LastReviewed, now)
	}
	if w.Authority > 0 {
		score += w.Authority * authority(h.TrustTier)
	}
	return round6(score), true
}

// nameText is the text exact symbols are matched in: the section, its
// heading path, the item's title and its aliases, one per line.
func nameText(h index.SectionHit) string {
	return h.Text + " " + h.HeadingPath + " " + h.Title + "\n" + strings.Join(h.Aliases, "\n")
}

// aliasQuery reports whether the whole query is an alias of an item in the
// pool. Such a query is a name, and is matched as one exact symbol.
func aliasQuery(query string, hits []index.SectionHit) bool {
	q := strings.Join(strings.Fields(query), " ")
	for _, h := range hits {
		for _, a := range h.Aliases {
			if strings.EqualFold(strings.Join(strings.Fields(a), " "), q) {
				return true
			}
		}
	}
	return false
}

// termCoverage is the share of the query's terms the section's item holds.
func termCoverage(h index.SectionHit) float64 {
	if h.TermsTotal == 0 {
		return 0
	}
	return float64(h.TermsMatched) / float64(h.TermsTotal)
}

// freshness is 1/(1+days/90) since the newest human review, and 0 when no
// review is recorded or the date does not parse. A review dated in the future
// counts as today.
func freshness(lastReviewed string, now func() time.Time) float64 {
	if lastReviewed == "" {
		return 0
	}
	at, err := time.Parse(time.RFC3339, lastReviewed)
	if err != nil {
		return 0
	}
	t := time.Now()
	if now != nil {
		t = now()
	}
	days := max(t.Sub(at).Hours()/24, 0)
	return 1 / (1 + days/90)
}

// authority maps the trust tier the index recorded for an item.
func authority(tier string) float64 {
	switch tier {
	case "human-reviewed":
		return 1
	case "machine-confirmed":
		return 0.5
	default:
		return 0
	}
}

// compareSections orders sections as less does, for slices.SortStableFunc.
func compareSections(a, b section) int {
	switch {
	case less(a, b):
		return -1
	case less(b, a):
		return 1
	}
	return 0
}

func less(a, b section) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.hit.URI != b.hit.URI {
		return a.hit.URI < b.hit.URI
	}
	return a.hit.Ordinal < b.hit.Ordinal
}

// rankRequest is what Search and Context pass to rank, named so that the
// adjacent strings cannot be transposed at a call site.
type rankRequest struct {
	Query   string
	Types   []string
	Domain  string
	Task    string
	Session string
	// trace keeps the pool and the vector lists on the ranking, for Explain.
	trace bool
}

// rank is the shared ranking of Search and Context. The same code runs for a
// candidate, a pinned baseline and the active release.
func (e Engine) rank(ctx context.Context, src Source, req rankRequest) (ranking, error) {
	query, types, domain, task, session := req.Query, req.Types, req.Domain, req.Task, req.Session
	cfg := e.config()
	ts := terms(query)
	syms := symbols(query)
	sq := index.SectionQuery{
		Text: query, Tsquery: tsquery(ts), Terms: ts, Idents: syms, Types: types, Domain: domain, Pool: cfg.Pool,
		// A query that holds a secret is never executed or sent anywhere. The
		// availability and session rules still apply to it.
		Probe: policy.Redact(query) == "[redacted]",
	}
	pool, err := src.Sections(ctx, sq, session)
	if err != nil {
		return ranking{}, err
	}
	out := ranking{release: pool.Release, mode: ModeSections, conflicts: pool.Conflicts, saturated: pool.Saturated, query: sq}
	if req.trace {
		out.pool = pool.Hits
	}
	if aliasQuery(query, pool.Hits) && !slices.Contains(syms, query) {
		syms = append(syms, strings.Join(strings.Fields(query), " "))
	}
	out.syms = syms
	lexical := make([]section, 0, len(pool.Hits))
	for _, h := range pool.Hits {
		if score, ok := cfg.lexicalScore(h, syms, task, e.Now); ok {
			lexical = append(lexical, section{hit: h, score: score})
		}
	}
	slices.SortStableFunc(lexical, compareSections)
	out.sections = lexical
	if pool.Saturated {
		out.warnings = append(out.warnings, "candidate-pool-capped")
	}
	if sq.Probe {
		out.warnings = append(out.warnings, "query-withheld")
		return out, nil
	}
	if cfg.Mode != ModeVector && cfg.Mode != ModeHybridRRF {
		return out, nil
	}
	var vt *vectorTrace
	if req.trace {
		vt = &vectorTrace{}
	}
	fused, warnings, err := e.fuse(ctx, src, sq, query, session, pool.Release, lexical, vt)
	if err != nil {
		return ranking{}, err
	}
	if vt != nil {
		out.vectorRan, out.vector, out.vectorCut = fused != nil, vt.kept, vt.cut
	}
	out.warnings = append(out.warnings, warnings...)
	if fused != nil {
		out.sections = fused
		out.mode = cfg.Mode
	}
	return out, nil
}

// itemHits keeps the best section of each item, in rank order, and returns at
// most limit of them as search hits.
func itemHits(sections []section, limit int) []index.Hit {
	seen := map[string]bool{}
	hits := make([]index.Hit, 0, min(limit, len(sections)))
	for _, s := range sections {
		if seen[s.hit.URI] {
			continue
		}
		seen[s.hit.URI] = true
		h := s.hit.Hit
		h.SectionID = s.hit.SectionID
		h.HeadingPath = s.hit.HeadingPath
		h.Snippet = clipSnippet(s.hit.Text)
		h.Rank = len(hits) + 1
		hits = append(hits, h)
		if len(hits) == limit {
			break
		}
	}
	return hits
}

func clipSnippet(text string) string {
	runes := []rune(text)
	if len(runes) <= 280 {
		return text
	}
	return string(runes[:280])
}

// Search answers knowledge_search. In ModeLexical the results are exactly
// those of the whole-item search, with ranks and release fields added. ModeSections and ModeVector return the best section of each
// item.
func (e Engine) Search(ctx context.Context, src Source, req SearchRequest) (SearchResponse, error) {
	req, err := req.Validate()
	if err != nil {
		return SearchResponse{}, err
	}
	cfg := e.config()
	resp := SearchResponse{PolicyVersion: src.PolicyVersion(), RankingVersion: RankingVersion, Mode: string(cfg.Mode), Results: []index.Hit{}}
	if cfg.Mode == ModeLexical {
		hits, rel, err := src.Items(ctx, req.Query, index.Filter{Type: req.Type, Domain: req.Domain}, req.Limit, req.ReleaseSessionID)
		if err != nil {
			return SearchResponse{}, fmt.Errorf("search items: %w", err)
		}
		for i := range hits {
			hits[i].Rank = i + 1
		}
		resp.fill(rel)
		resp.Results = hits
		return resp, nil
	}
	var types []string
	if req.Type != "" {
		types = []string{req.Type}
	}
	r, err := e.rank(ctx, src, rankRequest{Query: req.Query, Types: types, Domain: req.Domain, Task: req.TaskKind, Session: req.ReleaseSessionID})
	if err != nil {
		return SearchResponse{}, fmt.Errorf("rank search: %w", err)
	}
	resp.fill(r.release)
	resp.Mode = string(r.mode)
	resp.Warnings = r.warnings
	resp.Results = itemHits(r.sections, req.Limit)
	uris := make([]string, 0, len(resp.Results))
	for _, h := range resp.Results {
		uris = append(uris, h.URI)
	}
	if err := src.Record(ctx, index.ReadLog{Operation: "search", Query: req.Query, Count: len(resp.Results), URIs: uris}); err != nil {
		return SearchResponse{}, fmt.Errorf("record search: %w", err)
	}
	return resp, nil
}

func (r *SearchResponse) fill(rel index.ReleaseInfo) {
	r.ReleaseSHA, r.ReleaseID, r.ReleaseSessionID = rel.SHA, rel.ID, rel.SessionID
}
