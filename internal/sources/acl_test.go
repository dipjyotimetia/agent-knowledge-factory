package sources_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Empty authz tags do not hide an object that was shareable before the tag
// column existed. A caller with no tags is that same reader when the source
// does not enforce ACLs. A caller who presents tags is narrowed, and an
// enforced source hides a tagged object from a caller who presents none.
func TestACLTagsDoNotHideUntaggedObjects(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", a)
	src := trackedGitHub(f, "kb")
	s := r.syncer([]config.Source{src})
	if res := mustSync(t, s, "kb"); res.Outcome != "complete" || res.Snapshots != 1 {
		t.Fatalf("sync: %+v", res)
	}
	loc := "github://acme/docs/docs/a.md"
	if n := r.count(`SELECT count(*) FROM source_objects WHERE workspace_id=$1 AND source_id='kb' AND authz_tags='{}'`); n != 1 {
		t.Fatalf("untagged objects = %d", n)
	}
	access := sources.Access{DB: r.app, Workspace: r.ws}
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("empty tags hid a shareable object: %+v %v", d, err)
	}
	taggedCtx := postgres.WithAuthzTags(context.Background(), []string{"group:finance"})
	if d, err := access.Decide(taggedCtx, sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("caller tags hid an untagged object: %+v %v", d, err)
	}

	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_objects SET authz_tags='{group:finance}' WHERE workspace_id=$1 AND source_id='kb' AND location=$2`, r.ws, loc)
		return err
	})
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("untagged caller lost a non-enforced object: %+v %v", d, err)
	}
	if d, err := access.Decide(taggedCtx, sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("overlapping caller was denied: %+v %v", d, err)
	}
	other := postgres.WithAuthzTags(context.Background(), []string{"group:other"})
	if d, err := access.Decide(other, sources.Ref{SourceID: "kb", Location: loc}); err != nil || d.Allowed || d.Reason != "tag-mismatch" {
		t.Fatalf("non-overlapping caller: %+v %v", d, err)
	}

	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_connections SET acl_enforced=true WHERE workspace_id=$1 AND source_id='kb'`, r.ws)
		return err
	})
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: loc}); err != nil || d.Allowed || d.Reason != "tag-mismatch" {
		t.Fatalf("enforced source was visible to a caller with no tags: %+v %v", d, err)
	}
	if d, err := access.Decide(taggedCtx, sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("enforced overlap: %+v %v", d, err)
	}
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_objects SET authz_tags='{}' WHERE workspace_id=$1 AND location=$2`, r.ws, loc)
		return err
	})
	if d, err := access.Decide(context.Background(), sources.Ref{SourceID: "kb", Location: loc}); err != nil || !d.Allowed {
		t.Fatalf("empty tags hid an enforced object: %+v %v", d, err)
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
