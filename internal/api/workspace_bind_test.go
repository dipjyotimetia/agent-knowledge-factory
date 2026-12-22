package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

func TestBoundProcessRefusesAnotherWorkspace(t *testing.T) {
	az, err := auth.New([]config.Token{
		{Token: "home", WorkspaceID: "banking-demo", Role: auth.RoleAgent, ActorID: "agent-a"},
		{Token: "away", WorkspaceID: "other-demo", Role: auth.RoleAgent, ActorID: "agent-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := api.New(api.Deps{
		Authn:          az,
		BoundWorkspace: "banking-demo",
	})
	h := apicontract.Wrap(t, srv.Handler())
	req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer away")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Body.String() == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer home")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("bound workspace was refused: %s", rec.Body.String())
	}
}
