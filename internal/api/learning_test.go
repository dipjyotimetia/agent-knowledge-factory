package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type learnRig struct {
	ws      string
	handler http.Handler
	svc     *discovery.Service
}

// newLearnRig seeds candidates through ingestion and a scan, then serves the
// read-only API over the same database.
func newLearnRig(t *testing.T, enabled bool, scenarios ...string) learnRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "learnapi-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "alice", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"},
		{Token: "legacy", WorkspaceID: ws, Role: auth.RoleAgent},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "curator"},
		{Token: "reviewer", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer"},
		{Token: "other", WorkspaceID: "other-workspace", Role: auth.RoleCurator, ActorID: "curator2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	exp := experience.NewService(app, config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 100000})
	exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	svc := discovery.New(app, ws, config.Learning{DiscoveryEnabled: enabled})
	svc.Clock = func() time.Time { return learningtest.Base.Add(7 * time.Hour) }
	for _, name := range scenarios {
		s := learningtest.Named(name)
		for _, run := range s.Runs {
			raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes(name + "-")})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := exp.IngestNative(context.Background(), auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(scenarios) > 0 {
		forced := discovery.New(app, ws, config.Learning{DiscoveryEnabled: true})
		forced.Clock = svc.Clock
		for range 5 {
			res, err := forced.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !res.More {
				break
			}
		}
	}
	srv := api.New(api.Deps{
		Logger:     slog.New(slog.NewTextHandler(&strings.Builder{}, nil)),
		Workspaces: app,
		Authn:      az,
		Learning:   svc,
	})
	return learnRig{ws: ws, handler: apicontract.Wrap(t, srv.Handler()), svc: svc}
}

func (r learnRig) get(path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

// Test27FOnlyCuratorsAndReviewersReadCandidates: an agent cannot read, or
// trigger anything through, the candidate routes, and anonymous callers are
// rejected.
func Test27FOnlyCuratorsAndReviewersReadCandidates(t *testing.T) {
	r := newLearnRig(t, true, "three-stale-refs")
	for _, token := range []string{"alice", "legacy"} {
		for _, path := range []string{"/v1/learning-candidates", "/v1/learning-candidates/" + uuid.NewString()} {
			if rec := r.get(path, token); rec.Code != http.StatusForbidden {
				t.Fatalf("%s as %s = %d", path, token, rec.Code)
			}
		}
	}
	if rec := r.get("/v1/learning-candidates", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}
	for _, token := range []string{"curator", "reviewer"} {
		if rec := r.get("/v1/learning-candidates", token); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", token, rec.Code, rec.Body)
		}
	}
	// There is no route that starts a scan or a dispatch.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		req := httptest.NewRequest(method, "/v1/learning-candidates", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer curator")
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d", method, rec.Code)
		}
	}
}

// Test27FDisabledAndCrossWorkspaceAreOpaque: disabled discovery answers 503
// after authentication, and a caller from another workspace sees a 404.
func Test27FDisabledAndCrossWorkspaceAreOpaque(t *testing.T) {
	off := newLearnRig(t, false)
	rec := off.get("/v1/learning-candidates", "curator")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "learning_disabled") {
		t.Fatalf("disabled = %d %s", rec.Code, rec.Body)
	}
	if rec := off.get("/v1/learning-candidates", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled anonymous = %d", rec.Code)
	}
	on := newLearnRig(t, true, "three-stale-refs")
	if rec := on.get("/v1/learning-candidates", "other"); rec.Code != http.StatusNotFound {
		t.Fatalf("cross workspace = %d %s", rec.Code, rec.Body)
	}
}

// Test27EListPagesFiltersAndInspectsMetadataOnly: the list pages by a stable
// cursor, filters by status and kind, rejects bad input, and neither list nor
// detail carries run text or correction text.
func Test27EListPagesFiltersAndInspectsMetadataOnly(t *testing.T) {
	r := newLearnRig(t, true, "three-stale-refs", "two-corrections", "independent-check-failures", "mixed-with-knowledge-signal")
	var all struct {
		Candidates []map[string]any `json:"candidates"`
		Next       string           `json:"next_cursor"`
	}
	decode := func(rec *httptest.ResponseRecorder, into any) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s", rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}
	decode(r.get("/v1/learning-candidates", "curator"), &all)
	if len(all.Candidates) < 4 {
		t.Fatalf("candidates = %d", len(all.Candidates))
	}
	// The served shape is the published schema.
	schemaPath, err := filepath.Abs("../../schemas/learning-candidate.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	rawSchema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var schemaDoc any
	if err := json.Unmarshal(rawSchema, &schemaDoc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(schemaPath, schemaDoc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var served any
	if err := json.Unmarshal(r.get("/v1/learning-candidates", "curator").Body.Bytes(), &served); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(served); err != nil {
		t.Fatalf("response does not match the schema: %v", err)
	}
	// Pages of two walk the whole list once, without repeats.
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		var page struct {
			Candidates []map[string]any `json:"candidates"`
			Next       string           `json:"next_cursor"`
		}
		path := "/v1/learning-candidates?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		decode(r.get(path, "curator"), &page)
		for _, c := range page.Candidates {
			id := c["id"].(string)
			if seen[id] {
				t.Fatalf("candidate %s repeated across pages", id)
			}
			seen[id] = true
		}
		pages++
		if page.Next == "" || pages > 10 {
			break
		}
		cursor = page.Next
	}
	if len(seen) != len(all.Candidates) || pages < 2 {
		t.Fatalf("paged %d candidates over %d pages, list has %d", len(seen), pages, len(all.Candidates))
	}
	var eligible struct {
		Candidates []map[string]any `json:"candidates"`
	}
	decode(r.get("/v1/learning-candidates?status=eligible&kind=human-correction", "reviewer"), &eligible)
	if len(eligible.Candidates) != 1 || eligible.Candidates[0]["kind"] != "human-correction" || eligible.Candidates[0]["status"] != "eligible" {
		t.Fatalf("filtered = %+v", eligible.Candidates)
	}
	for _, bad := range []string{"status=bogus", "kind=nope", "limit=0", "limit=101", "limit=x", "cursor=abc"} {
		if rec := r.get("/v1/learning-candidates?"+bad, "curator"); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d", bad, rec.Code)
		}
	}
	id := eligible.Candidates[0]["id"].(string)
	rec := r.get("/v1/learning-candidates/"+id, "curator")
	var detail map[string]any
	decode(rec, &detail)
	if signals, ok := detail["signals"].([]any); !ok || len(signals) != 2 {
		t.Fatalf("detail = %v", detail)
	}
	body := rec.Body.String()
	whole := r.get("/v1/learning-candidates", "curator").Body.String()
	for _, leaked := range []string{"CANARY", "jane.doe", "example.com", "correction_text", "observed\"", "expected\"", "tool_name"} {
		if strings.Contains(body, leaked) || strings.Contains(whole, leaked) {
			t.Fatalf("response contains %q", leaked)
		}
	}
	for _, key := range []string{"signature", "distinct_run_count", "score", "reason_codes", "observed_release", "severity", "detector_version"} {
		if _, ok := detail[key]; !ok {
			t.Fatalf("detail lacks %s: %v", key, detail)
		}
	}
	if rec := r.get("/v1/learning-candidates/"+uuid.NewString(), "curator"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing = %d", rec.Code)
	}
	if rec := r.get("/v1/learning-candidates/not-a-uuid", "curator"); rec.Code != http.StatusNotFound {
		t.Fatalf("malformed id = %d", rec.Code)
	}
}
