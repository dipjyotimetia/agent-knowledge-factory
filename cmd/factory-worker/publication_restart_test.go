package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type webhookForge struct{ *publish.Memory }

func (f webhookForge) Resolve(ctx context.Context) (publish.Identity, string, error) {
	id, head, err := f.Memory.Resolve(ctx)
	id.Installation = "42"
	return id, head, err
}

func TestColdWorkerPublishesWithoutTemporal(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws, sha := "cold-"+uuid.NewString(), strings.Repeat("a", 40)
	forge := webhookForge{publish.NewMemory(sha, map[string]string{
		"index.md": "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://release\n---\n# Release\n",
		"note.md":  "---\ntype: Note\ntitle: Pipeline protocol\nstatus: stable\nsources:\n  - resource: github://fixture/sources/policy.md\n---\n\nThe pipeline protocol marker is teal.\n",
	})}
	identity, _, err := forge.Resolve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE workspaces SET publication_hold=false WHERE id=$1", ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cases := make([]evaluations.Case, 20)
	for i := range cases {
		cases[i] = evaluations.Case{ID: uuid.NewString(), Kind: "documentation-gap", RetrievalQuery: "pipeline protocol", Answer: "teal", Extract: "contains", Critical: true}
	}
	suite := filepath.Join(t.TempDir(), "suite.json")
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(suite, raw, 0600); err != nil {
		t.Fatal(err)
	}
	newService := func(db *postgres.DB, reader *index.Service) *publication.Service {
		return &publication.Service{DB: db, Index: reader, Forge: forge, Workspace: ws, Identity: identity, CasesPath: suite, PolicyDigest: "fixture-policy",
			Sources: func(context.Context, publication.EvidenceQuery) (publication.EvidenceSet, error) {
				return publication.EvidenceSet{{ID: "policy", Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40), Digest: "fixture", Classification: "policy", Content: "The pipeline protocol marker is teal."}}, nil
			}}
	}
	ingress := newService(app, index.New(app))
	before, err := ingress.Baseline(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const signingKey = "synthetic-webhook-key"
	handler := api.New(api.Deps{WebhookSecret: signingKey, Publication: ingress}).Handler()
	body, err := json.Marshal(map[string]any{
		"ref": "refs/heads/" + identity.Branch, "after": sha, "repository": map[string]string{"full_name": identity.Repository},
		"installation": map[string]int{"id": 42},
	})
	if err != nil {
		t.Fatal(err)
	}
	var op string
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook", strings.NewReader(string(body)))
		req.Header.Set("X-Hub-Signature-256", api.Sign(signingKey, body))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", "fixture-merge")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var reply struct {
			ID string `json:"operation_id"`
		}
		if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || reply.ID == "" || op != "" && op != reply.ID {
			t.Fatalf("webhook did not reuse the durable operation: %d %s", rec.Code, rec.Body)
		}
		op = reply.ID
	}
	// Reserve a local address without serving gRPC on it. No Temporal process
	// or external host can make this test accidentally pass.
	temporal, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer temporal.Close()
	health, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := health.Addr().String()
	_ = health.Close()
	// The provider refuses every request. The sync has to ask it anyway.
	var asked atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer provider.Close()
	conf := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(conf, []byte(`workspace:
  workspace_id: `+ws+`
  display_name: Cold start
sources:
  - id: policy
    provider: github
    mode: tracked
    owner: fixture
    repo: sources
    tracked_ref: main
    credential_ref: env:FIXTURE_SOURCE_KEY
    base_url: `+provider.URL+`
    allow_hosts: ["`+strings.TrimPrefix(provider.URL, "http://")+`"]
    allow_paths: ["policy.md"]
    workspace_shareable: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"AKF_CONFIG": conf, "FIXTURE_SOURCE_KEY": "synthetic",
		"AKF_DEV": "1", "AKF_REQUIRE_BRANCH_RULESET": "0", "AKF_WORKSPACE_ID": ws,
		"AKF_DATABASE_URL": testutil.AppDSN(), "TEMPORAL_ADDRESS": temporal.Addr().String(),
		"AKF_HEALTH_ADDR": addr, "AKF_STARTUP_RETRY_TIMEOUT": "5s",
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- workWithPublication(ctx, slog.New(slog.DiscardHandler), func(k string) string { return env[k] },
			func(_ config.Config, db *postgres.DB, reader *index.Service, _ func(string) string) (*publication.Service, error) {
				return newService(db, reader), nil
			})
	}()
	published := false
	for !published {
		select {
		case err := <-done:
			t.Fatalf("cold worker stopped before publishing: %v", err)
		case <-ctx.Done():
			t.Fatal("publication did not drain without Temporal")
		case <-time.After(50 * time.Millisecond):
		}
		got, err := ingress.Baseline(ctx)
		if err != nil {
			t.Fatal(err)
		}
		published = got.SHA == sha && got.Generation > before.Generation
	}
	// Permission changes and retention do not wait for Temporal either, and
	// the jobs that start investigations do.
	store := jobs.Store{DB: app, Workspace: ws}
	for finished := 0; finished < 2; {
		select {
		case err := <-done:
			t.Fatalf("cold worker stopped before its jobs ran: %v", err)
		case <-ctx.Done():
			t.Fatal("source sync and retention did not run without Temporal")
		case <-time.After(50 * time.Millisecond):
		}
		status, err := store.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		finished = 0
		for _, s := range status {
			switch s.Kind {
			case jobs.KindSources, jobs.KindRetention:
				if s.Runs > 0 {
					finished++
				}
			default:
				t.Fatalf("job %s was scheduled without Temporal", s.Kind)
			}
		}
	}
	if asked.Load() == 0 {
		t.Fatal("the source sync did not check the provider")
	}
	client := &http.Client{Timeout: 2 * time.Second}
	for path, want := range map[string]int{"/readyz/publication": 200, "/readyz": 503} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: got %d, want %d", path, resp.StatusCode, want)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop during the Temporal dial")
	}
}
