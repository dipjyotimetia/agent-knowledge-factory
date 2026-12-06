package publication

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// Retention prunes the index rows of superseded releases outside the kept
// set. A retained release stays a working rollback target; a pruned one is
// refused with a clear code and the pointer does not move.
func TestReleasePruningKeepsRetainedRollbackTargets(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
	a := f.base
	c := f.publish(t, blueAlpha)
	d := f.publish(t, blueBeta)
	// Kept: d (active and newest) and c (last safe). With keep=1 the first
	// release a is outside the kept set.
	keep := postgres.RetentionPolicy{KeepReleases: 1}
	if err := f.svc.DB.EnforceRetention(ctx, f.svc.Workspace, postgres.RetentionOptions{Policy: &keep}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, a.SHA); n != 0 {
		t.Fatalf("pruned release kept %d items", n)
	}
	for _, kept := range []Baseline{c, d} {
		if n := f.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, kept.SHA); n == 0 {
			t.Fatalf("retained release %s lost its index", kept.SHA)
		}
	}
	_, err := f.control.Rollback(ctx, f.req(d.Generation, "bad-release", a.SHA))
	if code := targetCode(t, err); code != "pruned" {
		t.Fatalf("refused with %q", code)
	}
	after := f.baseline(t)
	if after.SHA != d.SHA || !after.Held {
		t.Fatalf("pointer moved or hold missing: %+v", after)
	}
	if _, err := f.control.Rollback(ctx, f.req(after.Generation, "bad-release", c.SHA)); err != nil {
		t.Fatalf("rollback to a retained release: %v", err)
	}
	if got := f.baseline(t); got.SHA != c.SHA {
		t.Fatalf("active %s, want %s", got.SHA, c.SHA)
	}
}

func TestReplayRefusesPrunedRelease(t *testing.T) {
	f := newControlFixture(t)
	f.tamper(t, `UPDATE knowledge_releases SET pruned_at=now() WHERE workspace_id=$1 AND git_sha=$2`, f.base.SHA)
	if _, err := f.svc.release(context.Background(), f.base.ReleaseID); !errors.Is(err, ErrReleasePruned) || !errors.Is(err, ErrReplayTarget) {
		t.Fatalf("err = %v", err)
	}
}
