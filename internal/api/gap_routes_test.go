package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

type gapRig struct {
	t       *testing.T
	ws      string
	handler http.Handler
	deps    api.Deps
}

func newGapRig(t *testing.T) *gapRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "gaprt-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "alice", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"},
		{Token: "bob", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "bob"},
		{Token: "legacy", WorkspaceID: ws, Role: auth.RoleAgent},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator},
	})
	if err != nil {
		t.Fatal(err)
	}
	intake := gaps.NewService(app)
	deps := api.Deps{
		Ready:           app,
		Workspaces:      app,
		Authn:           az,
		GapIntake:       intake,
		Gaps:            intake,
		ReviewWorkspace: ws,
	}
	return &gapRig{t: t, ws: ws, handler: apicontract.Wrap(t, api.New(deps).Handler()), deps: deps}
}

// withStart serves the rig's routes from a new server whose StartGap is
// start.
func (g *gapRig) withStart(start func(context.Context, string) error) {
	g.deps.StartGap = start
	g.handler = apicontract.Wrap(g.t, api.New(g.deps).Handler())
}

func (g *gapRig) do(token, method, path string, body any) *httptest.ResponseRecorder {
	g.t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case []byte:
		reader = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			g.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	g.handler.ServeHTTP(rec, req)
	return rec
}

func (g *gapRig) report(event string) domain.GapReport {
	return domain.GapReport{AgentRunID: "run", TaskKind: "test", Category: domain.CategoryMissingProcedure,
		Summary: "Missing procedure", Observed: "no steps for " + event, Expected: "steps", ClientEventID: event}
}

func decodeInto(t *testing.T, rec *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		t.Fatalf("decode %d %s: %v", rec.Code, rec.Body, err)
	}
}

// Item 1: an agent reads back the gap it filed, another actor does not, the
// idempotency key is per actor, and a credential without an actor is refused
// on every agent gap route rather than sharing one namespace.
func TestAgentGapsAreFiledAndReadUnderOneKey(t *testing.T) {
	g := newGapRig(t)
	rec := g.do("alice", http.MethodPost, "/v1/gaps", g.report("same-key"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("report %d %s", rec.Code, rec.Body)
	}
	var filed domain.Gap
	decodeInto(t, rec, &filed)
	got := g.do("alice", http.MethodGet, "/v1/gaps/"+filed.ID, nil)
	if got.Code != http.StatusOK {
		t.Fatalf("own gap %d %s", got.Code, got.Body)
	}
	// Gap reads carry the untrusted-content marker, as on MCP and the SDK.
	var shown domain.MarkedGap
	decodeInto(t, got, &shown)
	if shown.ID != filed.ID || !shown.UntrustedContent || shown.Notice != domain.GapNotice {
		t.Fatalf("status marker %+v", shown)
	}
	var list struct {
		Gaps             []domain.Gap `json:"gaps"`
		UntrustedContent bool         `json:"untrusted_content"`
		Notice           string       `json:"notice"`
	}
	decodeInto(t, g.do("alice", http.MethodGet, "/v1/gaps", nil), &list)
	if len(list.Gaps) != 1 || list.Gaps[0].ID != filed.ID || !list.UntrustedContent || list.Notice != domain.GapNotice {
		t.Fatalf("own list %+v", list)
	}
	if got := g.do("bob", http.MethodGet, "/v1/gaps/"+filed.ID, nil); got.Code != http.StatusNotFound {
		t.Fatalf("bob read alice's gap: %d", got.Code)
	}
	// The same client_event_id from another actor is that actor's own gap.
	other := g.report("same-key")
	other.Observed = "a different failure"
	rec = g.do("bob", http.MethodPost, "/v1/gaps", other)
	var bobs domain.Gap
	decodeInto(t, rec, &bobs)
	if rec.Code != http.StatusAccepted || bobs.ID == filed.ID {
		t.Fatalf("bob's replay of alice's key returned %d %s", rec.Code, rec.Body)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/v1/gaps"}, {http.MethodGet, "/v1/gaps"}, {http.MethodGet, "/v1/gaps/" + filed.ID},
	} {
		var body any
		if route.method == http.MethodPost {
			body = g.report("legacy")
		}
		got := g.do("legacy", route.method, route.path, body)
		if got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), `"code":"actor_required"`) {
			t.Fatalf("%s %s without an actor: %d %s", route.method, route.path, got.Code, got.Body)
		}
	}
}

// Item 3: a malformed gap id is 404 JSON for every role, never a 500.
func TestMalformedGapIDIsNotFound(t *testing.T) {
	g := newGapRig(t)
	for _, token := range []string{"alice", "curator"} {
		got := g.do(token, http.MethodGet, "/v1/gaps/not-a-uuid", nil)
		if got.Code != http.StatusNotFound || !strings.Contains(got.Body.String(), `"code":"not_found"`) {
			t.Fatalf("%s: %d %s", token, got.Code, got.Body)
		}
	}
}

// Item 4: a rejected report names the field and a fixed reason and never
// echoes the value. Item 7c: an oversized body is 413.
func TestGapValidationNamesTheField(t *testing.T) {
	g := newGapRig(t)
	bad := g.report("bad")
	bad.Category = "ECHO-ME-NOT"
	got := g.do("alice", http.MethodPost, "/v1/gaps", bad)
	var body map[string]any
	decodeInto(t, got, &body)
	if got.Code != http.StatusBadRequest || body["code"] != "invalid_report" || body["field"] != "category" ||
		body["reason"] != domain.ReasonInvalidValue || body["request_id"] == "" || strings.Contains(got.Body.String(), "ECHO-ME-NOT") {
		t.Fatalf("invalid category: %d %s", got.Code, got.Body)
	}
	missing := g.report("missing")
	missing.Summary = ""
	decodeInto(t, g.do("alice", http.MethodPost, "/v1/gaps", missing), &body)
	if body["field"] != "summary" || body["reason"] != domain.ReasonRequired {
		t.Fatalf("missing summary: %v", body)
	}
	huge := g.report("huge")
	huge.Observed = strings.Repeat("x", 70<<10)
	if got := g.do("alice", http.MethodPost, "/v1/gaps", huge); got.Code != http.StatusRequestEntityTooLarge || !strings.Contains(got.Body.String(), "payload_too_large") {
		t.Fatalf("oversized body: %d %s", got.Code, got.Body)
	}
}

// Item 5: a stored gap whose investigation could not be queued is a
// retryable 503 that names the gap, and a retry returns the same gap.
func TestStoredGapWithoutInvestigationNamesTheGap(t *testing.T) {
	g := newGapRig(t)
	g.withStart(func(context.Context, string) error { return errors.New("queue down") })
	got := g.do("alice", http.MethodPost, "/v1/gaps", g.report("queued"))
	var body map[string]string
	decodeInto(t, got, &body)
	if got.Code != http.StatusServiceUnavailable || body["code"] != "investigation_unavailable" || body["gap_id"] == "" || got.Header().Get("Retry-After") == "" {
		t.Fatalf("queue failure: %d %s", got.Code, got.Body)
	}
	g.withStart(func(context.Context, string) error { return nil })
	var again domain.Gap
	decodeInto(t, g.do("alice", http.MethodPost, "/v1/gaps", g.report("queued")), &again)
	if again.ID != body["gap_id"] {
		t.Fatalf("retry returned %s, want %s", again.ID, body["gap_id"])
	}
}

// Item 6: GET /v1/gaps is bounded and paged with a cursor.
func TestGapListIsPaged(t *testing.T) {
	g := newGapRig(t)
	for _, e := range []string{"p1", "p2", "p3"} {
		if got := g.do("alice", http.MethodPost, "/v1/gaps", g.report(e)); got.Code != http.StatusAccepted {
			t.Fatalf("report %d %s", got.Code, got.Body)
		}
	}
	var seen []string
	path := "/v1/gaps?limit=2"
	for range 5 {
		var page struct {
			Gaps       []domain.Gap `json:"gaps"`
			NextCursor string       `json:"next_cursor"`
		}
		decodeInto(t, g.do("curator", http.MethodGet, path, nil), &page)
		for _, gap := range page.Gaps {
			seen = append(seen, gap.ID)
		}
		if page.NextCursor == "" {
			break
		}
		path = "/v1/gaps?limit=2&cursor=" + page.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("paged %v", seen)
	}
	for _, q := range []string{"limit=0", "limit=201", "limit=x", "cursor=nonsense", "cursor=1.not-a-uuid"} {
		if got := g.do("curator", http.MethodGet, "/v1/gaps?"+q, nil); got.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", q, got.Code, got.Body)
		}
	}
}

// Item 7: an unregistered /v1 path or method and a timeout answer the one
// JSON error shape.
func TestUnmatchedRoutesAndTimeoutAreJSON(t *testing.T) {
	g := newGapRig(t)
	check := func(rec *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		var body map[string]string
		decodeInto(t, rec, &body)
		if rec.Code != status || body["code"] != code || body["message"] == "" || body["request_id"] == "" ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("want %d %s, got %d %s (%s)", status, code, rec.Code, rec.Body, rec.Header().Get("Content-Type"))
		}
	}
	check(g.do("alice", http.MethodGet, "/v1/nothing-here", nil), http.StatusNotFound, "not_found")
	rec := g.do("alice", http.MethodDelete, "/v1/gaps", nil)
	check(rec, http.StatusMethodNotAllowed, "method_not_allowed")
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "GET") || !strings.Contains(allow, "POST") {
		t.Fatalf("Allow %q", allow)
	}
	// Unauthenticated is still 401 before any of this.
	if got := g.do("nobody", http.MethodGet, "/v1/nothing-here", nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated unknown route: %d", got.Code)
	}
	az, _ := auth.New([]config.Token{{Token: "slow", WorkspaceID: "ws", Role: auth.RoleAgent, ActorID: "a"}})
	srv := api.New(api.Deps{
		Authn:          az,
		Retrieval:      blockingRetrieval{},
		RequestTimeout: 20 * time.Millisecond,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil)
	req.Header.Set("Authorization", "Bearer slow")
	timed := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(timed, req)
	check(timed, http.StatusServiceUnavailable, "timeout")
}

// blockingRetrieval holds a search until the request ends.
type blockingRetrieval struct{}

func (blockingRetrieval) Search(ctx context.Context, _ string, _ retrieval.SearchRequest) (retrieval.SearchResponse, error) {
	<-ctx.Done()
	return retrieval.SearchResponse{}, ctx.Err()
}

func (blockingRetrieval) Context(context.Context, string, retrieval.ContextRequest) (retrieval.ContextBundle, error) {
	return retrieval.ContextBundle{}, nil
}
