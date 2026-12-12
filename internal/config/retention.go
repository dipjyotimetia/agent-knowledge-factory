package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Retention is the per-class retention policy (migration 033).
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
// runtime.RetentionPolicy turns this section into the storage policy.
type Retention struct {
	Classes        map[string]int `yaml:"classes"`
	KeepReleases   int            `yaml:"keep_releases"`
	ReleasePruning *bool          `yaml:"release_pruning"`
	EmbeddingPurge *bool          `yaml:"embedding_purge"`
}

// retentionClasses are the class names an override may use, sorted. They
// mirror postgres.RetentionClasses() so config does not import the storage
// package; TestRetentionValidationMatchesStorage in internal/runtime keeps
// them equal.
var retentionClasses = []string{
	"curator_payloads", "experience", "feedback", "knowledge_claims", "learning", "operations", "query_logs",
	"snapshots", "source_changes", "source_sync_runs", "sync_requests", "traces", "webhook_deliveries", "webhook_receipts",
}

// Retention bounds, equal to postgres.MaxRetentionDays and the storage
// policy's keep_releases bound.
const (
	maxRetentionDays = 3650
	maxKeepReleases  = 1000
)

// PruneReleases reports whether superseded releases' index rows are pruned
// (release_pruning, default true).
func (r Retention) PruneReleases() bool { return r.ReleasePruning == nil || *r.ReleasePruning }

// PurgeEmbeddings reports whether unreferenced embedding cache rows are purged
// (embedding_purge, default true).
func (r Retention) PurgeEmbeddings() bool { return r.EmbeddingPurge == nil || *r.EmbeddingPurge }

// Validate rejects an unknown class or an out-of-range value. Its checks and
// messages are those of postgres.RetentionPolicy.Validate.
func (r Retention) Validate() error {
	for name, days := range r.Classes {
		if !slices.Contains(retentionClasses, name) {
			return fmt.Errorf("retention: unknown class %q (classes: %s)", name, strings.Join(retentionClasses, ", "))
		}
		if days < 0 || days > maxRetentionDays {
			return fmt.Errorf("retention: class %q must be between 0 and %d days", name, maxRetentionDays)
		}
	}
	if r.KeepReleases < 0 || r.KeepReleases > maxKeepReleases {
		return errors.New("retention: keep_releases must be between 0 and 1000")
	}
	return nil
}
