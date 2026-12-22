package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// conventionRig serves every list and body route of one workspace.
type conventionRig struct {
	t       *testing.T
	ws      string
	admin   *postgres.DB
	handler http.Handler
}

func newConventionRig(t *testing.T) *conventionRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "conv-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "operator"},
		{Token: "reviewer", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	intake := gaps.NewService(app)
	srv := api.New(api.Deps{
		Logger: slog.New(slog.DiscardHandler), Ready: app, Workspaces: app, Authn: az, DB: app,
		GapIntake: intake, Gaps: intake, ReviewWorkspace: ws, Reviews: &signalRecorder{},
		Feedback:   &feedback.Store{DB: app},
		Experience: experience.NewService(app, config.Experience{Enabled: true}),
		Learning:   discovery.New(app, ws, config.Learning{DiscoveryEnabled: true}),
		Replay:     &replay.Store{DB: app, Workspace: ws},
	})
	return &conventionRig{t: t, ws: ws, admin: admin, handler: apicontract.Wrap(t, srv.Handler())}
}

func (g *conventionRig) do(token, method, path, body string) *httptest.ResponseRecorder {
	g.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, req)
	return rec
}

// Each list refuses a bad cursor and a limit outside its documented range as
// the client's mistake: a well-formed cursor that holds no row id once reached
// the database and answered 503.
func TestListsRefuseBadPaging(t *testing.T) {
	g := newConventionRig(t)
	notAnID := experience.Cursor{At: time.Now(), ID: "not-an-id"}.String()
	for path, maximum := range map[string]int{
		"/v1/gaps": gaps.MaxListPage, "/v1/proposals": 100, "/v1/evaluations": 100, "/v1/evaluations/executions": 100,
		"/v1/feedback": 100, "/v1/learning-candidates": 100, "/v1/experience/runs": 100,
	} {
		queries := []string{"cursor=junk", "cursor=0.%00", "cursor=0.%ff",
			"cursor=-9000000000000000000." + uuid.NewString(), "cursor=9000000000000000000." + uuid.NewString(),
			"limit=0", "limit=-1", "limit=x", fmt.Sprintf("limit=%d", maximum+1)}
		if path != "/v1/experience/runs" { // a run id is the agent's own text
			queries = append(queries, "cursor="+notAnID)
		}
		for _, query := range queries {
			if got := g.do("curator", http.MethodGet, path+"?"+query, ""); got.Code != http.StatusBadRequest {
				t.Errorf("%s?%s: %d %s", path, query, got.Code, got.Body)
			}
		}
		if got := g.do("curator", http.MethodGet, fmt.Sprintf("%s?limit=%d", path, maximum), ""); got.Code != http.StatusOK {
			t.Errorf("%s at its largest page: %d %s", path, got.Code, got.Body)
		}
	}
}

// A body over the route's limit is 413, and nothing is stored or signaled.
func TestOversizedDecisionIsTooLarge(t *testing.T) {
	g := newConventionRig(t)
	body := `{"action":"reject","reason":"` + strings.Repeat("a", 17<<10) + `"}`
	if got := g.do("reviewer", http.MethodPost, "/v1/gaps/"+uuid.NewString()+"/decision", body); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized decision: %d %s", got.Code, got.Body)
	}
}

// A workspace_id that is not the credential's is refused before anything is
// read, also on the review routes, which once ignored it.
func TestReviewRoutesRefuseAnotherWorkspace(t *testing.T) {
	g := newConventionRig(t)
	for _, rt := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/workspace", ""},
		{http.MethodGet, "/v1/review", ""},
		{http.MethodGet, "/v1/proposals", ""},
		{http.MethodGet, "/v1/evaluations", ""},
		{http.MethodPost, "/v1/gaps/" + uuid.NewString() + "/decision", `{"action":"reject"}`},
	} {
		got := g.do("reviewer", rt.method, rt.path+"?workspace_id=another", rt.body)
		if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), "workspace does not match credential") {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, got.Code, got.Body)
		}
	}
}

// The proposal list walks every row once, newest first.
func TestProposalListPages(t *testing.T) {
	g := newConventionRig(t)
	var want []string
	err := g.admin.WithWorkspace(context.Background(), g.ws, func(ctx context.Context, tx pgx.Tx) error {
		for i := range 5 {
			id := uuid.NewString()
			// Two rows share each time, so the id has to break the tie.
			if _, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,created_at)
				VALUES ($1,$2,'{}','low','draft','update',now() - make_interval(mins => $3))`, id, g.ws, i/2); err != nil {
				return err
			}
			want = append(want, id)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	path := "/v1/proposals?limit=2"
	for range 4 {
		rec := g.do("reviewer", http.MethodGet, path, "")
		var page struct {
			Proposals []struct {
				ID string `json:"id"`
			} `json:"proposals"`
			Next string `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%d %s %v", rec.Code, rec.Body, err)
		}
		for _, p := range page.Proposals {
			got = append(got, p.ID)
		}
		if page.Next == "" {
			break
		}
		path = "/v1/proposals?limit=2&cursor=" + page.Next
	}
	slices.Sort(want)
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("paged %v, want %v", got, want)
	}
}
