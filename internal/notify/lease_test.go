package notify

import (
	"net/url"
	"testing"
	"time"
)

// A tick delivers its claims one after another. Even when every delivery runs
// to the timeout of the client the deliverer actually uses, the batch must end
// well inside the claim lease, or another worker replica could claim and
// deliver the same notification again.
func TestClaimBatchFitsInsideTheLease(t *testing.T) {
	const margin = 30 * time.Second
	d := newDeliverer(nil, "ws", []Subscriber{{Name: "hook", URL: &url.URL{Scheme: "https", Host: "hooks.example"}}}, 3, time.Minute, false)
	per := d.client.Timeout
	if per <= 0 {
		t.Fatal("the delivery client has no timeout, so a batch has no bound")
	}
	if worst := time.Duration(claimBatch) * per; worst > claimLease-margin {
		t.Fatalf("%d deliveries at %s can take %s, the lease is %s", claimBatch, per, worst, claimLease)
	}
}
