package runtime

import (
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// LoadConfig is config.Load followed by the checks that need a domain
// package: the data-access and lifecycle policies are built once, so a section
// that config.Load accepts but the domain rejects (a write tool, a pattern
// without a capture group, an authority rule without precedence) still fails
// at load. config imports no domain package, so every process loads its
// configuration here rather than with config.Load.
func LoadConfig(path string, lookup config.Lookup) (config.Config, error) {
	cfg, err := config.Load(path, lookup)
	if err != nil {
		return config.Config{}, err
	}
	if err := checkPolicies(cfg); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// checkPolicies builds every domain policy that config describes and returns
// the first error, unwrapped, as config.Load reported it before config became
// a leaf package.
func checkPolicies(cfg config.Config) error {
	if _, err := DataAccessPolicy(cfg.DataAccess); err != nil {
		return err
	}
	if _, err := LifecyclePolicy(cfg.Lifecycle); err != nil {
		return err
	}
	return RetentionPolicy(cfg.Retention).Validate()
}

// DataAccessPolicy converts the data_access section into the contract
// validation policy. A built-in provider's tools cannot be changed: operator
// tools always belong to the "other" provider.
func DataAccessPolicy(d config.DataAccess) (dataaccess.Policy, error) {
	grace, err := d.Grace()
	if err != nil {
		return dataaccess.Policy{}, err
	}
	pol := dataaccess.Policy{ReviewGrace: grace}
	for _, tool := range d.Tools {
		pol.OperatorTools = append(pol.OperatorTools, dataaccess.Tool{Name: tool.Name, Provider: "other", Permissions: tool.Permissions})
	}
	if err := pol.Check(); err != nil {
		return dataaccess.Policy{}, fmt.Errorf("data_access.tools: %w", err)
	}
	return pol, nil
}

// LifecyclePolicy converts the lifecycle section into the validated lifecycle
// policy.
func LifecyclePolicy(l config.Lifecycle) (lifecycle.Policy, error) {
	windows, err := l.Windows()
	if err != nil {
		return lifecycle.Policy{}, err
	}
	pol := lifecycle.Policy{
		Configured: l.Set(), DefaultOwner: l.DefaultOwner, CriticalTypes: l.CriticalTypes,
		ReviewLead: windows.ReviewLead, CriticalGrace: windows.CriticalGrace, OrdinaryMaxOverdue: windows.OrdinaryMaxOverdue,
		Structured: l.StructuredClaims, GraphStopEntities: append([]string(nil), l.GraphStopEntities...),
	}
	for _, o := range l.Owners {
		pol.Owners = append(pol.Owners, lifecycle.OwnerRule{Prefix: o.Prefix, Owner: o.Owner})
	}
	for _, p := range l.ClaimPatterns {
		pol.Patterns = append(pol.Patterns, lifecycle.ClaimPattern{
			ID: p.ID, Predicate: p.Predicate, Pattern: p.Pattern, Domain: p.Domain, Subject: p.Subject, Normalize: p.Normalize,
		})
	}
	for _, r := range l.Authority {
		pol.Authority = append(pol.Authority, lifecycle.AuthorityRule{
			ID: r.ID, Domain: r.Domain, Predicate: r.Predicate, Sources: append([]string(nil), r.Sources...), Precedence: r.Precedence,
		})
	}
	if err := pol.Prepare(); err != nil {
		return lifecycle.Policy{}, fmt.Errorf("lifecycle: %w", err)
	}
	return pol, nil
}

// RetentionPolicy converts the retention section into the storage policy
// EnforceRetention applies.
func RetentionPolicy(r config.Retention) postgres.RetentionPolicy {
	return postgres.RetentionPolicy{
		Classes:               r.Classes,
		KeepReleases:          r.KeepReleases,
		DisableReleasePruning: !r.PruneReleases(),
		DisableEmbeddingPurge: !r.PurgeEmbeddings(),
	}
}
