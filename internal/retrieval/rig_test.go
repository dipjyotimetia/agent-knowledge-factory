package retrieval_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// clock is the fixed time every test reads and indexes at.
var clock = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

type rig struct {
	t        *testing.T
	admin    *postgres.DB
	app      *postgres.DB
	ws       string
	pol      lifecycle.Policy
	releases int
	// linked makes install record the reverse source links of a release, as a
	// promotion does.
	linked bool
}

const pin = "0000000000000000000000000000000000000abc"

const wikiDoc = "https://github.com/acme/docs/blob/" + pin + "/wiki/notes.md"

// withSources registers a shareable wiki source and links every later install
// to it.
func (r *rig) withSources() {
	r.t.Helper()
	ctx := context.Background()
	cfg := []config.Source{{ID: "wiki", Provider: "github", Owner: "acme", Repo: "docs", PinSHA: pin, AllowPaths: []string{"wiki/"}, WorkspaceShareable: true}}
	if _, err := (sources.Store{DB: r.app, Workspace: r.ws, Now: func() time.Time { return clock }}).Reconcile(ctx, cfg); err != nil {
		r.t.Fatal(err)
	}
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return sources.SetAllowTx(ctx, tx, r.ws, "wiki", "attestation", "test", time.Now(), time.Now().Add(240*time.Hour))
	}); err != nil {
		r.t.Fatal(err)
	}
	r.linked = true
}

func (r *rig) revokeSource(id string) {
	r.t.Helper()
	if _, err := (sources.Store{DB: r.app, Workspace: r.ws, Now: func() time.Time { return clock }}).Revoke(context.Background(),
		sources.RevokeRequest{SourceID: id, Kind: sources.KindOperator, Reason: "operator-revoked", Actor: "ops"}); err != nil {
		r.t.Fatal(err)
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	r := &rig{t: t, admin: admin, app: app, ws: "ret-" + uuid.NewString()}
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: r.ws, DisplayName: r.ws}); err != nil {
		t.Fatal(err)
	}
	return r
}

// reader is the production read service: no fixture exemptions, so a read
// needs an installed release exactly as it does in a deployment.
func (r *rig) reader(cfg retrieval.Config) *index.Service {
	svc := index.New(r.app)
	svc.Now = func() time.Time { return clock }
	svc.Lifecycle = r.pol
	cfg.Apply(svc)
	return svc
}

func (r *rig) stager() *index.Service {
	svc := index.NewFixture(r.app)
	svc.Now = func() time.Time { return clock }
	svc.Lifecycle = r.pol
	return svc
}

func (r *rig) engine(mode retrieval.Mode) retrieval.Engine {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = mode
	return retrieval.Engine{Config: cfg}
}

// write materialises a tree under a temporary directory.
func (r *rig) write(files map[string]string) string {
	r.t.Helper()
	dir := r.t.TempDir()
	if _, ok := files["index.md"]; !ok {
		files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://t\n---\n# Index\n"
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	return dir
}

// install stages a tree under a new commit, records a release for it with the
// receipts the schema requires and makes it the active release.
func (r *rig) install(files map[string]string) (releaseID, sha string) {
	r.t.Helper()
	return r.installDir(r.write(files))
}

func (r *rig) installDir(dir string) (releaseID, sha string) {
	r.t.Helper()
	return r.installDirWith(r.stager(), dir)
}

// installWith is install with a given staging service, for a test of an
// index-time setting.
func (r *rig) installWith(stager *index.Service, files map[string]string) (releaseID, sha string) {
	r.t.Helper()
	return r.installDirWith(stager, r.write(files))
}

func (r *rig) installDirWith(stager *index.Service, dir string) (releaseID, sha string) {
	r.t.Helper()
	ctx := context.Background()
	r.releases++
	sha = fmt.Sprintf("%040x", r.releases*7919)
	if err := stager.Stage(ctx, r.ws, sha, dir); err != nil {
		r.t.Fatal(err)
	}
	releaseID = uuid.NewString()
	receipt := uuid.NewString()
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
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
		if r.linked {
			res, err := sources.BuildLinksTx(ctx, tx, r.ws, releaseID, sha, sources.ManifestComplete)
			if err != nil || !res.Complete {
				return fmt.Errorf("links: %+v: %w", res, err)
			}
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	return releaseID, sha
}

// candidate stages a tree as a private candidate and returns its only reader.
func (r *rig) candidate(svc *index.Service, files map[string]string) index.EvaluationReader {
	r.t.Helper()
	return r.candidateDir(svc, r.write(files))
}

func (r *rig) candidateDir(svc *index.Service, dir string) index.EvaluationReader {
	r.t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,tree_digest) VALUES ($1,$2,'fixture')`, r.ws, id)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	reader, err := svc.StageCandidate(ctx, r.ws, id, "", dir)
	if err != nil {
		r.t.Fatal(err)
	}
	return reader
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

func (r *rig) withdraw(uri string) {
	r.t.Helper()
	r.exec(`INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,content_digest,withdrawn_by,generation_after)
		SELECT $1,gen_random_uuid(),$2,'incident',knowledge_content_digest(ki.title,ki.description,ki.body),'ops',1
		FROM knowledge_items ki JOIN workspaces w ON w.id=ki.workspace_id AND w.published_sha=ki.git_sha
		WHERE ki.workspace_id=$1 AND ki.uri=$2`, r.ws, uri)
}

// count runs a query as the runtime role, inside this workspace's row-level
// security context.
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

// page renders an OKF concept with lifecycle fields.
func page(title, extra, body string) string {
	return fmt.Sprintf("---\ntype: Note\ntitle: %s\nstatus: stable\n%s---\n\n%s\n", title, extra, body)
}

const owned = "x-akf-owner: team-a\nx-akf-domain: payments\n"

func uris(hits []index.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.URI
	}
	return out
}

func sectionIDs(hits []index.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.SectionID
	}
	return out
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func join(in []string) string { return strings.Join(in, ",") }
