package learning_test

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/google/uuid"
)

// A list read is browsing, not a retrieval: an empty or full list page does
// not move the retrieval no-hit rate or its denominator.
func TestListReadsAreNotRetrievals(t *testing.T) {
	r := newRig(t, 60)
	n0, d0 := rate(t, r.compute(), learning.RetrievalNoHitRate)
	for _, count := range []int{0, 0, 5} {
		r.exec(`INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,operation,created_at)
			VALUES($1,$2,'[list]',$3,'list','2026-11-10T00:00:00Z')`, uuid.NewString(), r.ws, count)
	}
	if n, d := rate(t, r.compute(), learning.RetrievalNoHitRate); n != n0 || d != d0 {
		t.Fatalf("list reads changed the no-hit rate: %d/%d, was %d/%d", n, d, n0, d0)
	}
}
