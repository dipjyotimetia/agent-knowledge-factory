package governance_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	contractDoc = "https://github.com/acme/docs/blob/" + pin + "/docs/contract.md"
	wikiDoc     = "https://github.com/acme/docs/blob/" + pin + "/wiki/notes.md"
	pin         = "0000000000000000000000000000000000000abc"
)

var start = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type rig struct {
	t        *testing.T
	admin    *postgres.DB
	app      *postgres.DB
	op       *postgres.DB
	ws       string
	pol      lifecycle.Policy
	mu       sync.Mutex
	now      time.Time
	releases int
}

func testPolicy(t *testing.T) lifecycle.Policy {
	t.Helper()
	pol := lifecycle.Policy{Configured: true, DefaultOwner: "platform", ReviewLead: 14 * 24 * time.Hour,
		Patterns:  []lifecycle.ClaimPattern{{ID: "dedupe-key", Predicate: "dedupe-key", Pattern: "deduplicate by `([A-Za-z0-9_]+)`"}},
		Authority: []lifecycle.AuthorityRule{{ID: "contract-rule", Domain: "payments", Predicate: "dedupe-key", Sources: []string{"contracts"}, Precedence: 100}}}
	if err := pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	return pol
}

func newRig(t *testing.T, pol lifecycle.Policy) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	r := &rig{t: t, admin: admin, app: app, op: testutil.OpenOperator(t), ws: "gov-" + uuid.NewString(), pol: pol, now: start}
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: r.ws, DisplayName: r.ws}); err != nil {
		t.Fatal(err)
	}
	r.registerSources()
	return r
}

func (r *rig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *rig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = r.now.Add(d)
}

func (r *rig) store() governance.Store {
	return governance.Store{DB: r.app, Workspace: r.ws, Policy: r.pol, Now: r.clock}
}

func (r *rig) operator() governance.Store {
	s := r.store()
	s.DB = r.op
	return s
}

// reader is the production read capability. The fixture service stages items.
func (r *rig) reader() *index.Service {
	svc := index.New(r.app)
	svc.Now, svc.Lifecycle = r.clock, r.pol
	return svc
}

func (r *rig) tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	r.t.Helper()
	if err := r.app.WithWorkspace(context.Background(), r.ws, fn); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, append([]any{r.ws}, args...)...).Scan(&n)
	})
	return n
}

func (r *rig) registerSources() {
	r.t.Helper()
	cfg := []config.Source{
		{ID: "contracts", Provider: "github", Owner: "acme", Repo: "docs", PinSHA: pin, AllowPaths: []string{"docs/"}, Classification: map[string]string{"": "contract"}, WorkspaceShareable: true},
		{ID: "wiki", Provider: "github", Owner: "acme", Repo: "docs", PinSHA: pin, AllowPaths: []string{"wiki/"}, WorkspaceShareable: true},
	}
	if _, err := (sources.Store{DB: r.app, Workspace: r.ws, Now: r.clock}).Reconcile(context.Background(), cfg); err != nil {
		r.t.Fatal(err)
	}
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, id := range []string{"contracts", "wiki"} {
			if err := sources.SetAllowTx(ctx, tx, r.ws, id, "attestation", "test", time.Now(), time.Now().Add(240*time.Hour)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
}

// note renders an OKF concept with lifecycle fields.
func note(title, extra, body string, resources ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "---\ntype: Note\ntitle: %s\nstatus: stable\n%s", title, extra)
	if len(resources) > 0 {
		b.WriteString("sources:\n")
		for _, res := range resources {
			fmt.Fprintf(&b, "  - resource: %s\n", res)
		}
	}
	fmt.Fprintf(&b, "---\n\n%s\n", body)
	return b.String()
}

const owned = "x-akf-owner: team-a\nx-akf-domain: payments\n"

// install stages a tree under a new commit, records a release for it with the
// receipts the schema requires and makes it the active release, then builds
// the reverse source links with the production code. It does what a promotion
// does, without the forge.
func (r *rig) install(files map[string]string) (releaseID, sha string) {
	r.t.Helper()
	ctx := context.Background()
	dir := r.t.TempDir()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://t\n---\n# Index\n"
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	r.releases++
	sha = fmt.Sprintf("%040x", r.releases*7919)
	fixture := index.NewFixture(r.app)
	fixture.Now, fixture.Lifecycle = r.clock, r.pol
	if err := fixture.Stage(ctx, r.ws, sha, dir); err != nil {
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
		res, err := sources.BuildLinksTx(ctx, tx, r.ws, releaseID, sha, sources.ManifestComplete)
		if err != nil || !res.Complete {
			return fmt.Errorf("links: %+v: %w", res, err)
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	return releaseID, sha
}

func (r *rig) searchURIs(query string) []string {
	r.t.Helper()
	hits, err := r.reader().Search(context.Background(), r.ws, query, "", 20)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, h := range hits {
		out = append(out, h.URI)
	}
	sort.Strings(out)
	return out
}
