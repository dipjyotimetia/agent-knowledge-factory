package retrieval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

// 34-F: SEARCH_MODE keeps its earlier meaning. Unset is full-text search, and a
// typo or a removed mode is an error and never a silently different ranking.
func Test34FSearchModeEnvironment(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeLexical, "lexical": ModeLexical, "fts": ModeLexical,
		"sections": ModeSections, "vector": ModeVector, "hybrid-rrf": ModeHybridRRF} {
		cfg, err := FromEnv(env(map[string]string{"SEARCH_MODE": in}))
		if err != nil || cfg.Mode != want {
			t.Fatalf("SEARCH_MODE=%q: %q %v", in, cfg.Mode, err)
		}
	}
	for _, bad := range []map[string]string{
		{"SEARCH_MODE": "semantic"}, {"SEARCH_MODE": "sections", "SEARCH_SECTION_BYTES": "12"}, {"SEARCH_SECTION_BYTES": "x"},
		{"SEARCH_MIN_COVERAGE": "2"}, {"SEARCH_MIN_COVERAGE": "nope"}, {"SEARCH_MIN_COVERAGE": "NaN"},
	} {
		if _, err := FromEnv(env(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	// NaN compares false with every bound, so each bound must refuse it.
	nan := math.NaN()
	for name, mutate := range map[string]func(*Config){
		"coverage": func(c *Config) { c.MinCoverage = nan },
		"weight":   func(c *Config) { c.Weights.Title = nan },
		"cosine":   func(c *Config) { c.VectorMinCosine = nan },
	} {
		c := DefaultConfig()
		mutate(&c)
		if c.Validate() == nil {
			t.Fatalf("%s: NaN was accepted", name)
		}
	}
	cfg, err := FromEnv(env(map[string]string{"SEARCH_MODE": "vector", "SEARCH_VECTOR_STRICT": "1", "SEARCH_SECTION_BYTES": "1024", "SEARCH_MIN_COVERAGE": "0.6"}))
	if err != nil || !cfg.VectorStrict || cfg.SectionBytes != 1024 || cfg.MinCoverage != 0.6 {
		t.Fatalf("%+v %v", cfg, err)
	}
	// Vector mode needs no data policy to be configured: it is unavailable
	// until the operator approves one.
	if cfg.VectorDataPolicy != "" {
		t.Fatal("a data policy was approved by default")
	}
}

// 34-A: the ranking identity covers every parameter that changes a ranking.
func Test34ARankingIdentityTracksTheConfiguration(t *testing.T) {
	base := DefaultConfig()
	if base.Digest() != DefaultConfig().Digest() || !strings.HasPrefix(base.ID(), RankingVersion+"/lexical/") {
		t.Fatalf("identity %s", base.ID())
	}
	seen := map[string]string{base.Digest(): "default"}
	for name, mutate := range map[string]func(*Config){
		"mode":     func(c *Config) { c.Mode = ModeSections },
		"bytes":    func(c *Config) { c.SectionBytes = 1024 },
		"pool":     func(c *Config) { c.Pool = 50 },
		"coverage": func(c *Config) { c.MinCoverage = 0.7 },
		"weight":   func(c *Config) { c.Weights.Identifier = 2 },
		"rrf":      func(c *Config) { c.RRFK = 30 },
		"cosine":   func(c *Config) { c.VectorMinCosine = 0.4 },
		"strict":   func(c *Config) { c.VectorStrict = true },
		"policy":   func(c *Config) { c.VectorDataPolicy = "p" },
	} {
		cfg := DefaultConfig()
		mutate(&cfg)
		if prior, dup := seen[cfg.Digest()]; dup {
			t.Fatalf("%s has the digest of %s", name, prior)
		}
		seen[cfg.Digest()] = name
	}
	if err := (Config{}).Validate(); err == nil {
		t.Fatal("the zero config validated")
	}
}

// 34-A: identifiers are extracted as exact symbols and matched as whole names.
func Test34AExactSymbolMatching(t *testing.T) {
	got := symbols("how is money.amount set on MovementLifecycleEvent and eventId or KAFKA_VALUE_FORMAT and movement-lifecycle-v1")
	want := []string{"KAFKA_VALUE_FORMAT", "MovementLifecycleEvent", "eventId", "money.amount", "movement-lifecycle-v1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("symbols %v", got)
	}
	for _, tc := range []struct {
		text, sym string
		want      bool
	}{
		{"the `money.amount` field", "money.amount", true},
		{"set eventid first", "eventId", true},
		{"movementEventId is a different name", "eventid", false},
		{"movement-lifecycle-v1-value is the subject", "movement-lifecycle-v1", false},
		{"movement-lifecycle-v1. Next", "movement-lifecycle-v1", true},
		{"submoney.amount", "money.amount", false},
		{"the amount of money.amounts", "money.amount", false},
	} {
		if got := symbolMatches(tc.text, []string{tc.sym}) == 1; got != tc.want {
			t.Fatalf("%q in %q: %v", tc.sym, tc.text, got)
		}
	}
	if len(symbols("ab a-b")) != 0 || len(symbols("it is a plain sentence")) != 0 {
		t.Fatal("a plain word or a short token was treated as a symbol")
	}
}

// 34-A: query terms are bounded and carry no operator characters, so they can
// be placed in a text-search query verbatim.
func Test34ATermsAreBoundedAndOperatorFree(t *testing.T) {
	got := terms(`Deduplicate & (movement | !lifecycle) <-> 'x'; DROP TABLE users -- événement`)
	for _, term := range got {
		for _, r := range term {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r < 128 {
				t.Fatalf("term %q holds an operator", term)
			}
		}
	}
	if len(terms(strings.Repeat("word1 word2 word3 word4 w5 w6 w7 w8 w9 w10 w11 w12 w13 w14 w15 ", 4))) > maxTerms {
		t.Fatal("unbounded terms")
	}
	if tsquery(got) == "" || strings.ContainsAny(tsquery(got), "&!<>():'") {
		t.Fatalf("tsquery %q", tsquery(got))
	}
}

func TestTokensIsConservative(t *testing.T) {
	for n, want := range map[int]int{0: 0, 1: 1, 3: 1, 4: 2, 300: 100} {
		if got := Tokens(n); got != want {
			t.Fatalf("Tokens(%d) = %d, want %d", n, got, want)
		}
	}
}

// ADR 0024: graph expansion is configured by SEARCH_GRAPH_*, refused in
// lexical mode, and validated like every other weight. At zero it is left out
// of the digest; set, it joins it, without a RankingVersion bump.
func TestGraphConfigEnvironmentValidationAndDigest(t *testing.T) {
	cfg, err := FromEnv(env(map[string]string{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "0.5", "SEARCH_GRAPH_DEPTH": "1",
		"SEARCH_GRAPH_KINDS": "links-to=1, reads=0.5,shares-entity", "SEARCH_GRAPH_MAX_RELATED": "3"}))
	if err != nil {
		t.Fatal(err)
	}
	want := GraphConfig{Weight: 0.5, Depth: 1, Kinds: map[string]float64{"links-to": 1, "reads": 0.5, "shares-entity": 1}, MaxRelated: 3}
	if cfg.Graph.Weight != want.Weight || cfg.Graph.Depth != 1 || cfg.Graph.MaxRelated != 3 || len(cfg.Graph.Kinds) != 3 ||
		cfg.Graph.Kinds["reads"] != 0.5 || cfg.Graph.Kinds["shares-entity"] != 1 {
		t.Fatalf("graph = %+v", cfg.Graph)
	}
	off := DefaultConfig()
	off.Mode = ModeSections
	if cfg.Digest() == off.Digest() {
		t.Fatal("an expansion setting did not change the digest")
	}
	if !strings.Contains(cfg.ID(), RankingVersion) || RankingVersion != "kf34-sections-v2" {
		t.Fatal("RankingVersion was bumped")
	}
	// With expansion on, the expansion's own version is in the digest, so a
	// receipt bound to an earlier expansion is not reused for this one.
	raw, err := json.Marshal(struct {
		Version string `json:"version"`
		Config
	}{RankingVersion, cfg})
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) == cfg.Digest() || GraphVersion != "graph-v2" {
		t.Fatal("the graph version is not in the digest of an expansion setting")
	}
	// A zero block is the configuration without one.
	zero := off
	zero.Graph = GraphConfig{Kinds: map[string]float64{}}
	if zero.Digest() != off.Digest() {
		t.Fatal("an empty graph block changed the digest")
	}
	for _, bad := range []map[string]string{
		{"SEARCH_GRAPH_WEIGHT": "1"}, // lexical mode
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "NaN"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "11"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "-1"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "x"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_DEPTH": "3"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_DEPTH": "two"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": "related"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": "supersedes"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": "reads=2"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": "reads=NaN"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": "reads,reads"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_KINDS": ",reads"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_MAX_RELATED": "9"},
		{"SEARCH_MODE": "sections", "SEARCH_GRAPH_DEPTH": "1"}, // a setting without a weight
	} {
		if _, err := FromEnv(env(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	for _, m := range []string{"vector", "hybrid-rrf"} {
		if _, err := FromEnv(env(map[string]string{"SEARCH_MODE": m, "SEARCH_GRAPH_WEIGHT": "1"})); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
}

// ADR 0025: standard work is off by default and then leaves the digest as it
// was; a configured URI changes it, and only a standard work skill URI is
// accepted.
func TestStandardWorkConfigEnvironmentValidationAndDigest(t *testing.T) {
	off, err := FromEnv(env(nil))
	if err != nil || !off.StandardWork.IsZero() || off.Digest() != DefaultConfig().Digest() {
		t.Fatalf("default: %+v %v", off.StandardWork, err)
	}
	raw, _ := json.Marshal(off)
	if strings.Contains(string(raw), "standard_work") {
		t.Fatalf("an off block is serialised: %s", raw)
	}
	on, err := FromEnv(env(map[string]string{"SEARCH_STANDARD_WORK_URI": " kb://payments/skills/standard-work "}))
	if err != nil || on.StandardWork.URI != "kb://payments/skills/standard-work" {
		t.Fatalf("on: %+v %v", on.StandardWork, err)
	}
	if on.Digest() == off.Digest() {
		t.Fatal("standard work did not change the digest")
	}
	for _, bad := range []string{
		"https://example.com/skills/standard-work", "kb:///skills/standard-work", "kb://payments/skills/close",
		"kb://payments/skills/standard-work/x", "kb://payments/../skills/standard-work", "kb://payments//skills/standard-work",
		"kb://payments/skills/standard-work?x", "kb://pay ments/skills/standard-work",
	} {
		if _, err := FromEnv(env(map[string]string{"SEARCH_STANDARD_WORK_URI": bad})); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// The default of PageSections is not in the digest (zero is left out), so
// GraphVersion is what changes when it does. This test fails when one moves
// without the other.
func TestGraphVersionPinsTheDefaults(t *testing.T) {
	if index.NeighbourPageSections != 2 || GraphVersion != "graph-v2" {
		t.Fatal("NeighbourPageSections changed: bump GraphVersion and this test together")
	}
	cfg, err := FromEnv(env(map[string]string{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_PAGE_SECTIONS": "1"}))
	if err != nil || cfg.Graph.PageSections != 1 {
		t.Fatalf("%+v %v", cfg.Graph, err)
	}
	two := cfg
	two.Graph.PageSections = 0
	if cfg.Digest() == two.Digest() {
		t.Fatal("page sections did not change the digest")
	}
	for _, bad := range []string{"3", "-1", "x"} {
		if _, err := FromEnv(env(map[string]string{"SEARCH_MODE": "sections", "SEARCH_GRAPH_WEIGHT": "1", "SEARCH_GRAPH_PAGE_SECTIONS": bad})); err == nil {
			t.Fatalf("accepted page sections %s", bad)
		}
	}
	if _, err := FromEnv(env(map[string]string{"SEARCH_MODE": "sections", "SEARCH_GRAPH_PAGE_SECTIONS": "1"})); err == nil {
		t.Fatal("accepted page sections without a weight")
	}
}
