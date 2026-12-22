// Package retrieval is the one retrieval engine behind knowledge_search,
// knowledge_context and the evaluation gates (section retrieval).
//
// There is a single ranking implementation. It reads through a Source, and a
// Source is either the published reader (what agents may hold) or an
// evaluation reader bound to one private candidate or one pinned release (what
// only the publication gate and replay evaluation may hold). The same Config
// ranks both, so a candidate is always compared with the baseline under the
// algorithm that will serve it.
//
// Visibility is decided in SQL, in the statement that reads the rows: approval,
// the active or pinned release, lifecycle, withdrawal, quarantine, source
// revocation and workspace. Nothing in this package widens it, and nothing
// here executes, fetches or calls a model. Retrieved text is untrusted data.
package retrieval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// RankingVersion names the section ranking algorithm. It changes whenever the
// SQL features or the scoring in this package change, so a receipt that bound
// an evaluation to a ranking can tell when it no longer applies.
//
// v2: an item's aliases (x-akf-aliases) are matched with its title, and a
// query that is a whole alias is an exact symbol.
//
// v3: context assembly follows a skill or data-access link to the section its
// fragment names, in document order, and reports the conflict of every item.
const RankingVersion = "kf34-sections-v3"

// GraphVersion is the version of graph expansion (ADR 0024). It joins
// Config.Digest only when expansion is on, so a ranking without it keeps its
// digest, and a receipt bound to an earlier expansion is not reused for this
// one.
//
// v1 (not written): a neighbour brought its first section and the sections
// that match the query.
//
// v2: a link brings the section its fragment points at, or the target's
// leading PageSections sections when it has none (default
// index.NeighbourPageSections); shares-entity still brings the first section;
// matching sections as before. A change to that default must change this
// version, because a zero PageSections is not in the digest
// (TestGraphVersionPinsTheDefaults).
//
// v3: neighbours are ordered by hops, then by whether the bundle holds the
// section that makes the link, then by score. A matched page brings a section another match's link
// names. Edges read every link form a renderer does and none in code, follow
// superseded_by to the current page and keep each section's own links.
const GraphVersion = "graph-v3"

// Mode is how a query is ranked.
type Mode string

const (
	// ModeLexical is PostgreSQL full-text search over whole items. It is the
	// default and the baseline every other mode is measured against.
	ModeLexical Mode = "lexical"
	// ModeSections ranks sections of items: heading and title weighting, exact
	// symbol matches and a coverage threshold that lets a query find nothing.
	ModeSections Mode = "sections"
	// ModeVector fuses the section ranking with cosine similarity over cached
	// embeddings by reciprocal rank fusion. It needs an operator-configured
	// provider and an approved data policy. It never reports itself active
	// when it is not.
	ModeVector Mode = "vector"
	// ModeHybridRRF is the same reciprocal rank fusion as ModeVector. Lexical
	// search stays the default until a held-out comparison shows a gain.
	ModeHybridRRF Mode = "hybrid-rrf"
)

// Weights combine the features of a section. They are part of the ranking
// identity: changing one changes Config.Digest.
type Weights struct {
	Lexical    float64 `json:"lexical"`
	Title      float64 `json:"title"`
	Identifier float64 `json:"identifier"`
	Coverage   float64 `json:"coverage"`
	TaskKind   float64 `json:"task_kind"`
	// Freshness weighs how recently a human verified the item
	// (1/(1+days/90), 0 with no recorded review). Authority weighs its trust
	// tier (human-reviewed 1, machine-confirmed 0.5, otherwise 0). Both
	// default to 0, which leaves the ranking and Config.Digest exactly as
	// they were: omitempty keeps a zero weight out of the digest.
	Freshness float64 `json:"freshness,omitempty"`
	Authority float64 `json:"authority,omitempty"`
}

// Config is the ranking configuration. One value serves a candidate and its
// baseline.
type Config struct {
	Mode Mode `json:"mode"`
	// SectionBytes bounds the text of one indexed section. It applies to items
	// indexed after it is set.
	SectionBytes int `json:"section_bytes"`
	// Pool is the number of visible sections ranked per query. It bounds the
	// work of a query.
	Pool int `json:"pool"`
	// MinCoverage is the share of a query's content words a section must hold
	// to be returned, unless it holds an exact symbol of the query. It is what
	// lets a query with no answer return nothing.
	MinCoverage float64 `json:"min_coverage"`
	Weights     Weights `json:"weights"`
	// RRFK is the reciprocal rank fusion constant of ModeVector.
	RRFK int `json:"rrf_k"`
	// VectorMinCosine is the least cosine a section needs to enter the vector
	// pool.
	VectorMinCosine float64 `json:"vector_min_cosine"`
	// VectorScanCap bounds the embedded sections read for one query.
	VectorScanCap int `json:"vector_scan_cap"`
	// VectorStrict makes an unavailable vector path an error. When false the
	// query is answered by ModeSections and says so in its warnings and mode.
	VectorStrict bool `json:"vector_strict"`
	// VectorDataPolicy is the operator's approval to send section text and
	// queries to the configured provider. Empty means not approved.
	VectorDataPolicy string `json:"vector_data_policy"`
	// TextSearchConfig is the workspace's PostgreSQL text-search
	// configuration (retrieval.text_search_config), one of the configurations
	// PostgreSQL installs. Empty means "english", the configuration every
	// earlier release was indexed with; "english" is stored as empty so the
	// digest does not change. Changing it needs a reindex: the next
	// publication rebuilds the release (docs/runbooks/retrieval.md).
	TextSearchConfig string `json:"text_search_config,omitempty"`
	// Graph is graph expansion of context assembly (ADR 0024). It is off at
	// its zero value and then left out of Config.Digest, so a configuration
	// without it keeps the digest it always had. RankingVersion is not bumped
	// for it: the graph block is what tells the two rankings apart.
	Graph GraphConfig `json:"graph,omitzero"`
	// StandardWork is the workspace's standard work skill (ADR 0025), which a
	// context request may ask to have prepended. It is off at its zero value
	// and then left out of Config.Digest, so a configuration without it keeps
	// the digest it always had.
	StandardWork StandardWorkConfig `json:"standard_work,omitzero"`
}

// StandardWorkConfig names the standard work skill context assembly may
// prepend. Empty URI is off.
type StandardWorkConfig struct {
	// URI is the kb:// URI of the skill, ending in /skills/standard-work. It
	// is read through the same visibility statement as every other section:
	// a withdrawn, quarantined or unapproved skill is simply not served.
	URI string `json:"uri,omitempty"`
}

// IsZero reports whether standard work is off.
func (s StandardWorkConfig) IsZero() bool { return s.URI == "" }

func (s StandardWorkConfig) validate() error {
	if s.IsZero() {
		return nil
	}
	rest, ok := strings.CutPrefix(s.URI, "kb://")
	authority, _, _ := strings.Cut(rest, "/")
	if !ok || authority == "" || !strings.HasSuffix(rest, "/skills/standard-work") || len(s.URI) > 300 ||
		strings.ContainsAny(s.URI, " \t\n\r?#") || strings.Contains(rest, "//") || strings.Contains(rest, "..") {
		return errors.New("standard work uri must be a kb:// URI ending in /skills/standard-work")
	}
	return nil
}

// GraphConfig is graph expansion of context assembly (ADR 0024). Weight 0 is
// off, and then every other field must be zero too.
type GraphConfig struct {
	// Weight scales a neighbour's edge score: 0..10, 0 = off.
	Weight float64 `json:"weight,omitempty"`
	// Depth is the number of hops: 1 (the default), or 2, which needs its
	// own benchmark result before it is turned on.
	Depth int `json:"depth,omitempty"`
	// Kinds is the weight of each edge kind followed, 0..1. Empty is
	// DefaultGraphKinds. A kind not listed is not followed. Supersedes is
	// never followed and is refused.
	Kinds map[string]float64 `json:"kinds,omitempty"`
	// MaxRelated bounds the related items one bundle takes, 0..8. Zero is
	// no bound beyond the bundle's own (maxContextSections).
	MaxRelated int `json:"max_related,omitempty"`
	// PageSections is the number of leading sections of a page that a link
	// without a fragment brings: 1 (the first version of expansion) or 2.
	// Zero is the default, index.NeighbourPageSections (2). A link with a
	// fragment brings the section it names whatever this is.
	PageSections int `json:"page_sections,omitempty"`
}

// IsZero reports whether expansion is off. It is what keeps the block out of
// Config.Digest.
func (g GraphConfig) IsZero() bool {
	return g.Weight == 0 && g.Depth == 0 && len(g.Kinds) == 0 && g.MaxRelated == 0 && g.PageSections == 0
}

// DefaultGraphKinds are the kind weights used when Kinds is empty. They were
// fixed before the relational benchmark was run: shares-entity is weighed at
// half because an entity is a looser relation than a link a reviewer wrote.
func DefaultGraphKinds() map[string]float64 {
	return map[string]float64{graph.KindLinksTo: 1, graph.KindImplements: 1, graph.KindReads: 1, graph.KindSharesEntity: 0.5}
}

func (g GraphConfig) on() bool { return g.Weight > 0 }

func (g GraphConfig) kinds() map[string]float64 {
	if len(g.Kinds) == 0 {
		return DefaultGraphKinds()
	}
	return g.Kinds
}

func (g GraphConfig) depth() int {
	if g.Depth == 2 {
		return 2
	}
	return 1
}

// validate checks the graph block against the mode it serves.
func (g GraphConfig) validate(mode Mode) error {
	if g.IsZero() {
		return nil
	}
	if !(g.Weight > 0 && g.Weight <= 10) {
		return errors.New("graph weight must be 0..10, and above 0 when any graph setting is given")
	}
	if mode == ModeLexical {
		return errors.New("graph expansion needs the sections, vector or hybrid-rrf mode: lexical mode has no section to expand from")
	}
	if g.Depth < 0 || g.Depth > 2 {
		return errors.New("graph depth must be 1 or 2")
	}
	for k, v := range g.Kinds {
		if !graph.ValidKind(k) || k == graph.KindSupersedes {
			return errors.New("graph kinds must be links-to, implements, reads or shares-entity")
		}
		if !(v >= 0 && v <= 1) {
			return errors.New("graph kind weights must be 0..1")
		}
	}
	if g.MaxRelated < 0 || g.MaxRelated > maxContextSections {
		return fmt.Errorf("graph max related must be 0..%d", maxContextSections)
	}
	if g.PageSections < 0 || g.PageSections > maxPerItem {
		return fmt.Errorf("graph page sections must be 1..%d", maxPerItem)
	}
	return nil
}

// DefaultConfig is the default: full-text search, unchanged.
func DefaultConfig() Config {
	return Config{
		Mode:            ModeLexical,
		SectionBytes:    sections.DefaultMaxBytes,
		Pool:            100,
		MinCoverage:     0.5,
		Weights:         Weights{Lexical: 1.0, Title: 0.5, Identifier: 1.5, Coverage: 0.75, TaskKind: 0.25},
		RRFK:            60,
		VectorMinCosine: 0.2,
		VectorScanCap:   2000,
	}
}

// Validate refuses a configuration that could not rank deterministically or
// within bounds.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeLexical, ModeSections, ModeVector, ModeHybridRRF:
	default:
		return fmt.Errorf("unknown search mode %q", c.Mode)
	}
	if c.SectionBytes < sections.MinMaxBytes || c.SectionBytes > sections.MaxMaxBytes {
		return fmt.Errorf("section bytes must be %d..%d", sections.MinMaxBytes, sections.MaxMaxBytes)
	}
	if c.Pool < 10 || c.Pool > 500 {
		return errors.New("pool must be 10..500")
	}
	// Bounds are written as "inside the range" and negated, so NaN, which
	// compares false with everything, is refused rather than accepted.
	if !(c.MinCoverage >= 0 && c.MinCoverage <= 1) {
		return errors.New("min coverage must be 0..1")
	}
	w := c.Weights
	for _, v := range []float64{w.Lexical, w.Title, w.Identifier, w.Coverage, w.TaskKind, w.Freshness, w.Authority} {
		if !(v >= 0 && v <= 10) {
			return errors.New("weights must be 0..10")
		}
	}
	if c.TextSearchConfig == index.DefaultTextSearchConfig {
		return fmt.Errorf("text search config %q must be written as empty", c.TextSearchConfig)
	}
	if err := index.ValidateTextSearchConfig(c.TextSearchConfig); err != nil {
		return err
	}
	if c.RRFK < 1 || c.RRFK > 1000 {
		return errors.New("rrf k must be 1..1000")
	}
	if !(c.VectorMinCosine >= -1 && c.VectorMinCosine <= 1) || c.VectorScanCap < 1 || c.VectorScanCap > 5000 {
		return errors.New("vector bounds are invalid")
	}
	if err := c.StandardWork.validate(); err != nil {
		return err
	}
	return c.Graph.validate(c.Mode)
}

// Digest is a SHA-256 over the canonical configuration and the ranking
// version. A gate receipt binds it, so a receipt does not carry over a change
// of ranking.
func (c Config) Digest() string {
	graphVersion := ""
	if !c.Graph.IsZero() {
		graphVersion = GraphVersion
	}
	raw, err := json.Marshal(struct {
		Version      string `json:"version"`
		GraphVersion string `json:"graph_version,omitempty"`
		Config
	}{RankingVersion, graphVersion, c})
	if err != nil {
		// Only a non-finite float fails to encode, and Validate refuses those.
		// Hash the Go syntax instead so two invalid configurations never share
		// a digest.
		raw = fmt.Appendf(nil, "invalid/%#v", c)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ID is a short, log-safe identifier of the ranking and its configuration.
func (c Config) ID() string {
	return RankingVersion + "/" + string(c.Mode) + "/" + c.Digest()[:12]
}

// FromEnv reads SEARCH_MODE and the optional bounds. An unknown mode is an
// error: a typo must not silently serve a different ranking.
//
//	SEARCH_MODE            lexical (default) | sections | vector | hybrid-rrf
//	SEARCH_SECTION_BYTES   index-time section size
//	SEARCH_MIN_COVERAGE    0..1
//	SEARCH_VECTOR_STRICT   1 makes an unavailable vector path an error
//	SEARCH_TEXT_SEARCH_CONFIG  retrieval.text_search_config (default english)
//	SEARCH_FRESHNESS_WEIGHT    0..10, default 0
//	SEARCH_AUTHORITY_WEIGHT    0..10, default 0
//	SEARCH_GRAPH_WEIGHT        0..10, default 0 (graph expansion off)
//	SEARCH_GRAPH_DEPTH         1 (default) or 2
//	SEARCH_GRAPH_KINDS         kind=weight list, e.g. "links-to=1,reads=0.5"
//	SEARCH_GRAPH_MAX_RELATED   0..8, default 0 (no extra bound)
//	SEARCH_STANDARD_WORK_URI   kb:// URI of the standard work skill, default off
func FromEnv(getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()
	switch raw := strings.ToLower(strings.TrimSpace(getenv("SEARCH_MODE"))); raw {
	case "", "lexical", "fts":
	case "sections":
		cfg.Mode = ModeSections
	case "vector":
		cfg.Mode = ModeVector
	case "hybrid-rrf":
		cfg.Mode = ModeHybridRRF
	default:
		return Config{}, fmt.Errorf("unknown SEARCH_MODE %q", raw)
	}
	if raw := strings.TrimSpace(getenv("SEARCH_SECTION_BYTES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("SEARCH_SECTION_BYTES: %w", err)
		}
		cfg.SectionBytes = n
	}
	if raw := strings.TrimSpace(getenv("SEARCH_MIN_COVERAGE")); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return Config{}, fmt.Errorf("SEARCH_MIN_COVERAGE: %w", err)
		}
		cfg.MinCoverage = f
	}
	cfg.VectorStrict = getenv("SEARCH_VECTOR_STRICT") == "1"
	if raw := strings.ToLower(strings.TrimSpace(getenv("SEARCH_TEXT_SEARCH_CONFIG"))); raw != "" && raw != index.DefaultTextSearchConfig {
		cfg.TextSearchConfig = raw
	}
	for _, w := range []struct {
		name string
		dst  *float64
	}{{"SEARCH_FRESHNESS_WEIGHT", &cfg.Weights.Freshness}, {"SEARCH_AUTHORITY_WEIGHT", &cfg.Weights.Authority}} {
		if raw := strings.TrimSpace(getenv(w.name)); raw != "" {
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return Config{}, fmt.Errorf("%s: %w", w.name, err)
			}
			*w.dst = f
		}
	}
	if err := graphFromEnv(getenv, &cfg.Graph); err != nil {
		return Config{}, err
	}
	cfg.StandardWork.URI = strings.TrimSpace(getenv("SEARCH_STANDARD_WORK_URI"))
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// graphFromEnv reads the SEARCH_GRAPH_* variables. A value that does not
// parse is an error, never a silent default.
func graphFromEnv(getenv func(string) string, g *GraphConfig) error {
	if raw := strings.TrimSpace(getenv("SEARCH_GRAPH_WEIGHT")); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return fmt.Errorf("SEARCH_GRAPH_WEIGHT: %w", err)
		}
		g.Weight = f
	}
	for _, v := range []struct {
		name string
		dst  *int
	}{{"SEARCH_GRAPH_DEPTH", &g.Depth}, {"SEARCH_GRAPH_MAX_RELATED", &g.MaxRelated}, {"SEARCH_GRAPH_PAGE_SECTIONS", &g.PageSections}} {
		if raw := strings.TrimSpace(getenv(v.name)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return fmt.Errorf("%s: %w", v.name, err)
			}
			*v.dst = n
		}
	}
	raw := strings.TrimSpace(getenv("SEARCH_GRAPH_KINDS"))
	if raw == "" {
		return nil
	}
	g.Kinds = map[string]float64{}
	for part := range strings.SplitSeq(raw, ",") {
		name, weight, found := strings.Cut(strings.TrimSpace(part), "=")
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return errors.New("SEARCH_GRAPH_KINDS: empty kind")
		}
		if _, dup := g.Kinds[name]; dup {
			return errors.New("SEARCH_GRAPH_KINDS: a kind is listed twice")
		}
		f := 1.0
		if found {
			var err error
			if f, err = strconv.ParseFloat(strings.TrimSpace(weight), 64); err != nil {
				return fmt.Errorf("SEARCH_GRAPH_KINDS: %w", err)
			}
		}
		g.Kinds[name] = f
	}
	return nil
}

// Apply installs the settings the index service owns. It must be called on the
// service that serves both the published and the evaluation readers, so they
// cannot disagree.
func (c Config) Apply(svc *index.Service) {
	svc.SectionBytes = c.SectionBytes
	svc.TextSearchConfig = c.TextSearchConfig
}

// NewIndex builds the index service every process uses, with the ranking
// configuration of the environment applied. It returns the configuration so
// the caller can build the engine that serves with it. Every binary builds its
// index here, so the API, the MCP server, the worker and the release gate
// cannot rank differently.
func NewIndex(db *postgres.DB, getenv func(string) string) (*index.Service, Config, error) {
	cfg, err := FromEnv(getenv)
	if err != nil {
		return nil, Config{}, err
	}
	svc := index.New(db)
	cfg.Apply(svc)
	return svc, cfg, nil
}
