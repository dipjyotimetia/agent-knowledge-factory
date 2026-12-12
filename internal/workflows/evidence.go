package workflows

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// RulesFromConfig resolves the configured deterministic extractors: the named
// rules in curation.rules plus the inline curation.extractors. Nothing is
// enabled by default, so a workspace that configures neither relies on the
// model path or proposes nothing. The banking rule is available by name only.
func RulesFromConfig(cfg config.Config) ([]curator.Rule, error) {
	rules, err := curator.RulesByName(cfg.Curation.Rules)
	if err != nil {
		return nil, err
	}
	for _, e := range cfg.Curation.Extractors {
		rule := curator.Rule{ID: e.ID, EvidencePathSuffix: e.EvidencePathSuffix, EvidencePattern: e.EvidencePattern,
			KnowledgePattern: e.KnowledgePattern, SchemaPathSuffix: e.SchemaPathSuffix, SkillSlug: e.SkillSlug, SkillDescription: e.SkillDescription}
		if err := rule.Validate(); err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// BudgetFromConfig maps curation limits onto the curator budget. Values are
// clamped to the hard maxima by the curator.
func BudgetFromConfig(cfg config.Config) (curator.Budget, error) {
	calls, fetches, tokens := cfg.Curation.Limits()
	wall, err := cfg.Curation.WallTime()
	if err != nil {
		return curator.Budget{}, err
	}
	return curator.Budget{MaxModelCalls: calls, MaxSourceFetches: fetches, MaxTokens: tokens, MaxToolSteps: cfg.Curation.MaxToolSteps,
		MaxWall: wall, MaxEvidenceBytes: cfg.Curation.MaxEvidenceBytes, MaxOutputTokens: cfg.Curation.MaxOutputTokens}.Normalize(), nil
}

// EvidenceFromConfig fetches each configured source at its pinned revision.
// Tracked sources are read by the sync workflow, not here, so a tracked source
// contributes nothing to a pinned fetch. Every HTTP request, including the
// repository visibility check, retries and redirects, reserves the fetch
// budget first, and the planned requests are checked before the first one.
// It asks no access question; an investigation uses PinnedEvidence.
func EvidenceFromConfig(ctx context.Context, cfg config.Config, lookup func(string) string) ([]curator.Evidence, error) {
	out, _, err := PinnedEvidence(ctx, cfg, lookup, nil)
	return out, err
}

// PinnedEvidence is EvidenceFromConfig for an investigation attempt. check is
// asked for each pinned source before its credential is read or any request is
// made. A denied source is not fetched, does not count against the fetch
// budget and is returned as skipped with the check's reason, so one source
// whose shareability lapsed never blocks the others. A nil check allows all.
//
// Each source is read by its provider's registered connector
// (sources.NewPinnedFetcher), so a provider needs no entry here. A provider
// with no pinned fetch fails with akfsource.ErrNoPinnedFetch before any
// request is made.
func PinnedEvidence(ctx context.Context, cfg config.Config, lookup func(string) string, check investigation.SourceCheck) ([]curator.Evidence, []investigation.Skip, error) {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	var pinned []config.Source
	var skipped []investigation.Skip
	for _, src := range cfg.Sources {
		if src.SourceMode() == "tracked" {
			continue
		}
		if check != nil {
			allowed, reason, err := check(ctx, src.ID)
			if err != nil {
				return nil, nil, err
			}
			if !allowed {
				skipped = append(skipped, investigation.Skip{SourceID: src.ID, Reason: "source-" + reason})
				continue
			}
		}
		pinned = append(pinned, src)
	}
	_, fetches, _ := cfg.Curation.Limits()
	budget := &ingestion.CountBudget{Limit: fetches}
	// Every connector is built, which makes no request, so the whole plan is
	// checked before the first request leaves the process.
	type pinnedSource struct {
		id      string
		fetcher akfsource.PinnedFetcher
	}
	fetchers := make([]pinnedSource, 0, len(pinned))
	planned := 0
	for _, src := range pinned {
		token, err := sources.Credential(src.CredentialRef, lookup)
		if err != nil {
			return nil, nil, fmt.Errorf("source %s credential: %w", src.ID, err)
		}
		fetcher, err := sources.NewPinnedFetcher(src, sources.FactoryOptions{Token: token, Budget: budget, AllowLoopback: cfg.Dev})
		if err != nil {
			return nil, nil, fmt.Errorf("source %s: %w", src.ID, err)
		}
		planned += fetcher.PinnedRequests()
		fetchers = append(fetchers, pinnedSource{id: src.ID, fetcher: fetcher})
	}
	if planned > fetches {
		return nil, nil, fmt.Errorf("source fetch budget exceeded: %d planned requests > %d", planned, fetches)
	}
	var out []curator.Evidence
	for _, p := range fetchers {
		docs, err := p.fetcher.FetchPinned(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("source %s: %w", p.id, err)
		}
		for _, doc := range docs {
			out = append(out, curator.Evidence{
				SourceID: p.id, ID: doc.ID, Location: doc.Location, Revision: doc.Version,
				Digest: doc.Digest, Classification: doc.Classification, Content: string(doc.Content),
			})
		}
	}
	return out, skipped, nil
}
