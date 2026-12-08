package notify

import (
	"testing"
	"time"
)

// A tick delivers its claims one after another. Even when every delivery runs
// to its timeout, the batch must end well inside the claim lease, or another
// worker replica could claim and deliver the same notification again.
func TestClaimBatchFitsInsideTheLease(t *testing.T) {
	const margin = 30 * time.Second
	if worst := time.Duration(claimBatch) * requestTimeout; worst > claimLease-margin {
		t.Fatalf("%d deliveries at %s can take %s, the lease is %s", claimBatch, requestTimeout, worst, claimLease)
	}
}
