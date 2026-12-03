package sources_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/jackc/pgx/v5"
)

func (r *rig) addPendingRequest(id string) {
	r.t.Helper()
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO source_sync_requests(workspace_id,id,source_id,payload_digest) VALUES($1,$2::uuid,'wiki',$3)`,
			r.ws, id, strings.Repeat("a", 63)+id[:1])
		return err
	})
}

func (r *rig) requestState(id string) string {
	r.t.Helper()
	var state string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM source_sync_requests WHERE workspace_id=$1 AND id=$2::uuid`, r.ws, id).Scan(&state)
	})
	return state
}

// A webhook request that arrives while a scan is running is not covered by
// that scan and must stay pending for the next one.
func TestRunClosesOnlyRequestsThatPredateTheScan(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	f.put("kid-1", "root-1", "2026-11-02T00:00:00Z", "kid")
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	if _, err := s.Reconcile(context.Background(), s.Sources); err != nil {
		t.Fatal(err)
	}
	const before, during = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	r.addPendingRequest(before)
	s.BeforeCheckpoint = func(string, int) error {
		s.BeforeCheckpoint = nil
		r.addPendingRequest(during)
		return nil
	}
	res, err := s.SyncSource(context.Background(), "wiki", "test")
	if err != nil || res.Outcome != "complete" {
		t.Fatalf("sync: %+v %v", res, err)
	}
	if got := r.requestState(before); got != "done" {
		t.Fatalf("request that predates the scan = %q", got)
	}
	if got := r.requestState(during); got != "pending" {
		t.Fatalf("request that arrived mid-run = %q, want pending", got)
	}
}

// A snapshot body emptied by retention (not purged by a revocation) is
// restored by a refetch even though the version did not change.
func TestEmptiedSnapshotIsRefetchedWhenUnchanged(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	mustSync(t, s, "wiki")
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET content='' WHERE workspace_id=$1 AND source_id='wiki'`, r.ws)
		return err
	})
	if _, err := s.SyncSource(context.Background(), "wiki", "test"); err != nil {
		t.Fatal(err)
	}
	for _, sn := range r.snapshots("notion://root-1") {
		if sn.Content == "" {
			t.Fatalf("emptied snapshot was not restored: %+v", sn)
		}
	}
}

// Delete, restore under the same provider version, delete again: the second
// delete hits the existing (location, version, kind) change row but is still
// a real active-to-deleted transition.
func TestRepeatDeleteOfSameVersionStillTombstones(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	f.put("kid-1", "root-1", "2026-11-02T00:00:00Z", "kid")
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	mustSync(t, s, "wiki")
	f.archive("kid-1")
	first, err := s.SyncSource(context.Background(), "wiki", "test")
	if err != nil || first.Tombstones != 1 {
		t.Fatalf("first delete: %+v %v", first, err)
	}
	f.put("kid-1", "root-1", "2026-11-02T00:00:00Z", "kid")
	if _, err := s.SyncSource(context.Background(), "wiki", "test"); err != nil {
		t.Fatal(err)
	}
	if got := r.objectState("wiki", "notion://kid-1"); got != "active" {
		t.Fatalf("restored object = %q", got)
	}
	f.archive("kid-1")
	second, err := s.SyncSource(context.Background(), "wiki", "test")
	if err != nil || second.Tombstones != 1 {
		t.Fatalf("second delete was not counted: %+v %v", second, err)
	}
	if got := r.objectState("wiki", "notion://kid-1"); got != "deleted" {
		t.Fatalf("object after second delete = %q", got)
	}
}
