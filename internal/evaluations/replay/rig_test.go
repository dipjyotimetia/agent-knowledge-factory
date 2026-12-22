package replay

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// fixedClock is the time every read and every index is made at.
var fixedClock = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

// rig is a real PostgreSQL workspace under the non-superuser application role.
// It installs a release the way a promotion records one, so a baseline is read
// exactly as production reads a pinned release.
type rig struct {
	t        *testing.T
	admin    *postgres.DB
	app      *postgres.DB
	ws       string
	releases int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	r := &rig{t: t, admin: admin, app: app, ws: "replay-" + uuid.NewString()}
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: r.ws, DisplayName: r.ws}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) stager() *index.Service {
	svc := index.NewFixture(r.t, r.app)
	svc.Now = func() time.Time { return fixedClock }
	return svc
}

func (r *rig) store() Store { return Store{DB: r.app, Workspace: r.ws} }

func (r *rig) engine() retrieval.Engine {
	return retrieval.Engine{Config: retrieval.DefaultConfig()}
}

// tree copies the common pages, the pages of one release and any extra
// overlays (such as relational) into a directory.
func (r *rig) tree(release string, overlays ...string) string {
	r.t.Helper()
	root := filepath.Join(repoRoot(r.t), "examples/banking/tests/execution-corpus")
	dst := r.t.TempDir()
	for _, dir := range append([]string{"common", release}, overlays...) {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(root, dir), path)
			raw, err := os.ReadFile(path) // #nosec G304 G122 -- repository fixture
			if err != nil {
				return err
			}
			target := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			return os.WriteFile(target, raw, 0o600)
		})
		if err != nil {
			r.t.Fatal(err)
		}
	}
	return dst
}

// install stages a tree, records a release for it and makes it the active one.
func (r *rig) install(dir string) (releaseID, sha string) {
	r.t.Helper()
	ctx := context.Background()
	r.releases++
	sha = fmt.Sprintf("%040x", r.releases*7919)
	if err := r.stager().Stage(ctx, r.ws, sha, dir); err != nil {
		r.t.Fatal(err)
	}
	releaseID, receipt := uuid.NewString(), uuid.NewString()
	err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
				VALUES($1,$2,1,'',0,$3,$4,'policy','dataset','eval','passed','validated','{}')`, []any{r.ws, receipt, sha, "tree-" + sha}},
			{`INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id) VALUES($1,$2,'o/r',$3,$4,'policy','dataset',$5)`,
				[]any{r.ws, releaseID, sha, "tree-" + sha, receipt}},
			{`UPDATE workspaces SET active_release_id=$2, active_publication_receipt_id=$3, published_sha=$4, publication_hold=false, retrieval_unavailable=false WHERE id=$1`,
				[]any{r.ws, releaseID, receipt, sha}},
		} {
			if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return releaseID, sha
}

// candidate stages a tree as a private candidate and returns its only reader and id.
func (r *rig) candidate(dir string) (index.EvaluationReader, string) {
	r.t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,tree_digest) VALUES ($1,$2,'fixture')`, r.ws, id)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	reader, err := r.stager().StageCandidate(ctx, r.ws, id, "", dir)
	if err != nil {
		r.t.Fatal(err)
	}
	return reader, id
}

func (r *rig) reader(rd index.EvaluationReader) KnowledgeReader {
	return RetrievalReader{Engine: r.engine(), Source: retrieval.EvaluationSource(rd)}
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) count(sql string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&n)
	}); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func postgresWorkspace(id string) postgres.Workspace {
	return postgres.Workspace{ID: id, DisplayName: id}
}
