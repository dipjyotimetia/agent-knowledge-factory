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
	a, _ := cfg.lexicalScore(fresh, nil, "", clock)
	b, _ := cfg.lexicalScore(old, nil, "", clock)
	if a != b {
		t.Fatalf("weight 0 changed the score: %v %v", a, b)
	}
	cfg.Weights.Freshness, cfg.Weights.Authority = 1, 1
	a, _ = cfg.lexicalScore(fresh, nil, "", clock)
	b, _ = cfg.lexicalScore(old, nil, "", clock)
	if a <= b {
		t.Fatalf("a fresh, human-reviewed section did not rank above an old, unverified one: %v %v", a, b)
	}
	if _, ok := cfg.lexicalScore(hit(fresh.LastReviewed, "human-reviewed", 0), nil, "", clock); ok {
		t.Fatal("freshness or authority made an unmatched section eligible")
	}
	if freshness("", clock) != 0 || freshness("not a date", clock) != 0 || authority("unverified") != 0 || authority("machine-confirmed") != 0.5 {
		t.Fatal("signal defaults")
	}
	if f := freshness(now.Add(time.Hour).Format(time.RFC3339), clock); f != 1 {
		t.Fatalf("a future review date scored %v", f)
	}
}
