package gaps_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

func TestDailyLimitCapsNewGapsPerReporterButNotDuplicates(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	resetGaps(t, "banking-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	svc.MaxNewPerDay = 2
	distinct := func(n int) (string, error) {
		r := sampleReport(fmt.Sprintf("cap-%d", n))
		r.Observed = fmt.Sprintf("Distinct observation number %d", n)
		_, err := svc.Report(ctx, r, "agent-a")
		return r.ClientEventID, err
	}
	for i := range 2 {
		if _, err := distinct(i); err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	if _, err := distinct(2); !errors.Is(err, gaps.ErrDailyLimit) {
		t.Fatalf("a third new gap: %v", err)
	}
	// An idempotent retry of an accepted report is not a new gap.
	r := sampleReport("cap-0")
	r.Observed = "Distinct observation number 0"
	if _, err := svc.Report(ctx, r, "agent-a"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// A duplicate of an open gap starts no curation and is not counted.
	dup := sampleReport("cap-dup")
	dup.Observed = "Distinct observation number 0"
	if g, err := svc.Report(ctx, dup, "agent-a"); err != nil || g.CanonicalID == "" {
		t.Fatalf("duplicate: %+v %v", g, err)
	}
	// Another reporter is unaffected.
	other := sampleReport("cap-other")
	other.Observed = "Another observation"
	if _, err := svc.Report(ctx, other, "agent-b"); err != nil {
		t.Fatalf("another reporter: %v", err)
	}
}
