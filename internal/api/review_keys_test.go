package api_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// /v1/proposals and the proposals section of /v1/review name the pull
// request URL git_pr_url, as schemas/proposal.schema.json does. An unaliased
// coalesce() once made both send the key "coalesce".
func TestProposalSummaryKeysOnTheWire(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "review-keys-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	authn, err := auth.New([]config.Token{{Token: "reviewer-token", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer-actor"}})
	if err != nil {
		t.Fatal(err)
	}
	handler := apicontract.Wrap(t, api.New(api.Deps{Ready: app, Workspaces: app, Authn: authn, DB: app}).Handler())
	const prURL = "https://github.com/fixture/knowledge/pull/3"
	err = admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,git_pr_number,git_pr_url)
			VALUES (gen_random_uuid(),$1,'{}','low','open','update',3,$2)`, ws, prURL)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer reviewer-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status %d body %s", path, rec.Code, rec.Body)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	check := func(where string, raw json.RawMessage) {
		t.Helper()
		var rows []map[string]any
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows", where, len(rows))
		}
		want := []string{"approval_status", "created_at", "decision", "git_pr_url", "id"}
		if keys := slices.Sorted(maps.Keys(rows[0])); !slices.Equal(keys, want) {
			t.Fatalf("%s keys = %v, want %v", where, keys, want)
		}
		if rows[0]["git_pr_url"] != prURL {
			t.Fatalf("%s git_pr_url = %v", where, rows[0]["git_pr_url"])
		}
	}
	check("/v1/proposals", get("/v1/proposals")["proposals"])
	review := get("/v1/review")
	check("/v1/review proposals", review["proposals"])
	for _, key := range []string{"gaps", "evaluations", "evidence"} {
		if string(review[key]) != "[]" {
			t.Errorf("/v1/review %s = %s, want []", key, review[key])
		}
	}
}
