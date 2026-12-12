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
	Token         string `json:"-"`
	Budget        ingestion.Budget
	AllowLoopback bool
	Sleep         func(context.Context, time.Duration) error
	Now           func() time.Time
}

// String implements fmt.Stringer without the token.
func (c FactoryOptions) String() string {
	return ingestion.Redacted("sources.FactoryOptions", "", c.Token)
}

// GoString implements fmt.GoStringer without the token.
func (c FactoryOptions) GoString() string { return c.String() }

// Factory builds a connector for a configured source. Tests replace it.
type Factory func(src config.Source, opts FactoryOptions) (ingestion.SourceConnector, error)

func init() {
	// The three article sources are the built-in builders. A later provider
	// calls akfsource.Register from its own init, and this package imports
	// it blank. It also needs an entry in traits (registry.go): without one
	// it fails closed (every upsert is refetched, no static retagging, no
	// withdrawal on delete). Identity and Resolve must learn its connection
	// identity and location scheme, or its sources and citations do not
	// resolve. Pinned mode needs its connector to implement
	// akfsource.PinnedFetcher; without it a pinned source of the provider
	// fails with akfsource.ErrNoPinnedFetch.
	mustRegister(ProviderGitHub, buildGitHub)
	mustRegister(ProviderNotion, buildNotion)
	mustRegister(ProviderSlack, buildSlack)
}

func mustRegister(provider string, build akfsource.Builder) {
	if err := akfsource.Register(provider, build); err != nil {
		panic(err)
	}
}

// NewConnector is the production Factory. The credential is resolved by the
// caller and handed over only here. It is never stored or logged.
func NewConnector(src config.Source, opts FactoryOptions) (ingestion.SourceConnector, error) {
	provider := providerName(src.Provider)
	if !akfsource.Registered(provider) {
		return nil, fmt.Errorf("unsupported source provider %q", provider)
	}
	return akfsource.Build(provider, hostConfig(src, opts))
}

// NewPinnedFetcher builds the registered connector of a pinned source and
// returns its pinned-fetch capability. It performs no network call. A
// provider whose connector has none (SharePoint is tracked only) fails with
// akfsource.ErrNoPinnedFetch.
func NewPinnedFetcher(src config.Source, opts FactoryOptions) (akfsource.PinnedFetcher, error) {
	conn, err := NewConnector(src, opts)
	if err != nil {
		return nil, err
	}
	fetcher, ok := conn.(akfsource.PinnedFetcher)
	if !ok {
		return nil, fmt.Errorf("%w: provider %q", akfsource.ErrNoPinnedFetch, providerName(src.Provider))
	}
	return fetcher, nil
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
		Hosts: cfg.Hosts, BaseURL: cfg.BaseURL, Token: cfg.Token, PathPrefixes: cfg.AllowPaths, Paths: cfg.Paths, ClassByPrefix: cfg.ClassByPrefix,
		MaxBytes: cfg.MaxBytes, MaxEntries: cfg.MaxEntries, Budget: cfg.Budget, AllowLoopback: cfg.AllowLoopback,
		Sleep: cfg.Sleep, Now: cfg.Now,
	}), nil
}

func buildNotion(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	return notion.NewConnector(notion.ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token, Hosts: cfg.Hosts, Roots: cfg.Roots, Tracked: cfg.Tracked,
		Classification: cfg.Classification, MaxBytes: cfg.MaxBytes, Budget: cfg.Budget, AllowLoopback: cfg.AllowLoopback,
		Sleep: cfg.Sleep, Now: cfg.Now,
	})
}

func buildSlack(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	return slack.NewConnector(slack.ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token, Hosts: cfg.Hosts, Channel: cfg.Channel, Messages: cfg.Paths,
		Tracked: cfg.Tracked, Classification: cfg.Classification, OverlapSeconds: cfg.OverlapSeconds, MaxBytes: cfg.MaxBytes,
		Budget: cfg.Budget, AllowLoopback: cfg.AllowLoopback, Sleep: cfg.Sleep, Now: cfg.Now,
	})
}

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
