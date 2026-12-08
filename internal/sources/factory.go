package sources

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/notion"
	// Register the SharePoint builder. The factory looks providers up by name.
	_ "github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// FactoryOptions carries what a connector needs besides the source config.
type FactoryOptions struct {
	Token         string
	Budget        ingestion.Budget
	AllowLoopback bool
	Sleep         func(context.Context, time.Duration) error
	Now           func() time.Time
}

// Factory builds a connector for a configured source. Tests replace it.
type Factory func(src config.Source, opts FactoryOptions) (ingestion.SourceConnector, error)

func init() {
	// The three article sources are the built-in builders. A later provider
	// calls akfsource.Register from its own init; this package's blank import
	// of that provider is the only factoryd change it needs.
	mustRegister("github", buildGitHub)
	mustRegister("notion", buildNotion)
	mustRegister("slack", buildSlack)
}

func mustRegister(provider string, build akfsource.Builder) {
	if err := akfsource.Register(provider, build); err != nil {
		panic(err)
	}
}

// NewConnector is the production Factory. The credential is resolved by the
// caller and handed over only here. It is never stored or logged.
func NewConnector(src config.Source, opts FactoryOptions) (ingestion.SourceConnector, error) {
	provider := src.Provider
	if provider == "" {
		provider = "github"
	}
	if !akfsource.Registered(provider) {
		return nil, fmt.Errorf("unsupported source provider %q", provider)
	}
	return akfsource.Build(provider, hostConfig(src, opts))
}

func hostConfig(src config.Source, opts FactoryOptions) akfsource.HostConfig {
	return akfsource.HostConfig{
		SourceID: src.ID, BaseURL: src.BaseURL, Token: opts.Token, Owner: src.Owner, Repo: src.Repo,
		PinSHA: src.PinSHA, TrackedRef: src.TrackedRef, Channel: src.Channel, Hosts: src.AllowHosts,
		Roots: append([]string(nil), src.Paths...), Paths: append([]string(nil), src.Paths...),
		AllowPaths: append([]string(nil), src.AllowPaths...), ClassByPrefix: src.Classification,
		Classification: defaultClass(src), MaxBytes: src.ByteLimit(), MaxEntries: src.ChangeLimit(),
		Tracked: src.SourceMode() == "tracked", OverlapSeconds: src.Overlap(), Budget: opts.Budget,
		AllowLoopback: opts.AllowLoopback, Sleep: opts.Sleep, Now: opts.Now,
		Extra: map[string]string{
			"tenant_id": src.TenantID, "client_id": src.ClientID, "site_id": src.SiteID,
			"site_host": src.SiteHost, "site_path": src.SitePath, "auth": src.Auth,
			"drive_ids": strings.Join(src.DriveIDs, ","),
		},
	}
}

func buildGitHub(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	return github.NewConnector(github.ConnectorConfig{
		SourceID: cfg.SourceID, Owner: cfg.Owner, Repo: cfg.Repo, PinSHA: cfg.PinSHA, TrackedRef: cfg.TrackedRef,
		Hosts: cfg.Hosts, BaseURL: cfg.BaseURL, Token: cfg.Token, PathPrefixes: cfg.AllowPaths, ClassByPrefix: cfg.ClassByPrefix,
		MaxBytes: cfg.MaxBytes, MaxEntries: cfg.MaxEntries, Budget: asBudget(cfg.Budget), AllowLoopback: cfg.AllowLoopback,
		Sleep: func(ctx context.Context, d time.Duration) {
			if cfg.Sleep != nil {
				_ = cfg.Sleep(ctx, d)
			}
		}, Now: cfg.Now,
	}), nil
}

func buildNotion(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	return notion.NewConnector(notion.ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token, Hosts: cfg.Hosts, Roots: cfg.Roots, Tracked: cfg.Tracked,
		Classification: cfg.Classification, MaxBytes: cfg.MaxBytes, Budget: asBudget(cfg.Budget), AllowLoopback: cfg.AllowLoopback,
		Sleep: cfg.Sleep, Now: cfg.Now,
	})
}

func buildSlack(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	return slack.NewConnector(slack.ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token, Hosts: cfg.Hosts, Channel: cfg.Channel, Messages: cfg.Paths,
		Tracked: cfg.Tracked, Classification: cfg.Classification, OverlapSeconds: cfg.OverlapSeconds, MaxBytes: cfg.MaxBytes,
		Budget: asBudget(cfg.Budget), AllowLoopback: cfg.AllowLoopback, Sleep: cfg.Sleep, Now: cfg.Now,
	})
}

func asBudget(b akfsource.RequestBudget) ingestion.Budget {
	if b == nil {
		return nil
	}
	if budget, ok := b.(ingestion.Budget); ok {
		return budget
	}
	return budgetFunc(b.Reserve)
}

type budgetFunc func(context.Context) error

func (f budgetFunc) Reserve(ctx context.Context) error { return f(ctx) }

// defaultClass is the operator-assigned classification of a provider that has
// no path prefixes. It is read from the "" key of the classification map.
func defaultClass(src config.Source) string {
	if v := src.Classification[""]; v == "contract" || v == "policy" {
		return v
	}
	return "secondary"
}

// Credential resolves a source credential reference through
// internal/secretref. Sources accept env:NAME and oauth:NAME only (the
// source_connections constraint holds the same grammar); oauth:NAME reads
// AKF_OAUTH_NAME, which the process may fill from a local secret store at
// start. An empty reference means the source has no credential and returns
// "" with no error. A malformed reference, or a reference whose value is unset
// or empty, is an error, so a caller fails closed instead of calling the
// provider anonymously. The value is never logged and the error never holds it.
func Credential(ref string, lookup func(string) string) (string, error) {
	if ref == "" {
		return "", nil
	}
	secret, err := secretref.Resolve(ref, lookup, secretref.SchemeEnv, secretref.SchemeOAuth)
	if err != nil {
		return "", err
	}
	return secret.Reveal(), nil
}
