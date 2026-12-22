package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func controlServer(t *testing.T) (*postgres.DB, *postgres.DB, string, http.Handler) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "control-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	var tokens []config.Token
	for _, role := range []string{auth.RoleAgent, auth.RoleCurator, auth.RoleReviewer} {
		tokens = append(tokens, config.Token{Token: role + "-token", WorkspaceID: ws, Role: role, ActorID: role + "-actor"})
	}
	authn, err := auth.New(tokens)
	if err != nil {
		t.Fatal(err)
	}
	svc := index.New(app)
	srv := api.New(api.Deps{
		Ready:      app,
		Workspaces: app,
		Authn:      authn,
		Knowledge:  svc.Published(),
		Retrieval:  retrieval.NewPublic(svc, retrieval.Engine{Config: retrieval.DefaultConfig()}),
	})
	return admin, app, ws, apicontract.Wrap(t, srv.Handler())
}

// 25-G: no HTTP route performs a publication control action for any role.
func Test25GAgentCuratorAndReviewerCannotControlPublication(t *testing.T) {
	_, app, ws, handler := controlServer(t)
	ctx := context.Background()
	type snapshot struct {
		generation int64
		held       bool
		events     int
		quarantine int
		sha        string
	}
	read := func() (s snapshot) {
		t.Helper()
		err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT w.publication_generation,w.publication_hold,w.published_sha,
				(SELECT count(*) FROM publication_control_events WHERE workspace_id=w.id),
				(SELECT count(*) FROM release_quarantines WHERE workspace_id=w.id) FROM workspaces w WHERE w.id=$1`, ws).
				Scan(&s.generation, &s.held, &s.sha, &s.events, &s.quarantine)
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := read()
	body := `{"workspace_id":"` + ws + `","reason":"incident","sha":"` + strings.Repeat("a", 40) + `","expected_generation":0,"publication_hold":false}`
	paths := []string{"/v1/publication", "/v1/publication/status", "/v1/publication/hold", "/v1/publication/rollback", "/v1/publication/resume",
		"/v1/publication/quarantine", "/v1/publication/clear-quarantine", "/v1/control", "/v1/rollback", "/v1/workspace", "/v1/workspace/publication",
		"/v1/releases", "/v1/releases/rollback", "/v1/operator/hold"}
	for _, role := range []string{auth.RoleAgent, auth.RoleCurator, auth.RoleReviewer} {
		for _, path := range paths {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+role+"-token")
				req.Header.Set("Content-Type", "application/json")
				handler.ServeHTTP(rec, req)
				if rec.Code < 400 || rec.Code == http.StatusInternalServerError {
					t.Errorf("%s %s %s = %d", role, method, path, rec.Code)
				}
			}
		}
		// A reviewer decision endpoint does not accept control fields either.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/gaps/"+uuid.NewString()+"/decision", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+role+"-token")
		handler.ServeHTTP(rec, req)
		if rec.Code < 400 {
			t.Errorf("%s approval accepted control payload: %d", role, rec.Code)
		}
	}
	if after := read(); after != before {
		t.Fatalf("a request changed control state: %+v -> %+v", before, after)
	}
}

// publication control: while retrieval is disabled both read routes return a distinct 503.
func Test25DRetrievalUnavailableIs503OnEveryReadRoute(t *testing.T) {
	admin, _, ws, handler := controlServer(t)
	if err := admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET retrieval_unavailable=true WHERE id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/search?q=anything", "/v1/knowledge?uri=kb://x/y", "/v1/knowledge?uri=kb://x/y&revision=" + strings.Repeat("a", 40)} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer agent-token")
		handler.ServeHTTP(rec, req)
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusServiceUnavailable || body["code"] != "retrieval_unavailable" {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
