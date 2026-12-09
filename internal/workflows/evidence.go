package workflows

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/notion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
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
	cfg.Sources = pinned
	_, fetches, _ := cfg.Curation.Limits()
	planned := 0
	for _, src := range cfg.Sources {
		if src.SourceMode() == "tracked" {
			continue
		}
		switch src.Provider {
		case "notion":
			// The page object plus the first block-children page. Further
			// pages and nested blocks reserve the same budget when requested.
			planned += 2
		case "slack":
			planned++
		default:
			// One visibility request plus one request per path.
			planned += 1 + len(src.Paths)
		}
	}
	if planned > fetches {
		return nil, nil, fmt.Errorf("source fetch budget exceeded: %d planned requests > %d", planned, fetches)
	}
	budget := &ingestion.CountBudget{Limit: fetches}
	var out []curator.Evidence
	for _, src := range cfg.Sources {
		if src.SourceMode() == "tracked" {
			continue
		}
		token, err := sources.Credential(src.CredentialRef, lookup)
		if err != nil {
			return nil, nil, fmt.Errorf("source %s credential: %w", src.ID, err)
		}
		switch src.Provider {
		case "notion":
			if len(src.Paths) == 0 {
				return nil, nil, fmt.Errorf("notion source %s needs a page id in paths", src.ID)
			}
			page, err := notion.FetchWith(ctx, notion.Options{BaseURL: src.BaseURL, Token: token, Hosts: src.AllowHosts, MaxBytes: src.ByteLimit(),
				Budget: budget, AllowLoopback: cfg.Dev}, src.Paths[0])
			if err != nil {
				return nil, nil, fmt.Errorf("notion %s: %w", src.ID, err)
			}
			out = append(out, curator.Evidence{
				SourceID: src.ID, ID: src.ID, Location: "notion://" + page.ID, Revision: page.Revision,
				Digest: ingestion.DigestOf([]byte(page.Body)), Classification: classOf(src), Content: page.Body,
			})
			continue
		case "slack":
			if src.Channel == "" || len(src.Paths) == 0 {
				return nil, nil, fmt.Errorf("slack source %s needs channel and a timestamp path", src.ID)
			}
			msg, err := slack.FetchWith(ctx, slack.Options{BaseURL: src.BaseURL, Token: token, Hosts: src.AllowHosts, MaxBytes: src.ByteLimit(),
				Budget: budget, AllowLoopback: cfg.Dev}, src.Channel, src.Paths[0])
			if err != nil {
				return nil, nil, fmt.Errorf("slack %s: %w", src.ID, err)
			}
			out = append(out, curator.Evidence{
				SourceID: src.ID, ID: src.ID, Location: "slack://" + msg.Channel + "/" + msg.TS, Revision: msg.Revision,
				Digest: ingestion.DigestOf([]byte(msg.Text)), Classification: classOf(src), Content: msg.Text,
			})
			continue
		case "", "github":
		default:
			return nil, nil, fmt.Errorf("unsupported source provider %q", src.Provider)
		}
		adapter := github.New(github.Allowlist{
			Hosts:         src.AllowHosts,
			Owner:         src.Owner,
			Repo:          src.Repo,
			PathPrefixes:  src.AllowPaths,
			ClassByPrefix: src.Classification,
		}, src.PinSHA)
		adapter.Token, adapter.Reserve, adapter.MaxBytes = token, budget.Reserve, src.ByteLimit()
		if src.BaseURL != "" {
			adapter.BaseURL = src.BaseURL
		}
		if cfg.Dev {
			adapter.HTTP = safehttp.New(safehttp.Policy{Hosts: src.AllowHosts, AllowLoopback: true, MaxRedirects: 2}).HTTPClient()
		}
		for _, path := range src.Paths {
			snap, err := adapter.Fetch(ctx, path, src.PinSHA, "")
			if err != nil {
				return nil, nil, fmt.Errorf("fetch %s: %w", path, err)
			}
			out = append(out, curator.Evidence{
				SourceID:       src.ID,
				ID:             snap.Location + "@" + snap.Revision,
				Location:       snap.Location,
				Revision:       snap.Revision,
				Digest:         snap.Digest,
				Classification: snap.Classification,
				Content:        string(snap.Content),
			})
		}
	}
	return out, skipped, nil
}

func classOf(src config.Source) string {
	if v := src.Classification[""]; v == "contract" || v == "policy" {
		return v
	}
	return "secondary"
}
