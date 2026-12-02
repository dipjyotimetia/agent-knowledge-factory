package procedure_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
)

// Every linked candidate gets a receipt, not only the first page of them.
func TestSyncReceiptsPagesThroughAllLinkedCandidates(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 3; i++ {
		task := "task-" + string(rune('a'+i))
		for j, id := range []string{"1", "2", "3"} {
			run := verified(task+id, "qe-"+id, 10+10*j+i)
			run.Task = task
			r.ingest(t, run)
		}
	}
	r.drain(t)
	r.dispatch(t)
	want := r.count(t, `SELECT count(*) FROM candidate_gap_links WHERE workspace_id=$1 AND gap_id IS NOT NULL`, r.ws)
	if want != 3 {
		t.Fatalf("linked candidates = %d, want 3", want)
	}
	defer procedure.SetReceiptPageSize(1)()
	res, err := r.store.SyncReceipts(context.Background(), r.discClock.now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != want {
		t.Fatalf("created %d receipts, want %d", res.Created, want)
	}
	if got := r.count(t, `SELECT count(*) FROM procedure_synthesis_receipts WHERE workspace_id=$1`, r.ws); got != want {
		t.Fatalf("receipts = %d, want %d", got, want)
	}
}
