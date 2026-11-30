package curator_test

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
)

func scanPolicy(t *testing.T) lifecycle.Policy {
	t.Helper()
	pol := lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{
		{ID: "dedupe-key", Predicate: "dedupe-key", Pattern: "deduplicate by `([A-Za-z0-9_]+)`"},
		{ID: "status-value", Predicate: "status", Pattern: "status is `([A-Za-z0-9_]+)`"},
	}}
	if err := pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	return pol
}

// The configured scan compares claims of one entity. Two documents about the
// same entity that disagree conflict, and the conflict is escalated because a
// raw document has no registered source and so no authority.
func TestScanClaimsFindsDisagreeingValuesForOneEntity(t *testing.T) {
	got, sum := curator.ScanClaims([]curator.Document{
		{Path: "a.md", Entity: "movement-events", Body: "External consumers must deduplicate by `movementId`."},
		{Path: "b.md", Entity: "movement-events", Body: "External consumers must deduplicate by `eventId`."},
		{Path: "c.md", Entity: "movement-events", Body: "The status is `PENDING`."},
	}, scanPolicy(t))
	if len(got) != 1 || sum.Conflicts != 1 || got[0].Predicate != "dedupe-key" || got[0].Resolution != "escalated" || len(got[0].URIs) != 2 {
		t.Fatalf("conflicts = %+v %+v", got, sum)
	}
}

// 33-A negative: the same status word in unrelated services is not a conflict,
// and a document that names no entity is not grouped with anything.
func Test33ANegativeSameStatusAcrossUnrelatedServices(t *testing.T) {
	got, sum := curator.ScanClaims([]curator.Document{
		{Path: "ledger.md", Entity: "ledger-service", Body: "The status is `PENDING`."},
		{Path: "billing.md", Entity: "billing-service", Body: "The status is `POSTED`."},
		{Path: "shipping.md", Entity: "shipping-service", Body: "The status is `HELD`."},
		{Path: "anon.md", Body: "The status is `OTHER`."},
	}, scanPolicy(t))
	if len(got) != 0 || sum.Conflicts != 0 {
		t.Fatalf("unrelated services conflicted: %+v %+v", got, sum)
	}
}

// 33-A negative: two documents that disagree in different scopes are a scoped
// exception, not a conflict.
func Test33ANegativeDifferentScopes(t *testing.T) {
	got, sum := curator.ScanClaims([]curator.Document{
		{Path: "a.md", Entity: "ledger", Scope: "workspace", Body: "The status is `PENDING`."},
		{Path: "b.md", Entity: "ledger", Scope: "team:risk", Body: "The status is `POSTED`."},
	}, scanPolicy(t))
	if len(got) != 0 || sum.ScopedExceptions != 1 {
		t.Fatalf("%+v %+v", got, sum)
	}
}
