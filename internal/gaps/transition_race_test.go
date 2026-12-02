package gaps_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

// Two concurrent transitions out of the same state are serialised: one wins
// and the others see the new state and are refused. The history records one
// move out of "new".
func TestConcurrentTransitionsAreSerialised(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	resetGaps(t, "banking-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	g, err := svc.Report(ctx, sampleReport("race-event"), "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = svc.Transition(ctx, "banking-demo", g.ID, domain.StateRejected, "operator", "race")
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, gaps.ErrConflict):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d transitions succeeded, want 1", ok)
	}
	events, err := svc.Events(ctx, "banking-demo", g.ID)
	if err != nil {
		t.Fatal(err)
	}
	fromNew := 0
	for _, e := range events {
		if e.From == domain.StateNew {
			fromNew++
		}
	}
	if fromNew != 1 {
		t.Fatalf("events out of new = %d: %+v", fromNew, events)
	}
}
