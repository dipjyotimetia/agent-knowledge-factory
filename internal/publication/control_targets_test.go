package publication

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// treeFailForge fails reads of selected commits to model a forge outage.
type treeFailForge struct {
	*publish.Memory
	mu   map[string]bool
	fail bool
}

// divergedForge reports that no commit is an ancestor of the head, as after a
// force-push of the default branch.
type divergedForge struct{ *publish.Memory }

func (divergedForge) IsAncestor(context.Context, string, string) (bool, error) { return false, nil }

func (g *treeFailForge) Tree(ctx context.Context, sha string) (map[string]string, error) {
	if g.fail || g.mu[sha] {
		return nil, errors.New("forge unavailable")
	}
	return g.Memory.Tree(ctx, sha)
}

func targetCode(t *testing.T, err error) string {
	t.Helper()
	var target *TargetError
	if !errors.Is(err, ErrRollbackTarget) || !errors.As(err, &target) {
		t.Fatalf("not a rollback target refusal: %v", err)
	}
	return target.Code
}

// 25-C: only a previously approved, still-trusted release of this workspace
// can be a rollback target. A refused rollback leaves the workspace held and
// the active pointer unchanged.
func Test25CRollbackTargetSelection(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *controlFixture, a, b Baseline) string
		code  string
	}{
		{"unknown commit", func(*testing.T, *controlFixture, Baseline, Baseline) string { return strings.Repeat("c", 40) }, "unknown-release"},
		{"staged but never promoted", func(t *testing.T, f *controlFixture, a, b Baseline) string {
			ctx := context.Background()
			files := f.forge.Files()
			blueBeta(files)
			head := f.forge.HumanCommit(files)
			if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
				t.Fatal(err)
			}
			op, err := f.svc.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := f.svc.evaluate(ctx, op, "", b, head, files)
			if err != nil {
				t.Fatal(err)
			}
			if f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, "candidate:"+receipt.CandidateID) == 0 {
				t.Fatal("candidate was not staged")
			}
			return head
		}, "unknown-release"},
		{"release of another workspace", func(t *testing.T, _ *controlFixture, _, _ Baseline) string {
			other := newControlFixture(t)
			return other.publish(t, blueBeta).SHA
		}, "unknown-release"},
		{"quarantined", func(t *testing.T, f *controlFixture, a, b Baseline) string {
			if _, err := f.control.Quarantine(context.Background(), f.req(b.Generation, "bad-release", a.SHA)); err != nil {
				t.Fatal(err)
			}
			return a.SHA
		}, "quarantined"},
		{"failed receipt", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.tamper(t, `UPDATE publication_receipts SET outcome='rejected' WHERE workspace_id=$1
				AND candidate_id=(SELECT receipt_id FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$2)`, a.SHA)
			return a.SHA
		}, "invalid-receipt"},
		{"tree digest mismatch", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.tamper(t, `UPDATE knowledge_releases SET tree_digest='tampered' WHERE workspace_id=$1 AND git_sha=$2`, a.SHA)
			return a.SHA
		}, "tree-mismatch"},
		{"forge cannot verify", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.useForge(&treeFailForge{Memory: f.forge, mu: map[string]bool{a.SHA: true}})
			return a.SHA
		}, "unverifiable"},
		{"history diverged from the default branch", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.useForge(divergedForge{Memory: f.forge})
			return a.SHA
		}, "history-diverged"},
		{"source authority revoked since install", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.ops.Sources = func(context.Context) (EvidenceSet, error) { return EvidenceSet{}, nil }
			return a.SHA
		}, "revalidation-source-access"},
		{"already active", func(t *testing.T, f *controlFixture, _, b Baseline) string { return b.SHA }, "already-active"},
		{"index pruned by retention", func(t *testing.T, f *controlFixture, a, _ Baseline) string {
			f.tamper(t, `UPDATE knowledge_releases SET pruned_at=now() WHERE workspace_id=$1 AND git_sha=$2`, a.SHA)
			return a.SHA
		}, "pruned"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newControlFixture(t)
			ctx := context.Background()
			a := f.base
			b := f.publish(t, blueAlpha)
			target := tc.setup(t, f, a, b)
			before := f.baseline(t)
			_, err := f.control.Rollback(ctx, f.req(before.Generation, "bad-release", target))
			if code := targetCode(t, err); code != tc.code {
				t.Fatalf("refused with %q, want %q (%v)", code, tc.code, err)
			}
			after := f.baseline(t)
			if after.SHA != b.SHA || after.ReleaseID != b.ReleaseID || !after.Held || after.Generation != before.Generation+1 && !before.Held {
				t.Fatalf("pointer or hold wrong after refusal: before %+v after %+v", before, after)
			}
			// The failed rollback left the hold in force, so nothing else can
			// replace the active release either.
			if _, err := f.svc.promote(ctx, operation{}, uuid.NewString(), after.Generation); err == nil {
				t.Fatal("promotion was possible after a refused rollback")
			}
		})
	}
	t.Run("malformed identifiers", func(t *testing.T) {
		f := newControlFixture(t)
		for _, sha := range []string{"", "abc", "candidate:" + uuid.NewString(), strings.Repeat("A", 40), strings.Repeat("a", 41)} {
			if _, err := f.control.Rollback(context.Background(), f.req(f.base.Generation, "bad-release", sha)); !errors.Is(err, ErrControlInput) {
				t.Fatalf("%q: %v", sha, err)
			}
		}
		if _, err := f.control.Rollback(context.Background(), ControlRequest{Reason: "bad-release", SHA: f.base.SHA}); !errors.Is(err, ErrControlInput) {
			t.Fatalf("missing generation: %v", err)
		}
		if _, err := f.control.Rollback(context.Background(), f.req(f.base.Generation, "free text", f.base.SHA)); !errors.Is(err, ErrControlInput) {
			t.Fatalf("free-text reason: %v", err)
		}
		if got := f.baseline(t); got != f.base {
			t.Fatalf("invalid input changed state: %+v", got)
		}
	})
	t.Run("approved previous revision succeeds", func(t *testing.T) {
		f := newControlFixture(t)
		b := f.publish(t, blueAlpha)
		if _, err := f.control.Rollback(context.Background(), f.req(b.Generation, "bad-release", f.base.SHA)); err != nil {
			t.Fatal(err)
		}
		if got := f.baseline(t); got.SHA != f.base.SHA || !got.Held {
			t.Fatalf("%+v", got)
		}
	})
}

func (f *controlFixture) tamper(t *testing.T, query string, args ...any) {
	t.Helper()
	err := f.admin.WithWorkspace(context.Background(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, append([]any{f.svc.Workspace}, args...)...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 25-D: quarantining the active release moves atomically to a revalidated safe
// release, or fails closed. Quarantined content never reaches a public read.
func Test25DQuarantineActiveServesSafeRelease(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	shaA := f.base.SHA
	b := f.publish(t, blueAlpha)
	reads := make(chan string, 4096)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			item, err := f.svc.Index.Published().Get(ctx, f.svc.Workspace, "kb://release/alpha", "")
			if err != nil {
				reads <- "error:" + err.Error()
				return
			}
			reads <- item.Revision
		}
	}()
	res, err := f.control.Quarantine(ctx, f.req(b.Generation, "incident", b.SHA))
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	close(reads)
	sawA := false
	for revision := range reads {
		switch revision {
		case b.SHA:
			if sawA {
				t.Fatal("quarantined revision was served after the safe release")
			}
		case shaA:
			sawA = true
		default:
			t.Fatalf("read observed %q", revision)
		}
	}
	after := f.baseline(t)
	if res.ActiveSHA != shaA || after.SHA != shaA || !after.Held || after.Generation != b.Generation+1 || res.RetrievalUnavailable {
		t.Fatalf("result %+v baseline %+v", res, after)
	}
	if _, err := f.svc.Index.Published().Get(ctx, f.svc.Workspace, "kb://release/alpha", b.SHA); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("historical read of a quarantined revision: %v", err)
	}
	hits, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline protocol", "", 10)
	if err != nil || len(hits) == 0 {
		t.Fatalf("search %v %v", hits, err)
	}
	for _, hit := range hits {
		item, err := f.svc.Index.Get(ctx, f.svc.Workspace, hit.URI, "")
		if err != nil || item.Revision != shaA || strings.Contains(item.Body, "`blue`") {
			t.Fatalf("quarantined content served: %+v %v", item, err)
		}
	}
	if f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, b.SHA) == 0 {
		t.Fatal("quarantined rows must be retained for forensics")
	}
	if f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL`, b.SHA) != 1 {
		t.Fatal("quarantine was not recorded")
	}
	// The quarantined commit is not a promotable head, nor a rollback target.
	if _, err := f.control.Rollback(ctx, f.req(after.Generation, "other", b.SHA)); targetCode(t, err) != "quarantined" {
		t.Fatalf("rollback to quarantined: %v", err)
	}
}

func Test25DQuarantineFailsClosedWithoutSafeRelease(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	res, err := f.control.Quarantine(ctx, f.req(f.base.Generation, "incident", f.base.SHA))
	if err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if !res.RetrievalUnavailable || after.SHA != "" || after.ReleaseID != "" || !after.Held {
		t.Fatalf("result %+v baseline %+v", res, after)
	}
	reader := f.svc.Index.Published()
	for _, revision := range []string{"", f.base.SHA} {
		if hits, err := reader.SearchRevision(ctx, f.svc.Workspace, "pipeline protocol", "", 5, revision); !errors.Is(err, index.ErrUnavailable) || len(hits) != 0 {
			t.Fatalf("search %q: %v %v", revision, hits, err)
		}
		if item, err := reader.Get(ctx, f.svc.Workspace, "kb://release/alpha", revision); !errors.Is(err, index.ErrUnavailable) || item.Body != "" {
			t.Fatalf("get %q: %+v %v", revision, item, err)
		}
	}
	status, err := f.svc.Status(ctx)
	if err != nil || !status.RetrievalUnavailable || status.Mode != "held" || len(status.Quarantines) != 1 {
		t.Fatalf("status %+v %v", status, err)
	}
	if _, _, err := f.svc.ProposalBase(ctx); !errors.Is(err, ErrHeld) {
		t.Fatalf("proposal base while unavailable: %v", err)
	}
	// No path republishes the quarantined commit.
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err == nil {
		t.Fatalf("process %t %v", done, err)
	}
	if got := f.baseline(t); got.SHA != "" {
		t.Fatalf("pointer restored: %+v", got)
	}
}

// 25-D: a descendant that carries the quarantined content is itself affected.
func Test25DQuarantineCoversDescendantsThatContainInvalidContent(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	c := f.publish(t, blueBeta)
	res, err := f.control.Quarantine(ctx, f.req(c.Generation, "bad-release", b.SHA))
	if err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if res.ActiveSHA != f.base.SHA || after.SHA != f.base.SHA || !after.Held {
		t.Fatalf("active release contained quarantined content but was kept: %+v %+v", res, after)
	}
	item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", "")
	if err != nil || strings.Contains(item.Body, "`blue`") {
		t.Fatalf("served %+v %v", item, err)
	}
}

// A quarantine of an older commit that the active tree does not contain
// changes nothing that is served and does not hold publication.
func Test25DUnrelatedQuarantineDoesNotDisturbActiveRelease(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	res, err := f.control.Quarantine(ctx, f.req(b.Generation, "other", f.base.SHA))
	if err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if res.ActiveSHA != b.SHA || after.SHA != b.SHA || after.Held || after.Generation != b.Generation+1 {
		t.Fatalf("result %+v baseline %+v", res, after)
	}
}

// 25-D recovery: after retrieval was disabled, an operator can clear a false
// positive and roll back to a release that revalidates. Retrieval returns.
func Test25DRecoverFromDisabledRetrievalByRollback(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	if _, err := f.control.Quarantine(ctx, f.req(b.Generation, "incident", b.SHA)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Quarantine(ctx, f.req(f.baseline(t).Generation, "incident", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline protocol", "", 3); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("expected unavailable: %v", err)
	}
	// A is the root commit, so its quarantine could not name changed content
	// and denies every descendant, including B, until it is cleared.
	if _, err := f.control.Rollback(ctx, f.req(f.baseline(t).Generation, "maintenance", f.base.SHA)); targetCode(t, err) != "quarantined" {
		t.Fatalf("rollback to a quarantined root: %v", err)
	}
	// A revalidates under the current gate, so clear it and serve it again.
	if _, err := f.control.ClearQuarantine(ctx, f.req(f.baseline(t).Generation, "false-positive", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Rollback(ctx, f.req(f.baseline(t).Generation, "maintenance", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if after.SHA != f.base.SHA || !after.Held {
		t.Fatalf("%+v", after)
	}
	hits, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline protocol", "", 3)
	if err != nil || len(hits) == 0 || hits[0].Revision != f.base.SHA {
		t.Fatalf("retrieval did not return: %+v %v", hits, err)
	}
	if status, err := f.svc.Status(ctx); err != nil || status.RetrievalUnavailable || len(status.Quarantines) != 1 {
		t.Fatalf("status %+v %v", status, err)
	}
	f.verifyAudit(t)
}

// 25-D and 33-D: quarantining the active release when every older release
// carries a withdrawn URI fails closed. Before, findSafe chose a target that
// switchTx then refused, and the whole quarantine rolled back: no quarantine,
// no hold, and the bad release kept being served.
func Test25DQuarantineFailsClosedWhenSafeTargetsCarryAWithdrawal(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	f.publish(t, blueAlpha)
	c := f.publish(t, blueBeta)
	f.withdraw(t, "kb://release/gamma")
	gen := f.baseline(t).Generation
	res, err := f.control.Quarantine(ctx, f.req(gen, "incident", c.SHA))
	if err != nil {
		t.Fatalf("quarantine of the active release failed: %v", err)
	}
	after := f.baseline(t)
	if !res.RetrievalUnavailable || after.SHA != "" || !after.Held {
		t.Fatalf("result %+v baseline %+v", res, after)
	}
	if f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL`, c.SHA) != 1 {
		t.Fatal("quarantine was not recorded")
	}
	f.verifyAudit(t)
}

// The belt-and-braces path: a target that passed findSafe but is refused
// under the lock is reported as not switched, with nothing written, so the
// caller can fail closed in the same transaction.
func Test25DTrySwitchRefusedTargetDoesNotAbort(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	plan, err := f.control.prepareTarget(ctx, f.base.SHA, b.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.withdraw(t, "kb://release/gamma")
	err = f.ops.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		st, err := f.control.lock(ctx, tx)
		if err != nil {
			return err
		}
		switched, _, err := f.control.trySwitchTx(ctx, tx, st, plan, "incident")
		if err != nil {
			return err
		}
		if switched {
			t.Error("a target carrying a withdrawn item was switched to")
		}
		// The transaction is still usable after the refused savepoint.
		var one int
		return tx.QueryRow(ctx, `SELECT 1`).Scan(&one)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.baseline(t); got.SHA != b.SHA {
		t.Fatalf("pointer moved: %+v", got)
	}
}

// 25-E: a quarantined commit whose change only deletes a file has no content
// to deny by digest, so it is recorded unresolved and its descendants that
// still lack the file are denied by ancestry.
func Test25EDeletionOnlyQuarantineIsUnresolved(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	bad := f.commit(func(files map[string]string) { delete(files, "gamma.md") })
	if _, err := f.control.Quarantine(ctx, f.req(f.base.Generation, "incident", bad)); err != nil {
		t.Fatal(err)
	}
	status, err := f.svc.Status(ctx)
	if err != nil || len(status.Quarantines) != 1 || status.Quarantines[0].Resolved {
		t.Fatalf("a deletion-only quarantine must be unresolved: %+v %v", status, err)
	}
	files := f.forge.Files()
	blueAlpha(files)
	child := f.forge.HumanCommit(files)
	if _, ok := files["gamma.md"]; ok {
		t.Fatal("fixture: the descendant should still lack gamma.md")
	}
	code, err := f.svc.quarantineGate(ctx, operation{}, child, files)
	if err != nil || code != "quarantined-descendant" {
		t.Fatalf("descendant that still lacks the deleted file: %q %v", code, err)
	}
}

// 25-F: a rollback that moves forward again restores the proof that the
// earlier rollback made inactive. Rolling back with QuarantinePrevious
// invalidates the quarantined release's proof, as Quarantine does.
func Test25FRollbackForwardRestoresProof(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	b := f.publish(t, blueAlpha)
	gap := f.verifiedGap(t, "retrieval", b.ReleaseID)
	if _, err := f.control.Rollback(ctx, f.req(b.Generation, "maintenance", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, gap); err != nil || ok || why != "inactive" {
		t.Fatalf("after rollback: %t %q %v", ok, why, err)
	}
	if _, err := f.control.Rollback(ctx, f.req(f.baseline(t).Generation, "maintenance", b.SHA)); err != nil {
		t.Fatal(err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, gap); err != nil || !ok {
		t.Fatalf("after rolling forward to the proven release: %t %q %v", ok, why, err)
	}
	req := f.req(f.baseline(t).Generation, "bad-release", f.base.SHA)
	req.QuarantinePrevious = true
	if _, err := f.control.Rollback(ctx, req); err != nil {
		t.Fatal(err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, gap); err != nil || ok || why != "invalidated" {
		t.Fatalf("after quarantine-previous: %t %q %v", ok, why, err)
	}
	f.verifyAudit(t)
}
