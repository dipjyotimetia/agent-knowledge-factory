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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/slack"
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

// NewConnector is the production Factory. The credential is resolved by the
// caller and handed over only here. It is never stored or logged.
func NewConnector(src config.Source, opts FactoryOptions) (ingestion.SourceConnector, error) {
	switch src.Provider {
	case "", "github":
		return github.NewConnector(github.ConnectorConfig{
			SourceID: src.ID, Owner: src.Owner, Repo: src.Repo, PinSHA: src.PinSHA, TrackedRef: src.TrackedRef,
			Hosts: src.AllowHosts, BaseURL: src.BaseURL, Token: opts.Token, PathPrefixes: src.AllowPaths, ClassByPrefix: src.Classification,
			MaxBytes: src.ByteLimit(), MaxEntries: src.ChangeLimit(), Budget: opts.Budget, AllowLoopback: opts.AllowLoopback,
			Sleep: func(ctx context.Context, d time.Duration) {
				if opts.Sleep != nil {
					_ = opts.Sleep(ctx, d)
				}
			}, Now: opts.Now,
		}), nil
	case "notion":
		return notion.NewConnector(notion.ConnectorConfig{
			SourceID: src.ID, BaseURL: src.BaseURL, Token: opts.Token, Hosts: src.AllowHosts, Roots: src.Paths, Tracked: src.SourceMode() == "tracked",
			Classification: defaultClass(src), MaxBytes: src.ByteLimit(), Budget: opts.Budget, AllowLoopback: opts.AllowLoopback, Sleep: opts.Sleep, Now: opts.Now,
		})
	case "slack":
		return slack.NewConnector(slack.ConnectorConfig{
			SourceID: src.ID, BaseURL: src.BaseURL, Token: opts.Token, Hosts: src.AllowHosts, Channel: src.Channel, Messages: src.Paths,
			Tracked: src.SourceMode() == "tracked", Classification: defaultClass(src), OverlapSeconds: src.Overlap(), MaxBytes: src.ByteLimit(),
			Budget: opts.Budget, AllowLoopback: opts.AllowLoopback, Sleep: opts.Sleep, Now: opts.Now,
		})
	}
	return nil, fmt.Errorf("unsupported source provider %q", src.Provider)
}

// defaultClass is the operator-assigned classification of a provider that has
// no path prefixes. It is read from the "" key of the classification map.
func defaultClass(src config.Source) string {
	if v := src.Classification[""]; v == "contract" || v == "policy" {
		return v
	}
	return "secondary"
}

// Credential resolves a credential reference with the process environment
// lookup. Only the env: form is accepted.
func Credential(ref string, lookup func(string) string) string {
	if lookup == nil || !strings.HasPrefix(ref, "env:") {
		return ""
	}
	return lookup(strings.TrimPrefix(ref, "env:"))
}
