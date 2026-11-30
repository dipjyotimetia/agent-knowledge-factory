package demo_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// secretSentinel is planted in inputs a scenario must never persist, log, commit
// or carry through a workflow. It is a fake value that looks like a bearer
// credential. The showcase never uses a real secret.
const secretSentinel = "akf-demo-secret-sentinel-7c1e9f40"

// showFiles are the committed fixtures every scenario reads.
type showFiles struct {
	manifest      showcase.Manifest
	manifestRaw   []byte
	execPath      string
	retrievalPath string
	execDS        replay.Dataset
	retrieval     []evaluations.Case
}

var (
	showFilesOnce sync.Once
	showFilesVal  showFiles
	showFilesErr  error
)

func loadShow(t testing.TB) showFiles {
	t.Helper()
	showFilesOnce.Do(func() {
		root := repoRootDir()
		dir := filepath.Join(root, "examples/banking/showcase")
		var f showFiles
		f.manifest, f.manifestRaw, showFilesErr = showcase.LoadManifest(filepath.Join(dir, "manifest.json"))
		if showFilesErr != nil {
			return
		}
		f.execPath = filepath.Join(dir, "execution-cases.json")
		f.retrievalPath = filepath.Join(dir, "retrieval-cases.json")
		if f.execDS, showFilesErr = replay.LoadDataset(f.execPath); showFilesErr != nil {
			return
		}
		f.retrieval, showFilesErr = evaluations.Load(f.retrievalPath)
		showFilesVal = f
	})
	if showFilesErr != nil {
		t.Fatalf("showcase fixtures: %v", showFilesErr)
	}
	return showFilesVal
}

// repoRootDir finds the module root from this source file's working directory.
func repoRootDir() string {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("go.mod not found")
		}
		dir = parent
	}
}

// lockedBuffer collects log output from every service of a rig.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// demoForge is the in-memory fixture forge with a numeric installation id, so a
// signed webhook can name it. HumanMerge, Revise and HumanCommit exist only on
// the fixture, never on the publish.Publisher the curator holds.
type demoForge struct{ *recordingForge }

func (f demoForge) Resolve(ctx context.Context) (publish.Identity, string, error) {
	_, head, err := f.Memory.Resolve(ctx)
	return publish.Identity{Repository: "fixture/knowledge", Installation: "42", Branch: "main"}, head, err
}

const (
	policyResource   = "github://fixture/sources/policy.md"
	policyRevision   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	avroRevision     = "8e6680d683ac728f0f089bd60e4a96576ab4ed45"
	showWebhookKey   = "demo-v2-webhook-secret-not-a-credential"
	showInstallation = 42
)

// showRig is one isolated, demo-owned workspace on the real database under the
// RLS application role, with every production service of the loop wired to it
// and the fixture forge standing in for GitHub.
type showRig struct {
	t     *testing.T
	ctx   context.Context
	spec  showcase.ScenarioSpec
	files showFiles
	rec   *showcase.Recorder

	admin, app *postgres.DB
	ws         string
	logs       *lockedBuffer
	logger     *slog.Logger

	forge    demoForge
	tree     map[string]string
	baseSHA  string
	identity publish.Identity

	release  *publication.Service
	gapStore *gaps.Service
	store    investigation.Store
	acts     *workflows.InvestigationActivities
	evidence []curator.Evidence

	exp     *experience.Service
	fbStore *feedback.Store
	rest    *api.Server
	srv     *httptest.Server
	iss     *fakeissuer.Issuer
	handler http.Handler
	retr    *retrieval.Public
	pool    *pgxpool.Pool
	// live, when set, runs investigations on a live Temporal server instead of
	// the test environment.
	live *liveTemporal
}

// newShowRig builds the workspace of one scenario. It refuses to run against a
// non-local database or with a real credential in the environment.
func newShowRig(t *testing.T, spec showcase.ScenarioSpec) *showRig {
	t.Helper()
	ctx := context.Background()
	files := loadShow(t)
	r := &showRig{t: t, ctx: ctx, spec: spec, files: files, rec: showcase.NewRecorder(spec), logs: &lockedBuffer{}}
	r.ws = showcase.WorkspacePrefix + strings.ToLower(spec.ScenarioID) + "-" + uuid.NewString()[:8]
	if err := showcase.Guard(os.Getenv, []string{testutil.AdminDSN(), testutil.AppDSN()}, []string{r.ws}); err != nil {
		t.Fatal(err)
	}
	r.admin, r.app = testutil.OpenMigrated(t)
	var err error
	if r.pool, err = pgxpool.New(ctx, testutil.AdminDSN()); err != nil {
		t.Fatal(err)
	}
	r.logger = slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.tree = showTree(t, spec)
	r.baseSHA = strings.Repeat("f", 40)
	r.forge = demoForge{&recordingForge{Memory: publish.NewMemory(r.baseSHA, r.tree)}}
	if r.identity, _, err = r.forge.Resolve(ctx); err != nil {
		t.Fatal(err)
	}
	if err = r.admin.CreateWorkspace(ctx, postgres.Workspace{ID: r.ws, DisplayName: "Banking showcase " + spec.ScenarioID, KnowledgeRepo: r.identity.Repository, RetentionDays: 30}); err != nil {
		t.Fatal(err)
	}
	r.evidence = showEvidence(t)
	r.release = &publication.Service{DB: r.app, Index: index.New(r.app), Workspace: r.ws, Forge: r.forge, Identity: r.identity,
		CasesPath: files.retrievalPath, PolicyDigest: "demo-v2-policy",
		Sources: func(context.Context) (publication.EvidenceSet, error) {
			return publication.EvidenceSet(r.evidence), nil
		}}
	// The explicit dev bootstrap gate: a workspace that has no release starts
	// held, and only the installer connection of this fixture lifts it. The
	// first release is then validated like any other (safety checks, evidence)
	// with the replay gate still off, because its tree is the stale baseline the
	// scenario starts from. Production has no such path.
	if err = r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, r.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = r.release.RequestRelease(ctx, publication.Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if done, err := r.release.Process(ctx); !done || err != nil {
		t.Fatalf("bootstrap release: %t %v", done, err)
	}
	base, err := r.release.Baseline(ctx)
	if err != nil || base.ReleaseID == "" || base.SHA != r.baseSHA {
		t.Fatalf("bootstrap baseline %+v %v", base, err)
	}
	r.release.Execution = publication.ExecutionGate{Enabled: true, DatasetPath: files.execPath}
	r.gapStore = gaps.NewService(r.app)
	r.store = investigation.Store{DB: r.app, Workspace: r.ws, PolicyVersion: "demo-v2", MaxConcurrent: 4}
	r.fbStore = &feedback.Store{DB: r.app}
	r.acts = &workflows.InvestigationActivities{Store: r.store, Steps: workflows.Steps{
		Workspace: r.ws, Gaps: r.gapStore, DB: r.app, Index: r.release.Index, Publication: r.release, Publisher: r.forge,
		Evidence: r.evidence, Feedback: r.fbStore}}
	r.startSurface()
	t.Cleanup(r.cleanup)
	return r
}

func (r *showRig) cleanup() {
	defer r.pool.Close()
	if os.Getenv("AKF_DEMO_KEEP") == "1" {
		return
	}
	if err := teardownDemoWorkspace(context.Background(), r.pool, r.ws); err != nil {
		r.t.Errorf("teardown of %s: %v", r.ws, err)
	}
}

// teardownDemoWorkspace removes one workspace the showcase created and the rows
// under it, with the installer connection. The tables are append-only and under
// forced row-level security, so the transaction disables triggers for itself. A
// workspace without the demo prefix is refused: nothing but demo-owned data is
// ever deleted.
func teardownDemoWorkspace(ctx context.Context, pool *pgxpool.Pool, ws string) error {
	if !strings.HasPrefix(ws, showcase.WorkspacePrefix) {
		return fmt.Errorf("refusing to delete workspace %q: not a demo workspace", ws)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT c.table_name FROM information_schema.columns c
		JOIN information_schema.tables x ON x.table_schema=c.table_schema AND x.table_name=c.table_name AND x.table_type='BASE TABLE'
		WHERE c.table_schema='public' AND c.column_name='workspace_id' AND c.table_name <> 'workspaces'`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range tables {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE workspace_id=$1`, pgx.Identifier{name}.Sanitize()), ws); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id=$1`, ws); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// showTree builds the initial knowledge tree of a scenario: the reviewed
// execution corpus, except for the pages the scenario starts out wrong.
func showTree(t *testing.T, spec showcase.ScenarioSpec) map[string]string {
	t.Helper()
	root := filepath.Join(repoRootDir(), "examples/banking/tests/execution-corpus")
	files := map[string]string{}
	read := func(dir string, only map[string]bool) {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(root, dir), path)
			rel = filepath.ToSlash(rel)
			if only != nil && !only[rel] {
				return nil
			}
			raw, err := os.ReadFile(path) // #nosec G304 G122 -- committed fixture
			if err != nil {
				return err
			}
			files[rel] = string(raw)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	read("common", nil)
	read(spec.InitialRelease.Base, nil)
	stale := map[string]bool{}
	for _, p := range spec.InitialRelease.StalePages {
		stale[p] = true
	}
	if len(stale) > 0 {
		read("stale", stale)
	}
	for _, p := range spec.InitialRelease.Absent {
		delete(files, p)
	}
	for rel, text := range files {
		// Every concept page cites a source, so the release gate sees grounded
		// content. Skills, the manifest and pages that already cite one are kept.
		if strings.HasSuffix(rel, "SKILL.md") || rel == "index.md" || strings.Contains(text, "\nsources:") {
			continue
		}
		files[rel] = strings.Replace(text, "\n---\n", "\nsources:\n  - resource: "+policyResource+"\n---\n", 1)
	}
	return files
}

// showEvidence is the recorded, pinned evidence every scenario starts from. The
// Avro contract is the repository's recorded GitHub response, not a live read.
func showEvidence(t *testing.T) []curator.Evidence {
	t.Helper()
	root := repoRootDir()
	ev := []curator.Evidence{
		{ID: "github://dipjyotimetia/distributed-systems/contracts/avro/README.md@" + avroRevision,
			Location: "github://dipjyotimetia/distributed-systems/contracts/avro/README.md", Revision: avroRevision, Classification: "contract",
			Content: mustRead(t, filepath.Join(root, "internal/ingestion/github/testdata/readme.md"))},
		{ID: "github://dipjyotimetia/distributed-systems/contracts/avro/movement-lifecycle-event.avsc@" + avroRevision,
			Location: "github://dipjyotimetia/distributed-systems/contracts/avro/movement-lifecycle-event.avsc", Revision: avroRevision, Classification: "contract",
			Content: mustRead(t, filepath.Join(root, "internal/ingestion/github/testdata/movement-lifecycle-event.avsc"))},
		{ID: policyResource, Location: policyResource, Revision: policyRevision, Classification: "policy",
			Content: "External consumers must deduplicate by `eventId` before any side effect."},
		{ID: "github://example/contracts/contracts/avro/movement-lifecycle-event.avsc", Location: "github://example/contracts/contracts/avro/movement-lifecycle-event.avsc",
			Revision: avroRevision, Classification: "contract", Content: mustRead(t, filepath.Join(root, "internal/ingestion/github/testdata/movement-lifecycle-event.avsc"))},
	}
	for i := range ev {
		ev[i].Digest = curator.DigestOf(ev[i].Content)
	}
	return ev
}

// ---- the public surface: REST, signed webhook and remote MCP ----------------

// startSurface serves the control API and the remote MCP endpoint of the rig
// behind one TLS test server, over the real services and the RLS role.
func (r *showRig) startSurface() {
	t := r.t
	r.iss = fakeissuer.New(t)
	r.srv = httptest.NewUnstartedServer(nil)
	r.srv.EnableHTTP2 = false
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	host := strings.TrimPrefix(r.srv.URL, "https://")

	rcfg := retrieval.DefaultConfig()
	rcfg.Mode = retrieval.ModeSections
	rcfg.Apply(r.release.Index)
	r.retr = retrieval.NewPublic(r.release.Index, retrieval.Engine{Config: rcfg})
	principals := []config.MCPPrincipal{{Subject: "demo-agent", WorkspaceID: r.ws, ActorID: "banking-qe", Role: "agent"}}
	mcfg := config.MCPHTTP{
		Enabled: true, PublicURL: "https://akf.test", AllowedHosts: []string{host}, ToolCallsPerMinute: 6000,
		TLS:  config.MCPTLS{Mode: config.MCPTLSServer, CertFile: "unused", KeyFile: "unused"},
		Auth: config.MCPAuth{Mode: config.MCPAuthOAuth, Issuer: r.iss.Name, JWKSURL: "https://issuer.test/jwks", Audience: r.iss.Audience, Principals: principals},
	}
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: r.iss.Name, Audience: r.iss.Audience, JWKSURL: r.iss.JWKSURL(),
		Principals: principals, AllowInsecureHTTP: true, HTTPClient: r.iss.Client()})
	if err != nil {
		t.Fatal(err)
	}
	r.exp = experience.NewService(r.app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	r.exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	server := mcpserver.NewRemote(mcpserver.RemoteDeps{Reader: r.release.Index.Published(), Retrieval: r.retr, Gaps: r.gapStore, Experience: r.exp, Logger: r.logger})
	remote, err := mcpserver.NewRemoteHandler(mcpserver.RemoteOptions{Server: server, Config: mcfg, Verifier: verifier, Ready: verifier.Ready, Logger: r.logger})
	if err != nil {
		t.Fatal(err)
	}
	authn, err := auth.New([]config.Token{
		{Token: "demo-rest-agent", WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: "banking-qe"},
		{Token: "demo-rest-curator", WorkspaceID: r.ws, Role: auth.RoleCurator, ActorID: "banking-operator"},
		{Token: "demo-rest-reviewer", WorkspaceID: r.ws, Role: auth.RoleReviewer, ActorID: "banking-reviewer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.rest = api.New(r.logger, r.app, r.app, authn)
	r.rest.SetKnowledge(r.release.Index.Published())
	r.rest.SetRetrieval(r.retr)
	r.rest.GapIntake = r.gapStore
	r.rest.Gaps = r.gapStore
	r.rest.Feedback = r.fbStore
	r.rest.Experience = r.exp
	r.rest.Publication = r.release
	r.rest.WebhookSecret = showWebhookKey
	r.rest.DB = r.app
	mux := http.NewServeMux()
	mux.Handle("/mcp", remote.Handler())
	mux.Handle("/", r.rest.Handler())
	r.handler = mux
	r.srv.Config.Handler = mux
}

// agent is an SDK client for the demo agent, over the remote MCP endpoint with a
// fake issuer's token. Timestamps are fixed so the run's events are reproducible.
func (r *showRig) agent(at time.Time) *akf.Client {
	r.t.Helper()
	c, err := akf.New(akf.Options{
		BaseURL: r.srv.URL, HTTPClient: r.srv.Client(), Kind: akf.KindMCP,
		Token: func(context.Context) (string, error) {
			return r.iss.Token("demo-agent", config.ScopeKnowledgeRead, config.ScopeKnowledgeReport, config.ScopeExperienceWrite), nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
		Clock: func() time.Time { return at },
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return c
}

// webhook posts a signed GitHub delivery to the real handler and returns the
// status and body. The signature is the production HMAC.
func (r *showRig) webhook(event, delivery, body string) (int, string) {
	r.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", api.Sign(showWebhookKey, []byte(body)))
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-GitHub-Event", event)
	rec := httptest.NewRecorder()
	r.rest.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (r *showRig) prMerged(number int, delivery string) (int, string) {
	return r.webhook("pull_request", delivery, fmt.Sprintf(
		`{"repository":{"full_name":"fixture/knowledge"},"installation":{"id":%d},"number":%d,"action":"closed","pull_request":{"merged":true,"base":{"ref":"main"}}}`,
		showInstallation, number))
}

// prHead delivers the signed event a forge sends when the head of a pull request
// moves, for example when a reviewer pushes an edit.
func (r *showRig) prHead(number int, delivery string) (int, string) {
	return r.webhook("pull_request", delivery, fmt.Sprintf(
		`{"repository":{"full_name":"fixture/knowledge"},"installation":{"id":%d},"number":%d,"action":"synchronize","pull_request":{"merged":false,"base":{"ref":"main"}}}`,
		showInstallation, number))
}

func (r *showRig) pushed(sha, delivery string) (int, string) {
	return r.webhook("push", delivery, fmt.Sprintf(
		`{"repository":{"full_name":"fixture/knowledge"},"installation":{"id":%d},"ref":"refs/heads/main","after":%q}`, showInstallation, sha))
}

// processAll drains the publication queue the way the worker loop does. A
// rejected or held operation is an outcome, not a failure of the loop.
func (r *showRig) processAll() (rejected int) {
	r.t.Helper()
	for range 20 {
		done, err := r.release.Process(r.ctx)
		if !done {
			return rejected
		}
		switch {
		case err == nil:
		case isRejection(err):
			rejected++
		default:
			r.t.Fatalf("publication: %v", err)
		}
	}
	r.t.Fatal("publication queue did not drain")
	return rejected
}

// ---- database helpers -------------------------------------------------------

func (r *showRig) one(query string, args ...any) string {
	r.t.Helper()
	var out *string
	if err := r.app.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&out)
	}); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	if out == nil {
		return ""
	}
	return *out
}

func (r *showRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.app.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// installer runs a statement as the installer. Fixtures use it only to set up
// state production reaches through an operator or the forge, never to assert.
func (r *showRig) installer(query string, args ...any) {
	r.t.Helper()
	if err := r.admin.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *showRig) auditOK() bool {
	r.t.Helper()
	return r.app.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error { return audit.Verify(ctx, tx, r.ws) }) == nil
}

func (r *showRig) auditEvents() int {
	return r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1`, r.ws)
}

// workspaceTables lists every table with a workspace_id column.
func (r *showRig) workspaceTables() []string {
	r.t.Helper()
	rows, err := r.pool.Query(r.ctx, `SELECT c.table_name FROM information_schema.columns c
		JOIN information_schema.tables x ON x.table_schema=c.table_schema AND x.table_name=c.table_name AND x.table_type='BASE TABLE'
		WHERE c.table_schema='public' AND c.column_name='workspace_id' ORDER BY c.table_name`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// dumpWorkspace returns every row of every workspace table as text. It is how a
// scenario proves a sentinel is nowhere in the database.
func (r *showRig) dumpWorkspace() string {
	r.t.Helper()
	var b strings.Builder
	for _, table := range r.workspaceTables() {
		rows, err := r.pool.Query(r.ctx, fmt.Sprintf(`SELECT t::text FROM %s t WHERE workspace_id=$1`, pgx.Identifier{table}.Sanitize()), r.ws)
		if err != nil {
			continue
		}
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				b.WriteString(s)
				b.WriteByte('\n')
			}
		}
		rows.Close()
	}
	return b.String()
}

// gitText is every file of the default branch and of every open pull request
// the fixture forge holds, as one string.
func (r *showRig) gitText() string {
	r.t.Helper()
	var b strings.Builder
	add := func(files map[string]string) {
		for path, body := range files {
			b.WriteString(path + "\n" + body + "\n")
		}
	}
	add(r.forge.Files())
	for n := 1; n < 20; n++ {
		pr, err := r.forge.PullRequest(r.ctx, n)
		if err != nil {
			break
		}
		if files, err := r.forge.BranchFiles(r.ctx, pr.Branch); err == nil {
			add(files)
		}
	}
	return b.String()
}

// ---- retrieval and execution measurements -----------------------------------

// retrievalReport runs the retrieval suite against the published index, through
// the same search the agents use.
func (r *showRig) retrievalReport() evaluations.Report {
	r.t.Helper()
	rep, err := evaluations.RunRetrieval(r.ctx, r.files.retrieval, func(ctx context.Context, query string) ([]evaluations.Hit, error) {
		hits, err := r.release.Index.Search(ctx, r.ws, query, "", 3)
		if err != nil {
			return nil, err
		}
		var out []evaluations.Hit
		for _, hit := range hits {
			item, err := r.release.Index.Get(ctx, r.ws, hit.URI, "")
			if err != nil {
				return nil, err
			}
			out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
		}
		return out, nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func resultOf(rep evaluations.Report, id string) (evaluations.Result, bool) {
	for _, res := range rep.Results {
		if res.ID == id {
			return res, true
		}
	}
	return evaluations.Result{}, false
}

func passFail(ok bool) string {
	if ok {
		return "pass"
	}
	return "fail"
}

// retrievalDeltas lists the named retrieval cases before and after, and records
// whether any critical case that passed before fails after.
func retrievalDeltas(before, after evaluations.Report, ids ...string) (deltas []showcase.CaseDelta, criticalRegression bool) {
	for _, id := range ids {
		b, _ := resultOf(before, id)
		a, _ := resultOf(after, id)
		deltas = append(deltas, showcase.CaseDelta{Case: id, Before: passFail(b.Passed), After: passFail(a.Passed)})
	}
	for _, b := range before.Results {
		if a, ok := resultOf(after, b.ID); ok && b.Critical && b.Passed && !a.Passed {
			criticalRegression = true
		}
	}
	return deltas, criticalRegression
}

// replayComparison reads the stored comparison of the release's receipt back and
// rebuilds the report from its stored trials: the numbers in a showcase report
// are the numbers the release gate decided on.
func (r *showRig) replayComparison(releaseID string) (replay.Report, replay.Receipt) {
	r.t.Helper()
	var candidate string
	if err := r.app.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT receipt_id::text FROM knowledge_releases WHERE workspace_id=$1 AND id=$2`, r.ws, releaseID).Scan(&candidate)
	}); err != nil {
		r.t.Fatal(err)
	}
	store := r.release.ReplayStore()
	rec, ok, err := store.LatestReceipt(r.ctx, replay.CandidatePrivate, candidate)
	if err != nil || !ok {
		r.t.Fatalf("no replay receipt for release %s: %t %v", releaseID, ok, err)
	}
	_, rep, err := store.Verify(r.ctx, r.files.execDS, rec.ComparisonID)
	if err != nil {
		r.t.Fatalf("replay report: %v", err)
	}
	return rep, rec
}

// execResult summarises a paired replay for the report: counts, the linked and
// held-out cases before and after, and whether the unrelated cases are
// unchanged.
func execResult(spec showcase.ScenarioSpec, ds replay.Dataset, rep replay.Report, rec replay.Receipt, decision string) *showcase.ExecutionResult {
	cases := map[string]replay.CaseSummary{}
	for _, c := range rep.PerCase {
		cases[c.CaseID] = c
	}
	delta := func(id string) showcase.ExecDelta {
		c := cases[id]
		return showcase.ExecDelta{Case: id, Split: c.Split, Critical: c.Critical, Before: passFail(c.BaselinePass > 0 && c.BaselinePass == c.EligiblePairs), After: passFail(c.CandidatePass > 0 && c.CandidatePass == c.EligiblePairs)}
	}
	out := &showcase.ExecutionResult{Runner: rep.Runner.Kind, DatasetVersion: rep.Dataset.Version, Cases: rep.Dataset.Cases,
		BaselinePass: rep.Arms[replay.ArmBaseline].Pass, CandidatePass: rep.Arms[replay.ArmCandidate].Pass,
		Improved: rep.Paired.Improved, Regressed: rep.Paired.Regressed, InvalidPairs: rep.Paired.InvalidPairs,
		CriticalRegress: rep.Critical.Regressed, SafetyFailures: rep.Arms[replay.ArmCandidate].SafetyFailures, Decision: decision, Receipt: rec.Outcome,
		UnrelatedUnchanged: true}
	for _, c := range rep.PerCase {
		if c.Improved > 0 || c.Regressed > 0 {
			out.Deltas = append(out.Deltas, delta(c.CaseID))
		}
	}
	for _, id := range spec.TaskCases.Linked {
		out.Linked = append(out.Linked, delta(id))
	}
	for _, id := range spec.TaskCases.HeldOut {
		out.HeldOut = append(out.HeldOut, delta(id))
	}
	for _, id := range spec.TaskCases.Unrelated {
		d := delta(id)
		if d.Before != d.After {
			out.UnrelatedUnchanged = false
		}
	}
	return out
}

// metricLines is the KF-36 report of the scenario's workspace over the rows the
// scenario left, as report lines with their denominators.
func (r *showRig) metricLines() []showcase.MetricLine {
	r.t.Helper()
	svc := learningmetrics.New(r.app, r.ws, config.Metrics{MinSample: 1})
	now := time.Now().UTC()
	rep, err := svc.Compute(r.ctx, learningmetrics.Params{From: now.Add(-720 * time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		r.t.Fatalf("metrics: %v", err)
	}
	var out []showcase.MetricLine
	for _, m := range rep.Metrics {
		if len(m.Cohort) != 0 {
			continue
		}
		out = append(out, showcase.MetricLine{ID: m.ID, Status: string(m.Status), Numerator: m.Numerator, Denominator: m.Denominator, Value: m.Value, Reason: string(m.Reason)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// jsonRows returns the rows of a workspace table as JSON text, for leak checks.
func (r *showRig) jsonRows(table string) string {
	r.t.Helper()
	var b strings.Builder
	rows, err := r.pool.Query(r.ctx, fmt.Sprintf(`SELECT to_jsonb(t)::text FROM %s t WHERE workspace_id=$1`, pgx.Identifier{table}.Sanitize()), r.ws)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		b.WriteString(s + "\n")
	}
	return b.String()
}

// reportGap files a gap through the real intake as a trusted agent.
func (r *showRig) reportGap(rep domain.GapReport) domain.Gap {
	r.t.Helper()
	rep.WorkspaceID = r.ws
	gap, err := r.gapStore.Report(r.ctx, rep, "banking-qe")
	if err != nil {
		r.t.Fatal(err)
	}
	return gap
}

// readBody drains and closes a response body.
func readBody(resp *http.Response) string {
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

func jsonOf(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(raw)
}

// isRejection reports whether a publication error is a decision, not a fault.
func isRejection(err error) bool {
	return errors.Is(err, publication.ErrRejected) || errors.Is(err, publication.ErrHeld) || errors.Is(err, publication.ErrStale)
}

// metricLine returns a metric of a scenario's report by ID.
func metricLine(lines []showcase.MetricLine, id string) showcase.MetricLine {
	for _, l := range lines {
		if l.ID == id {
			return l
		}
	}
	return showcase.MetricLine{ID: id, Status: "absent"}
}

// debugRows prints a query result, for use while a scenario is developed.
func (r *showRig) debugRows(query string, args ...any) {
	r.t.Helper()
	_ = r.app.WithWorkspace(r.ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT to_jsonb(q)::text FROM ("+query+") q", args...)
		if err != nil {
			r.t.Logf("debug: %v", err)
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			r.t.Logf("debug: %s", s)
		}
		return nil
	})
}

// assertMetricsExact records that the KF-36 report of the scenario's workspace
// has exactly the denominators the stored rows have, counted here in SQL, and
// that a metric with nothing to divide is null, never zero.
func (r *showRig) assertMetricsExact(id string) {
	r.t.Helper()
	lines := r.metricLines()
	r.rec.Result.Metrics = lines
	var problems []string
	for _, m := range lines {
		if m.Denominator != nil && *m.Denominator == 0 && m.Value != nil {
			problems = append(problems, m.ID+": a zero denominator has a value")
		}
	}
	if m := metricLine(lines, "retrieval_no_hit_rate"); m.Denominator != nil {
		if want := int64(r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1`, r.ws)); *m.Denominator != want {
			problems = append(problems, fmt.Sprintf("retrieval events %d, report %d", want, *m.Denominator))
		}
	}
	if m := metricLine(lines, "proposal_acceptance_rate"); m.Numerator != nil {
		if want := int64(r.count(`SELECT count(DISTINCT proposal_id) FROM proposal_merge_links WHERE workspace_id=$1`, r.ws)); *m.Numerator != want {
			problems = append(problems, fmt.Sprintf("merged proposals %d, report %d", want, *m.Numerator))
		}
	}
	if m := metricLine(lines, "verified_gap_rate"); m.Denominator != nil && m.Numerator != nil {
		published := int64(r.count(`SELECT count(DISTINCT e.gap_id) FROM gap_events e JOIN gap_reports g ON g.workspace_id=e.workspace_id AND g.id=e.gap_id
			WHERE e.workspace_id=$1 AND e.to_state='published' AND g.canonical_gap_id IS NULL`, r.ws))
		effective := int64(r.count(`SELECT count(DISTINCT gap_id) FROM gap_release_effects WHERE workspace_id=$1 AND effect='effective'`, r.ws))
		if *m.Denominator != published || *m.Numerator != effective {
			problems = append(problems, fmt.Sprintf("published %d effective %d, report %d/%d", published, effective, *m.Numerator, *m.Denominator))
		}
	}
	r.rec.Assert(id, "the KF-36 report's denominators equal the stored rows counted independently in SQL, and an empty denominator is null, not zero",
		len(problems) == 0, strings.Join(problems, "; "))
}
