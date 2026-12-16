package workflows

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
)

// EvidenceLoader fetches pinned sources. An investigation attempt snapshots
// what it returns once, in its prepare step. It asks the check before it
// contacts a source and reports what it skipped.
type EvidenceLoader = investigation.EvidenceLoad

// RaiseContradictions runs the knowledge lifecycle knowledge scan: it extracts the claims of
// the active release, records the distinct conflicts and runs the review
// scheduler. Each distinct unresolved conflict becomes one learning candidate
// and, through the shared outbox, one gap, so repeating the scan files nothing
// twice. It replaced the token-only pattern scan, which could not tell entities,
// scopes or periods apart. A workspace with no scan configured skips it.
func (s *Steps) RaiseContradictions(ctx context.Context) error {
	if s.KnowledgeScan == nil {
		return nil
	}
	return s.KnowledgeScan(ctx)
}
