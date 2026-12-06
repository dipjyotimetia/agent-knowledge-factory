package gaps_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// Personal data in a gap report is redacted before it is stored, and the audit
// record names the kinds and fields, never the values.
func TestGapPersonalDataIsRedactedBeforeStorage(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	resetGaps(t, "banking-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	report := sampleReport("pii-event")
	report.Observed = "Customer jane.doe@example.test (+44 20 7946 0958) saw eventId reused"
	report.Expected = "Card 4111 1111 1111 1111 refund keyed by eventId"
	gap, err := svc.Report(ctx, report, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if gap.Report.Observed != "Customer [redacted-email] ([redacted-phone]) saw eventId reused" || gap.Report.Expected != "Card [redacted-card] refund keyed by eventId" {
		t.Fatalf("returned report = %+v", gap.Report)
	}
	stored, err := svc.Status(ctx, "banking-demo", gap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Report.Observed != gap.Report.Observed || stored.Report.Summary != report.Summary {
		t.Fatalf("stored report = %+v", stored.Report)
	}
	var details string
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT details::text FROM audit_events WHERE action='gap-pii-redacted' AND object_id=$1`, gap.ID).Scan(&details)
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"email", "phone", "payment-card", "observed", "expected"} {
		if !strings.Contains(details, want) {
			t.Fatalf("audit details %s lack %q", details, want)
		}
	}
	for _, leaked := range []string{"jane.doe", "7946", "4111"} {
		if found, err := auditContains(ctx, app, "banking-demo", leaked); err != nil || found {
			t.Fatalf("audit holds %q (err %v)", leaked, err)
		}
	}
	// A clean report writes no redaction record.
	clean, err := svc.Report(ctx, sampleReport("clean-event"), "agent-c")
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action='gap-pii-redacted' AND object_id=$1`, clean.ID).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("clean report audit rows = %d err %v", n, err)
	}
}
