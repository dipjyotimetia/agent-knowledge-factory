package config

import (
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// Retention is the per-class retention policy (retention and erasure section of
// migrations/001_init.sql).
//
//	retention:
//	  classes:          # days per data class; missing or 0 uses workspace.retention_days
//	    query_logs: 14
//	    traces: 7
//	  keep_releases: 5  # installed releases kept as rollback targets (default 5)
//	  release_pruning: true   # default true
//	  embedding_purge: true   # default true
//
// The class names are postgres.RetentionClasses(). A class whose rows carry an
// insert-time expiry (traces, curator_payloads, experience, feedback) can only
// be shortened by an override. A workspace legal hold suspends all of it.
type Retention struct {
	Classes        map[string]int `yaml:"classes"`
	KeepReleases   int            `yaml:"keep_releases"`
	ReleasePruning *bool          `yaml:"release_pruning"`
	EmbeddingPurge *bool          `yaml:"embedding_purge"`
}

// Policy is the storage policy EnforceRetention applies.
func (r Retention) Policy() postgres.RetentionPolicy {
	return postgres.RetentionPolicy{
		Classes:               r.Classes,
		KeepReleases:          r.KeepReleases,
		DisableReleasePruning: r.ReleasePruning != nil && !*r.ReleasePruning,
		DisableEmbeddingPurge: r.EmbeddingPurge != nil && !*r.EmbeddingPurge,
	}
}

// Validate rejects an unknown class or an out-of-range value.
func (r Retention) Validate() error {
	return r.Policy().Validate()
}
