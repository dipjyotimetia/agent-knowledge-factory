package retrieval

import (
	"math"
	"strings"
	"testing"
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
	// The hashed-token rerank was removed. Its names fail at startup, name the
	// replacements and are never aliased to another ranking.
	for _, removed := range []string{"hybrid", "HYBRID", "hashed-token"} {
		_, err := FromEnv(env(map[string]string{"SEARCH_MODE": removed}))
		if err == nil || !strings.Contains(err.Error(), "removed") || !strings.Contains(err.Error(), "sections") || !strings.Contains(err.Error(), "hybrid-rrf") {
			t.Fatalf("SEARCH_MODE=%s: %v", removed, err)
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
