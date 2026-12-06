package sources_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

const aclLoc = "github://acme/docs/docs/a.md"

// aclRig syncs one tracked GitHub source with one object.
func aclRig(t *testing.T) (*rig, config.Source) {
	t.Helper()
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", a)
	src := trackedGitHub(f, "kb")
	if res := mustSync(t, r.syncer([]config.Source{src}), "kb"); res.Outcome != "complete" || res.Snapshots != 1 {
		t.Fatalf("sync: %+v", res)
	}
	return r, src
}

func (r *rig) setTags(tags string) {
	r.t.Helper()
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_objects SET authz_tags=$2::text[] WHERE workspace_id=$1 AND source_id='kb'`, r.ws, tags)
		return err
	})
}

func (r *rig) reconcile(src config.Source) {
	r.t.Helper()
	if _, err := r.store().Reconcile(context.Background(), []config.Source{src}); err != nil {
		r.t.Fatal(err)
	}
}

func callerCtx(tags ...string) context.Context {
	if len(tags) == 0 {
		return context.Background()
	}
	return postgres.WithAuthzTags(context.Background(), tags)
}

// The decision matrix of source_access_allowed (ADR 0014). An untagged object keeps the
// workspace decision in every mode. A tagged object is visible only to an
// overlapping caller in every mode, except that acl: workspace-open also
// shows it to a caller with no tags (the release gate, evaluation and
// rollback run as that caller). Revocation still wins over everything.
func TestACLDecisionMatrix(t *testing.T) {
	r, base := aclRig(t)
	access := sources.Access{DB: r.app, Workspace: r.ws}
	callers := map[string][]string{"none": nil, "match": {"group:finance"}, "other": {"group:other"}}
	for _, mode := range []string{"workspace", "mapped", "workspace-open"} {
		src := base
		src.ACL = mode
		r.reconcile(src)
		for _, objTags := range []string{"{}", "{group:finance}"} {
			r.setTags(objTags)
			for caller, tags := range callers {
				want := objTags == "{}" || caller == "match" || (caller == "none" && mode == "workspace-open")
				name := fmt.Sprintf("%s/object=%s/caller=%s", mode, objTags, caller)
				d, err := access.Decide(callerCtx(tags...), sources.Ref{SourceID: "kb", Location: aclLoc})
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if d.Allowed != want {
					t.Errorf("%s: allowed=%v want %v (%s)", name, d.Allowed, want, d.Reason)
				}
				if !d.Allowed && d.Reason != "tag-mismatch" {
					t.Errorf("%s: reason %q", name, d.Reason)
				}
				// The publication gate runs without caller tags. It must see
				// exactly what an untagged caller sees.
				if caller == "none" {
					reason, err := r.store().Gate(context.Background(), []string{aclLoc})
					if err != nil {
						t.Fatalf("%s gate: %v", name, err)
					}
					if (reason == "") != want {
						t.Errorf("%s: gate reason %q, want allowed=%v", name, reason, want)
					}
				}
			}
		}
	}

	// Revocation and deletion semantics are unchanged: a revoked object is
	// denied even on workspace-open, with matching tags, and untagged.
	src := base
	src.ACL = "workspace-open"
	r.reconcile(src)
	for _, objTags := range []string{"{}", "{group:finance}"} {
		r.setTags(objTags)
		r.tx(func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE source_objects SET state='revoked' WHERE workspace_id=$1 AND source_id='kb'`, r.ws)
			return err
		})
		for caller, tags := range callers {
			if d, err := access.Decide(callerCtx(tags...), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || d.Allowed {
				t.Errorf("revoked object visible: object=%s caller=%s %+v %v", objTags, caller, d, err)
			}
		}
		r.tx(func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE source_objects SET state='active' WHERE workspace_id=$1 AND source_id='kb'`, r.ws)
			return err
		})
	}
}

// Regression for the default-mode leak: before ADR 0014 a tagged object
// of a source on the default acl was visible to every caller with no tags.
func TestACLDefaultHidesTaggedObjectFromUntaggedCaller(t *testing.T) {
	r, _ := aclRig(t)
	access := sources.Access{DB: r.app, Workspace: r.ws}
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || !d.Allowed {
		t.Fatalf("untagged object hidden: %+v %v", d, err)
	}
	r.setTags("{group:finance}")
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || d.Allowed || d.Reason != "tag-mismatch" {
		t.Fatalf("tagged object visible to an untagged caller on the default acl: %+v %v", d, err)
	}
	r.setTags("{acl:unknown}")
	if d, err := access.Decide(callerCtx("group:finance"), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || d.Allowed {
		t.Fatalf("acl:unknown object visible: %+v %v", d, err)
	}
}

// default_authz_tags restrict a whole source without an ACL API. Adding,
// changing or removing them retags stored objects at the next reconcile, and
// a sync stores them on new objects.
func TestACLDefaultAuthzTags(t *testing.T) {
	r, src := aclRig(t)
	access := sources.Access{DB: r.app, Workspace: r.ws}
	src.DefaultAuthzTags = []string{"Group:Finance"}
	r.reconcile(src)
	if n := r.count(`SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND source_id='kb' AND authz_tags='{group:finance}'`); n != 1 {
		t.Fatalf("defaults not applied to stored objects: %d", n)
	}
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || d.Allowed {
		t.Fatalf("restricted source visible to an untagged caller: %+v %v", d, err)
	}
	if d, err := access.Decide(callerCtx("group:finance"), sources.Ref{SourceID: "kb", Location: aclLoc}); err != nil || !d.Allowed {
		t.Fatalf("overlapping caller denied: %+v %v", d, err)
	}
	if reason, err := r.store().Gate(context.Background(), []string{aclLoc}); err != nil || reason != sources.GateRevoked {
		t.Fatalf("gate accepted restricted source: %q %v", reason, err)
	}
	// A resync keeps the defaults.
	if res := mustSync(t, r.syncer([]config.Source{src}), "kb"); res.Outcome != "complete" {
		t.Fatalf("resync: %+v", res)
	}
	if n := r.count(`SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND source_id='kb' AND authz_tags='{group:finance}'`); n != 1 {
		t.Fatalf("resync dropped defaults: %d", n)
	}
	src.DefaultAuthzTags = nil
	r.reconcile(src)
	if n := r.count(`SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND source_id='kb' AND authz_tags='{}'`); n != 1 {
		t.Fatalf("removed defaults kept: %d", n)
	}
}

func TestEveryTableExceptMigrationsIsForcedRLS(t *testing.T) {
	r := newRig(t)
	var n int
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relkind = 'r'
			  AND c.relname <> 'schema_migrations'
			  AND NOT (c.relrowsecurity AND c.relforcerowsecurity)`).Scan(&n)
	})
	if n != 0 {
		t.Fatalf("tables without forced row-level security: %d", n)
	}
}
