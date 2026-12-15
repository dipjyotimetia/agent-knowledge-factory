package retrieval

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// The default configuration's identity does not change with the new optional
// settings: a zero freshness or authority weight and the default text-search
// configuration are not part of the digest, so receipts bound before them
// still apply.
func TestNewRankingSettingsDefaultOutOfDigest(t *testing.T) {
	raw, err := json.Marshal(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"freshness", "authority", "text_search_config"} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("default config serialises %q: %s", key, raw)
		}
	}
	base := DefaultConfig().Digest()
	cfg, err := FromEnv(env(map[string]string{"SEARCH_TEXT_SEARCH_CONFIG": "English", "SEARCH_FRESHNESS_WEIGHT": "0", "SEARCH_AUTHORITY_WEIGHT": "0"}))
	if err != nil || cfg.Digest() != base || cfg.TextSearchConfig != "" {
		t.Fatalf("explicit defaults changed the ranking identity: %+v %v", cfg, err)
	}
	set, err := FromEnv(env(map[string]string{"SEARCH_TEXT_SEARCH_CONFIG": "simple", "SEARCH_FRESHNESS_WEIGHT": "0.5", "SEARCH_AUTHORITY_WEIGHT": "0.25"}))
	if err != nil || set.TextSearchConfig != "simple" || set.Weights.Freshness != 0.5 || set.Weights.Authority != 0.25 || set.Digest() == base {
		t.Fatalf("settings not applied or not bound: %+v %v", set, err)
	}
	svc := &index.Service{}
	set.Apply(svc)
	if svc.TextSearchConfig != "simple" {
		t.Fatal("the text-search configuration was not applied to the index service")
	}
	for _, bad := range []map[string]string{
		{"SEARCH_TEXT_SEARCH_CONFIG": "klingon"}, {"SEARCH_TEXT_SEARCH_CONFIG": "english'; drop table x; --"},
		{"SEARCH_FRESHNESS_WEIGHT": "11"}, {"SEARCH_AUTHORITY_WEIGHT": "-1"}, {"SEARCH_FRESHNESS_WEIGHT": "NaN"}, {"SEARCH_AUTHORITY_WEIGHT": "x"},
	} {
		if _, err := FromEnv(env(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	c := DefaultConfig()
	c.TextSearchConfig = "english"
	if c.Validate() == nil {
		t.Fatal("the default configuration spelled out was accepted, so the digest would depend on spelling")
	}
}

// Freshness and authority add nothing at weight 0, and at a positive weight
// they only reorder sections that are already eligible.
func TestFreshnessAndAuthorityWeights(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	hit := func(reviewed, tier string, matched int) index.SectionHit {
		h := index.SectionHit{Lex: 0.1, TermsTotal: 2, TermsMatched: matched, SectionMatched: matched}
		h.LastReviewed, h.TrustTier = reviewed, tier
		return h
	}
	fresh := hit(now.Add(-24*time.Hour).Format(time.RFC3339), "human-reviewed", 2)
	old := hit(now.Add(-720*24*time.Hour).Format(time.RFC3339), "unverified", 2)
	cfg := DefaultConfig()
	a, _ := cfg.lexicalScore(fresh, nil, "", clock, nil)
	b, _ := cfg.lexicalScore(old, nil, "", clock, nil)
	if a != b {
		t.Fatalf("weight 0 changed the score: %v %v", a, b)
	}
	cfg.Weights.Freshness, cfg.Weights.Authority = 1, 1
	a, _ = cfg.lexicalScore(fresh, nil, "", clock, nil)
	b, _ = cfg.lexicalScore(old, nil, "", clock, nil)
	if a <= b {
		t.Fatalf("a fresh, human-reviewed section did not rank above an old, unverified one: %v %v", a, b)
	}
	if _, ok := cfg.lexicalScore(hit(fresh.LastReviewed, "human-reviewed", 0), nil, "", clock, nil); ok {
		t.Fatal("freshness or authority made an unmatched section eligible")
	}
	if freshness("", clock) != 0 || freshness("not a date", clock) != 0 || authority("unverified") != 0 || authority("machine-confirmed") != 0.5 {
		t.Fatal("signal defaults")
	}
	if f := freshness(now.Add(time.Hour).Format(time.RFC3339), clock); f != 1 {
		t.Fatalf("a future review date scored %v", f)
	}
}

// Rarity weighting: the inverse section frequency of each term weighs
// coverage, a dropped term weighs nothing, a term no section holds weighs most,
// and without statistics coverage is uniform.
func TestRarityWeightsWeighCoverage(t *testing.T) {
	// Three terms over 100 sections: "payment" is in 90, "idempotency" in 2,
	// "the" is a stop word.
	pool := index.SectionPool{VisibleSections: 100, TermSections: []int{90, 2, -1}}
	tw := rarityWeights(pool, 3)
	if len(tw) != 3 || tw[2] != 0 || tw[1] <= tw[0] || tw[0] <= 0 {
		t.Fatalf("weights %v", tw)
	}
	rare := index.SectionHit{TermsTotal: 2, TermsMatched: 1, MatchedTerms: []int{1}}
	common := index.SectionHit{TermsTotal: 2, TermsMatched: 1, MatchedTerms: []int{0}}
	both := index.SectionHit{TermsTotal: 2, TermsMatched: 2, MatchedTerms: []int{0, 1}}
	var uniform termWeights
	if uniform.coverage(rare) != 0.5 || uniform.coverage(common) != 0.5 {
		t.Fatal("uniform coverage changed")
	}
	if c := tw.coverage(rare); c <= 0.5 || c >= 1 {
		t.Fatalf("rare-term coverage %v", c)
	}
	if c := tw.coverage(common); c >= 0.5 {
		t.Fatalf("common-term coverage %v", c)
	}
	if c := tw.coverage(both); c != 1 {
		t.Fatalf("full coverage %v", c)
	}
	// A term no section holds weighs most: holding the other term is less
	// than the even share uniform coverage gives it.
	absent := rarityWeights(index.SectionPool{VisibleSections: 100, TermSections: []int{30, 0}}, 2)
	if c := absent.coverage(index.SectionHit{TermsTotal: 2, TermsMatched: 1, MatchedTerms: []int{0}}); c >= 0.5 {
		t.Fatalf("a query about an absent term is covered %v", c)
	}
	// No statistics, or statistics of another query, mean uniform weighting.
	if rarityWeights(index.SectionPool{}, 3) != nil || rarityWeights(pool, 2) != nil {
		t.Fatal("weights without matching statistics")
	}
	// An index out of range in MatchedTerms is ignored, never a panic.
	if c := tw.coverage(index.SectionHit{TermsTotal: 1, TermsMatched: 1, MatchedTerms: []int{7}}); c != 0 {
		t.Fatalf("out-of-range term counted: %v", c)
	}
}

// The coverage weighting is part of the ranking identity only when it is on,
// and an unknown value is refused.
func TestCoverageWeightingConfig(t *testing.T) {
	cfg := DefaultConfig()
	off := cfg.Digest()
	cfg.CoverageWeighting = CoverageRarity
	if err := cfg.Validate(); err != nil || cfg.Digest() == off {
		t.Fatalf("rarity: %v, digest changed %v", err, cfg.Digest() != off)
	}
	cfg.CoverageWeighting = "idf"
	if cfg.Validate() == nil {
		t.Fatal("unknown weighting accepted")
	}
	got, err := FromEnv(func(k string) string {
		if k == "SEARCH_COVERAGE_WEIGHTING" {
			return " Rarity "
		}
		return ""
	})
	if err != nil || got.CoverageWeighting != CoverageRarity {
		t.Fatalf("env: %+v %v", got.CoverageWeighting, err)
	}
	if _, err := FromEnv(func(k string) string {
		if k == "SEARCH_COVERAGE_WEIGHTING" {
			return "bm25"
		}
		return ""
	}); err == nil {
		t.Fatal("unknown env weighting accepted")
	}
}

// Eligibility takes the larger of the uniform and the weighted share: rarity
// admits a rare-word section and never drops a section uniform coverage admits.
func TestRarityEligibilityNeverDropsAUniformMatch(t *testing.T) {
	cfg := DefaultConfig()
	tw := rarityWeights(index.SectionPool{VisibleSections: 100, TermSections: []int{90, 90, 1}}, 3)
	common := index.SectionHit{Lex: 0.1, TermsTotal: 3, TermsMatched: 2, SectionMatched: 2, MatchedTerms: []int{0, 1}}
	rare := index.SectionHit{Lex: 0.1, TermsTotal: 3, TermsMatched: 1, SectionMatched: 1, MatchedTerms: []int{2}}
	if _, ok := cfg.lexicalScore(common, nil, "", nil, nil); !ok {
		t.Fatal("uniform coverage drops the common section")
	}
	if _, ok := cfg.lexicalScore(rare, nil, "", nil, nil); ok {
		t.Fatal("uniform coverage admits the rare section")
	}
	cs, ok := cfg.lexicalScore(common, nil, "", nil, tw)
	if !ok {
		t.Fatal("rarity dropped a section uniform coverage admits")
	}
	rs, ok := cfg.lexicalScore(rare, nil, "", nil, tw)
	if !ok || rs <= cs {
		t.Fatalf("rare section: eligible %v score %v vs %v", ok, rs, cs)
	}
}
