package publication

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func (f *controlFixture) commit(mutate func(map[string]string)) string {
	files := f.forge.Files()
	mutate(files)
	return f.forge.HumanCommit(files)
}

func redAlpha(files map[string]string) {
	files["alpha.md"] = strings.ReplaceAll(files["alpha.md"], "`teal`", "`red`")
}

// dropPages removes every page a critical case needs. A removal is not
// withheld, so the whole head fails the retrieval gate.
func dropPages(files map[string]string) {
	for _, name := range []string{"alpha.md", "beta.md", "gamma.md"} {
		delete(files, name)
	}
}

func restoreAlpha(files map[string]string) {
	files["alpha.md"] = strings.ReplaceAll(files["alpha.md"], "`blue`", "`teal`")
}

type controlEventRow struct{ kind, outcome, code, actor string }

func (f *controlFixture) events(t *testing.T) []controlEventRow {
	t.Helper()
	var out []controlEventRow
	err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT kind,outcome,outcome_code,actor FROM publication_control_events WHERE workspace_id=$1 ORDER BY seq`, f.svc.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row controlEventRow
			if err := rows.Scan(&row.kind, &row.outcome, &row.code, &row.actor); err != nil {
				return err
			}
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// rolledBack publishes B, then rolls back to A while quarantining B.
func (f *controlFixture) rolledBack(t *testing.T) (a, b Baseline) {
	t.Helper()
	b = f.publish(t, blueAlpha)
	req := f.req(b.Generation, "bad-release", f.base.SHA)
	req.QuarantinePrevious = true
	if _, err := f.control.Rollback(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	return f.baseline(t), b
}

// 25-E: a stale generation cannot resume, and resume is refused while the head
// still carries quarantined content. Both leave the workspace held.
func Test25EResumeRejectsStaleGenerationAndQuarantinedHead(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	held, b := f.rolledBack(t)
	if _, err := f.control.Resume(ctx, f.req(held.Generation-1, "remediation-reviewed", "")); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale generation: %v", err)
	}
	// The head is still B, which is quarantined.
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if !errors.Is(err, ErrResumeRejected) || res.Outcome != "quarantined-release" {
		t.Fatalf("quarantined head: %+v %v", res, err)
	}
	// A descendant that still carries the invalid change is denied by content,
	// not merely by ancestry.
	f.commit(blueBeta)
	if res, err = f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", "")); !errors.Is(err, ErrResumeRejected) || res.Outcome != "quarantined-change" {
		t.Fatalf("descendant with invalid change: %+v %v", res, err)
	}
	after := f.baseline(t)
	if after != held || f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND trigger='resume'`) != 0 {
		t.Fatalf("failed resume changed state: %+v", after)
	}
	events := f.events(t)
	if last := events[len(events)-1]; last.kind != "resume" || last.outcome != "rejected" || last.code != "quarantined-change" {
		t.Fatalf("events %+v", events)
	}
	if _, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", "")); !errors.Is(err, ErrResumeRejected) {
		t.Fatalf("repeat: %v", err)
	}
	_ = b
}

// 25-E: a reviewed remediation passes the full gate. Resume leaves the
// previous release active until the queued operation promotes it.
func Test25EResumePromotesReviewedRemediation(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	held, b := f.rolledBack(t)
	remediation := f.commit(func(files map[string]string) {
		restoreAlpha(files)
		blueBeta(files)
	})
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if err != nil || res.OperationID == "" {
		t.Fatalf("resume: %+v %v", res, err)
	}
	pending := f.baseline(t)
	if pending.Held || pending.SHA != f.base.SHA || pending.Generation != held.Generation+1 || res.Generation != pending.Generation {
		t.Fatalf("pending state %+v (held was %+v)", pending, held)
	}
	status, err := f.svc.Status(ctx)
	if err != nil || len(status.PendingOperations) != 1 || status.PendingOperations[0] != res.OperationID || status.Mode != "normal" {
		t.Fatalf("status %+v %v", status, err)
	}
	if done, err := f.restart(t).Process(ctx); !done || err != nil {
		t.Fatalf("worker: %t %v", done, err)
	}
	final := f.baseline(t)
	if final.SHA != remediation || final.Held || final.Generation != pending.Generation+1 {
		t.Fatalf("final %+v", final)
	}
	if final.SHA == b.SHA {
		t.Fatal("the quarantined release was republished")
	}
	if f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL`, b.SHA) != 1 {
		t.Fatal("resume must not clear a quarantine")
	}
	// An identical retry replays the first result and queues nothing new.
	again, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if err != nil || !again.Replayed || again.OperationID != res.OperationID || again.EventID != res.EventID {
		t.Fatalf("replay %+v %v", again, err)
	}
	if f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND trigger='resume'`) != 1 {
		t.Fatal("replay queued another operation")
	}
	if _, err := f.control.Resume(ctx, f.req(final.Generation, "remediation-reviewed", "")); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("resume in normal mode: %v", err)
	}
	f.verifyAudit(t)
}

// 25-E: a head that fails evaluation keeps the workspace held.
func Test25EFailedEvaluationStaysHeld(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	held, _ := f.rolledBack(t)
	f.commit(dropPages)
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if !errors.Is(err, ErrResumeRejected) || res.Outcome != "critical-retrieval" {
		t.Fatalf("failing head: %+v %v", res, err)
	}
	if after := f.baseline(t); after != held {
		t.Fatalf("state changed: %+v", after)
	}
	events := f.events(t)
	if last := events[len(events)-1]; last.outcome != "rejected" || last.code != res.Outcome {
		t.Fatalf("events %+v", events)
	}
}

// 25-E: if the head turns bad after resume but before promotion, the worker
// rejects the operation and re-enters held in the same transaction.
func Test25EWorkerReentersHoldWhenResumedEvaluationFails(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	held, _ := f.rolledBack(t)
	f.commit(func(files map[string]string) {
		restoreAlpha(files)
		blueBeta(files)
	})
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(dropPages)
	worker := f.restart(t)
	if done, err := worker.Process(ctx); !done || !errors.Is(err, ErrRejected) {
		t.Fatalf("worker: %t %v", done, err)
	}
	after := f.baseline(t)
	if !after.Held || after.SHA != f.base.SHA || after.Generation != res.Generation+1 {
		t.Fatalf("not re-held: %+v", after)
	}
	status, err := worker.Status(ctx)
	if err != nil || status.HoldReasonCode != "resume-validation-failed" || status.HoldActor != "publication-worker" || len(status.PendingOperations) != 0 {
		t.Fatalf("status %+v %v", status, err)
	}
	events := f.events(t)
	if last := events[len(events)-1]; last.kind != "hold" || last.actor != "publication-worker" {
		t.Fatalf("events %+v", events)
	}
	f.verifyAudit(t)
}

// 25-E: when the changed content of a quarantined commit cannot be identified,
// every descendant is denied until the operator clears the quarantine, and
// clearing needs a passing validation of the quarantined commit itself.
func Test25EUnresolvedQuarantineAndClear(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	b := f.publish(t, blueAlpha)
	forge := &treeFailForge{Memory: f.forge, mu: map[string]bool{b.SHA: true}}
	f.useForge(forge)
	res, err := f.control.Quarantine(ctx, f.req(b.Generation, "security-review", b.SHA))
	if err != nil || res.ActiveSHA != f.base.SHA {
		t.Fatalf("quarantine %+v %v", res, err)
	}
	status, err := f.svc.Status(ctx)
	if err != nil || len(status.Quarantines) != 1 || status.Quarantines[0].Resolved {
		t.Fatalf("quarantine must be recorded unresolved: %+v %v", status, err)
	}
	forge.mu = nil
	f.commit(restoreAlpha)
	held := f.baseline(t)
	if got, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", "")); !errors.Is(err, ErrResumeRejected) || got.Outcome != "quarantined-descendant" {
		t.Fatalf("descendant of unresolved quarantine: %+v %v", got, err)
	}
	cleared, err := f.control.ClearQuarantine(ctx, f.req(held.Generation, "false-positive", b.SHA))
	if err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if after.SHA != f.base.SHA || !after.Held || after.Generation != held.Generation+1 || cleared.Generation != after.Generation {
		t.Fatalf("clearing must not publish or resume: %+v", after)
	}
	if f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NOT NULL AND receipt_id IS NOT NULL`, b.SHA) != 1 {
		t.Fatal("clearance did not record its validation receipt")
	}
	if _, err := f.control.ClearQuarantine(ctx, f.req(after.Generation, "false-positive", b.SHA)); !errors.Is(err, ErrNoQuarantine) {
		t.Fatalf("second clear: %v", err)
	}
	if _, err := f.control.Resume(ctx, f.req(after.Generation, "remediation-reviewed", "")); err != nil {
		t.Fatalf("resume after clearing: %v", err)
	}
}

// 25-E: clearing requires the quarantined commit itself to pass every gate.
func Test25EClearQuarantineNeedsPassingValidation(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	bad := f.commit(redAlpha)
	if _, err := f.control.Quarantine(ctx, f.req(f.base.Generation, "bad-release", bad)); err != nil {
		t.Fatal(err)
	}
	gen := f.baseline(t).Generation
	res, err := f.control.ClearQuarantine(ctx, f.req(gen, "false-positive", bad))
	if !errors.Is(err, ErrClearRejected) || res.Outcome != WithheldClaims {
		t.Fatalf("clear: %+v %v", res, err)
	}
	if f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL`, bad) != 1 {
		t.Fatal("a failed validation cleared the quarantine")
	}
	if f.baseline(t).Generation != gen {
		t.Fatal("a rejected command changed the generation")
	}
}

// Bootstrap: a new workspace starts held with no release, nothing is served,
// and the resume procedure installs the first verified release.
func Test25EBootstrapResumeInstallsFirstVerifiedRelease(t *testing.T) {
	svc, _ := heldPublicationService(t)
	admin, _ := testutil.OpenMigrated(t)
	ctx := t.Context()
	f := &controlFixture{svc: svc, forge: svc.Forge.(*publish.Memory), admin: admin}
	f.ops = f.operatorService(t, svc.Forge)
	operator, err := NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	if f.control, err = NewControl(f.ops, operator); err != nil {
		t.Fatal(err)
	}
	if hits, err := svc.Index.Search(ctx, svc.Workspace, "pipeline protocol", "", 3); len(hits) != 0 {
		t.Fatalf("a workspace without a verified release must not serve knowledge: %+v %v", hits, err)
	}
	status, err := svc.Status(ctx)
	if err != nil || status.Mode != "held" || status.ActiveSHA != "" || status.ActiveReleaseID != "" {
		t.Fatalf("status %+v %v", status, err)
	}
	// A held bootstrap validates privately and cannot promote.
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if done, err := svc.Process(ctx); !done || !errors.Is(err, ErrHeld) {
		t.Fatalf("held bootstrap: %t %v", done, err)
	}
	if got := f.baseline(t); got.ReleaseID != "" {
		t.Fatalf("release installed while held: %+v", got)
	}
	res, err := f.control.Resume(ctx, f.req(status.Generation, "remediation-reviewed", ""))
	if err != nil || res.OperationID == "" {
		t.Fatalf("resume %+v %v", res, err)
	}
	if done, err := svc.Process(ctx); !done || err != nil {
		t.Fatalf("promotion: %t %v", done, err)
	}
	active := f.baseline(t)
	if active.ReleaseID == "" || active.Held || active.SHA == "" {
		t.Fatalf("active %+v", active)
	}
	if hits, err := svc.Index.Search(ctx, svc.Workspace, "pipeline protocol", "", 3); err != nil || len(hits) == 0 || hits[0].Revision != active.SHA {
		t.Fatalf("served %+v %v", hits, err)
	}
	after, err := svc.Status(ctx)
	if err != nil || after.ActiveReleaseID != active.ReleaseID || after.ActiveSHA != active.SHA || after.RetrievalUnavailable {
		t.Fatalf("status after bootstrap %+v %v", after, err)
	}
}

// Quarantined content is denied by its digest at any path: a fix-forward that
// moves the invalid file unchanged is still refused.
func TestQuarantinedContentIsDeniedAfterARename(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	held, _ := f.rolledBack(t)
	f.commit(func(files map[string]string) {
		files["alpha-moved.md"] = files["alpha.md"]
		delete(files, "alpha.md")
	})
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if !errors.Is(err, ErrResumeRejected) || res.Outcome != "quarantined-change" {
		t.Fatalf("moved invalid content: %+v %v", res, err)
	}
}

// A rollback over two releases that quarantines the previous one denies only
// what that release introduced: a fix-forward that reverts it and keeps the
// good intermediate release's change resumes.
func TestRollbackQuarantinePreviousAcrossTwoReleases(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.publish(t, blueAlpha)      // R2, good
	r3 := f.publish(t, blueBeta) // R3, bad
	req := f.req(r3.Generation, "bad-release", f.base.SHA)
	req.QuarantinePrevious = true
	if _, err := f.control.Rollback(ctx, req); err != nil {
		t.Fatal(err)
	}
	held := f.baseline(t)
	var raw string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(invalid_digests::text,'') FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2`, f.svc.Workspace, r3.SHA).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "beta.md") || strings.Contains(raw, "alpha.md") {
		t.Fatalf("quarantined digests %s", raw)
	}
	// Revert R3 only: alpha keeps R2's valid change.
	head := f.commit(func(files map[string]string) {
		files["beta.md"] = strings.ReplaceAll(files["beta.md"], "`blue`", "`teal`")
	})
	res, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", ""))
	if err != nil || res.OperationID == "" {
		t.Fatalf("resume: %+v %v", res, err)
	}
	if done, err := f.restart(t).Process(ctx); !done || err != nil {
		t.Fatalf("worker: %t %v", done, err)
	}
	if final := f.baseline(t); final.SHA != head {
		t.Fatalf("final %+v, want %s", final, head)
	}
}

// A rollback that quarantines the previous release revalidates the target with
// that quarantine applied: a target carrying the content the quarantine denies
// is refused, and nothing is quarantined or switched.
func TestRollbackQuarantinePreviousRefusesTargetCarryingDeniedContent(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	r1 := f.base
	r2 := f.publish(t, blueAlpha) // R2: alpha blue
	// Roll back to R1, then resume onto R3, which restores R1's alpha. R3 is
	// grounded against R1, so it publishes.
	if _, err := f.control.Rollback(ctx, f.req(r2.Generation, "maintenance", r1.SHA)); err != nil {
		t.Fatal(err)
	}
	r3sha := f.commit(restoreAlpha)
	if _, err := f.control.Resume(ctx, f.req(f.baseline(t).Generation, "remediation-reviewed", "")); err != nil {
		t.Fatal(err)
	}
	if done, err := f.restart(t).Process(ctx); !done || err != nil {
		t.Fatalf("worker: %t %v", done, err)
	}
	r3 := f.baseline(t)
	if r3.SHA != r3sha {
		t.Fatalf("active %+v, want %s", r3, r3sha)
	}
	// Quarantining R3 denies what it introduced relative to R2: R1's alpha.
	req := f.req(r3.Generation, "bad-release", r1.SHA)
	req.QuarantinePrevious = true
	_, err := f.control.Rollback(ctx, req)
	if code := targetCode(t, err); code != "revalidation-quarantined-change" {
		t.Fatalf("code %q (%v)", code, err)
	}
	after := f.baseline(t)
	if after.SHA != r3.SHA || !after.Held || after.ReleaseID != r3.ReleaseID {
		t.Fatalf("refused rollback moved the pointer: %+v", after)
	}
	if n := f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("refused rollback recorded %d quarantines", n)
	}
}
