package publication

import (
	"context"
	"errors"
	"testing"
)

func (f *controlFixture) reconcileOnce(t *testing.T) error {
	t.Helper()
	ctx := context.Background()
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "reconcile"}); err != nil {
		t.Fatal(err)
	}
	done, err := f.svc.Process(ctx)
	if !done {
		t.Fatalf("reconcile was not claimed: %v", err)
	}
	return err
}

func (f *controlFixture) gateRuns(t *testing.T) (receipts, evaluations, candidates int) {
	t.Helper()
	return f.count(t, `SELECT count(*) FROM publication_receipts WHERE workspace_id=$1`),
		f.count(t, `SELECT count(*) FROM evaluation_runs WHERE workspace_id=$1`),
		f.count(t, `SELECT count(*) FROM publication_candidates WHERE workspace_id=$1`)
}

// After a rollback the workspace is held with the head ahead of the served
// release. The scheduled reconcile validates the head once; later ticks end
// as held without staging, scoring or recording another receipt, until the
// inputs change or an operator resumes.
func TestReconcileDoesNotRepeatTheGateForAHeldHead(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	if _, err := f.control.Rollback(ctx, f.req(b.Generation, "bad-release", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	held := f.baseline(t)
	if !held.Held || held.SHA != f.base.SHA {
		t.Fatalf("not rolled back: %+v", held)
	}
	if err := f.reconcileOnce(t); !errors.Is(err, ErrHeld) {
		t.Fatalf("first reconcile: %v", err)
	}
	r1, e1, c1 := f.gateRuns(t)
	for range 3 {
		if err := f.reconcileOnce(t); !errors.Is(err, ErrHeld) {
			t.Fatalf("repeat reconcile: %v", err)
		}
	}
	if r, e, c := f.gateRuns(t); r != r1 || e != e1 || c != c1 {
		t.Fatalf("gate re-ran: receipts %d->%d evaluations %d->%d candidates %d->%d", r1, r, e1, e, c1, c)
	}
	// A passed-while-held result is reused for longer than a rejection.
	f.tamper(t, `UPDATE publication_receipts SET created_at=created_at - interval '31 minutes' WHERE workspace_id=$1`)
	if err := f.reconcileOnce(t); !errors.Is(err, ErrHeld) {
		t.Fatalf("aged held reconcile: %v", err)
	}
	if r, e, c := f.gateRuns(t); r != r1 || e != e1 || c != c1 {
		t.Fatalf("gate re-ran after 31 minutes while held: receipts %d->%d evaluations %d->%d candidates %d->%d", r1, r, e1, e, c1, c)
	}
	if n := f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND trigger='reconcile' AND state='held'`); n != 5 {
		t.Fatalf("held reconcile operations = %d, want 5", n)
	}
	// Changed inputs are evaluated again.
	f.svc.PolicyDigest += "-changed"
	if err := f.reconcileOnce(t); !errors.Is(err, ErrHeld) {
		t.Fatalf("reconcile with new policy: %v", err)
	}
	if r, _, _ := f.gateRuns(t); r != r1+1 {
		t.Fatalf("changed policy did not re-evaluate: receipts %d, want %d", r, r1+1)
	}
	f.svc.PolicyDigest = f.ops.PolicyDigest
	// A resume changes the generation and evaluates for real.
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("resume operation: %t %v", done, err)
	}
	if final := f.baseline(t); final.SHA != b.SHA || final.Held || final.Generation != res.Generation+1 {
		t.Fatalf("resume did not promote the head: %+v", final)
	}
	f.verifyAudit(t)
}

// A head that keeps failing the gate in an unheld workspace is rejected once;
// later scheduled reconciles end as rejected without re-running the gate.
func TestReconcileDoesNotRepeatTheGateForARejectedHead(t *testing.T) {
	f := newControlFixture(t)
	f.commit(redAlpha)
	if err := f.reconcileOnce(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("first reconcile: %v", err)
	}
	r1, e1, _ := f.gateRuns(t)
	if err := f.reconcileOnce(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("repeat reconcile: %v", err)
	}
	if r, e, _ := f.gateRuns(t); r != r1 || e != e1 {
		t.Fatalf("gate re-ran: receipts %d->%d evaluations %d->%d", r1, r, e1, e)
	}
	// A rejection is reused for 30 minutes only, so a head rejected while
	// evidence was briefly unavailable heals without an operator.
	f.tamper(t, `UPDATE publication_receipts SET created_at=created_at - interval '31 minutes' WHERE workspace_id=$1`)
	if err := f.reconcileOnce(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("reconcile after the rejection window: %v", err)
	}
	if r, _, _ := f.gateRuns(t); r != r1+1 {
		t.Fatalf("an old rejection was reused: receipts %d, want %d", r, r1+1)
	}
	r1++
	// An explicit request still runs the whole gate.
	if _, err := f.svc.RequestRelease(context.Background(), Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(context.Background()); !done || !errors.Is(err, ErrRejected) {
		t.Fatalf("operator request: %t %v", done, err)
	}
	if r, _, _ := f.gateRuns(t); r != r1+1 {
		t.Fatalf("operator request did not re-evaluate: receipts %d, want %d", r, r1+1)
	}
	if after := f.baseline(t); after != f.base {
		t.Fatalf("active release changed: %+v", after)
	}
}
