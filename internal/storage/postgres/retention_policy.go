package postgres

import (
	"fmt"
	"sort"
	"strings"
)

// Retention data classes. Each names the rows one override governs. A class
// with no override falls back to the workspace retention_days, or to the
// multiple of it noted here.
const (
	// ClassTraces is trace_records. They also expire at their insert-time expiry.
	ClassTraces = "traces"
	// ClassCuratorPayloads is curator_payloads (replay payloads). They also
	// expire at their insert-time expiry.
	ClassCuratorPayloads = "curator_payloads"
	// ClassQueryLogs is query_logs.
	ClassQueryLogs = "query_logs"
	// ClassSnapshots is source_snapshots and their evidence_links.
	ClassSnapshots = "snapshots"
	// ClassSourceSyncRuns is source_sync_runs.
	ClassSourceSyncRuns = "source_sync_runs"
	// ClassSourceChanges is source_changes. Default: four times retention_days.
	ClassSourceChanges = "source_changes"
	// ClassClaims is knowledge_claims not in the active release.
	ClassClaims = "knowledge_claims"
	// ClassExperience is experience_events and run summaries. They also expire
	// at their insert-time expiry.
	ClassExperience = "experience"
	// ClassLearning is idle learning candidates with no gap link.
	ClassLearning = "learning"
	// ClassFeedback is feedback text (also at its insert-time expiry) and the
	// grace period before an unlinked content-free receipt is deleted.
	ClassFeedback = "feedback"
	// ClassWebhookDeliveries is webhook_deliveries with no operation. Default 30.
	ClassWebhookDeliveries = "webhook_deliveries"
	// ClassWebhookReceipts is source_webhook_receipts. Default 30.
	ClassWebhookReceipts = "webhook_receipts"
	// ClassSyncRequests is source_sync_requests in state done.
	ClassSyncRequests = "sync_requests"
	// ClassOperations is finished publication operations that carry no receipt
	// and no candidate. Default 90.
	ClassOperations = "operations"
)

// DefaultKeepReleases is how many installed releases, newest first, keep their
// staged index rows as rollback targets when the policy names no number.
const DefaultKeepReleases = 5

// MaxRetentionDays bounds an override (ten years).
const MaxRetentionDays = 3650

var classDefaults = map[string]func(days int) int{
	ClassTraces: same, ClassCuratorPayloads: same, ClassQueryLogs: same, ClassSnapshots: same,
	ClassSourceSyncRuns: same, ClassSourceChanges: func(d int) int { return d * 4 }, ClassClaims: same,
	ClassExperience: same, ClassLearning: same, ClassFeedback: same,
	ClassWebhookDeliveries: fixed(30), ClassWebhookReceipts: fixed(30), ClassSyncRequests: same,
	ClassOperations: fixed(90),
}

func same(d int) int { return d }

func fixed(n int) func(int) int { return func(int) int { return n } }

// RetentionClasses lists the class names an override may use.
func RetentionClasses() []string {
	out := make([]string, 0, len(classDefaults))
	for name := range classDefaults {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// RetentionPolicy is the per-class retention configuration.
//
// Classes maps a class name to a number of days. A missing or zero entry
// uses the class default derived from workspaces.retention_days. For classes
// whose rows carry an insert-time expiry (traces, curator payloads,
// experience, feedback text) an override can only shorten retention: a row is
// removed at whichever comes first.
type RetentionPolicy struct {
	Classes map[string]int
	// KeepReleases is how many of the most recently installed releases keep
	// their index rows as rollback targets. Zero means DefaultKeepReleases.
	KeepReleases int
	// DisableReleasePruning keeps every superseded release's index rows.
	DisableReleasePruning bool
	// DisableEmbeddingPurge keeps embedding cache rows that no retained
	// section references and rows of withdrawn or revoked content.
	DisableEmbeddingPurge bool
}

// Validate rejects an unknown class or an out-of-range number.
func (p RetentionPolicy) Validate() error {
	for name, days := range p.Classes {
		if _, ok := classDefaults[name]; !ok {
			return fmt.Errorf("retention: unknown class %q (classes: %s)", name, strings.Join(RetentionClasses(), ", "))
		}
		if days < 0 || days > MaxRetentionDays {
			return fmt.Errorf("retention: class %q must be between 0 and %d days", name, MaxRetentionDays)
		}
	}
	if p.KeepReleases < 0 || p.KeepReleases > 1000 {
		return fmt.Errorf("retention: keep_releases must be between 0 and 1000")
	}
	return nil
}

// Days is the retention window of class for a workspace window of days.
func (p RetentionPolicy) Days(class string, days int) int {
	if n := p.Classes[class]; n > 0 {
		return n
	}
	if def, ok := classDefaults[class]; ok {
		return def(days)
	}
	return days
}

// override is the explicit override of class, or zero.
func (p RetentionPolicy) override(class string) int {
	return p.Classes[class]
}

func (p RetentionPolicy) keep() int {
	if p.KeepReleases > 0 {
		return p.KeepReleases
	}
	return DefaultKeepReleases
}
