package gaps_test

import (
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

// The in-memory store applies the same workspace, secret and personal-data
// gates as the PostgreSQL service.
func TestMemoryAppliesTheServiceGates(t *testing.T) {
	ctx := t.Context()
	m := gaps.NewMemory()
	alice := auth.Principal{WorkspaceID: "banking-demo", ActorID: "alice"}

	secret := sampleReport("memory-secret")
	secret.Observed = "leaked AKIAIOSFODNN7EXAMPLE in the trace"
	if _, err := m.ReportAs(ctx, secret, "", alice); !errors.Is(err, gaps.ErrSecret) {
		t.Fatalf("secret err = %v", err)
	}
	if _, err := m.Report(ctx, secret, "agent-a"); !errors.Is(err, gaps.ErrSecret) {
		t.Fatalf("secret via Report err = %v", err)
	}

	other := alice
	other.WorkspaceID = "other"
	if _, err := m.ReportAs(ctx, sampleReport("memory-cross"), "", other); !errors.Is(err, traces.ErrNotFound) {
		t.Fatalf("cross-workspace err = %v", err)
	}

	pii := sampleReport("memory-pii")
	pii.Observed = "Customer jane.doe@example.test (+44 20 7946 0958) saw eventId reused"
	gap, err := m.ReportAs(ctx, pii, "", alice)
	if err != nil {
		t.Fatal(err)
	}
	if gap.Report.Observed != "Customer [redacted-email] ([redacted-phone]) saw eventId reused" {
		t.Fatalf("returned report = %+v", gap.Report)
	}
	stored, err := m.Status(ctx, "banking-demo", gap.ID)
	if err != nil || stored.Report.Observed != gap.Report.Observed {
		t.Fatalf("stored report = %+v err=%v", stored.Report, err)
	}
}
