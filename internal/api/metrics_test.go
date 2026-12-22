package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type metricsRig struct {
	ws, other string
	fx        metricstest.Fixture
	ids       metricstest.IDs
	app       *postgres.DB
	handler   http.Handler
}

func newMetricsRig(t *testing.T, configure func(*api.Deps, *postgres.DB, string)) *metricsRig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	r := &metricsRig{ws: "metricsapi-" + uuid.NewString(), other: "metricsapi-other-" + uuid.NewString(), fx: metricstest.Load(t), app: app}
	for _, id := range []string{r.ws, r.other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id, RetentionDays: 60}); err != nil {
			t.Fatal(err)
		}
	}
	r.ids = r.fx.Seed(t, admin, app, r.ws)
	r.fx.Cross().Seed(t, admin, app, r.other)
	az, err := auth.New([]config.Token{
		{Token: "agent", WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: "agent-1"},
		{Token: "curator", WorkspaceID: r.ws, Role: auth.RoleCurator, ActorID: "curator-1"},
		{Token: "reviewer", WorkspaceID: r.ws, Role: auth.RoleReviewer, ActorID: "reviewer-1"},
		{Token: "foreign", WorkspaceID: r.other, Role: auth.RoleCurator, ActorID: "curator-2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := learningmetrics.New(app, r.ws, r.fx.Config.Metrics())
	svc.Now = func() time.Time { return r.fx.Window.AsOf }
	deps := api.Deps{
		Logger:  slog.New(slog.DiscardHandler),
		Authn:   az,
		Metrics: svc,
	}
	if configure != nil {
		configure(&deps, app, r.ws)
	}
	r.handler = apicontract.Wrap(t, api.New(deps).Handler())
	return r
}

func (r *metricsRig) get(token, path string) (int, http.Header, string) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.String()
}

const window = "from=2026-11-01T00:00:00Z&to=2026-12-01T00:00:00Z"

func (r *metricsRig) report(t *testing.T, token, query string) learningmetrics.Report {
	t.Helper()
	code, _, body := r.get(token, "/v1/metrics/learning?"+query)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var rep learningmetrics.Report
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

// 36-E: only a curator or a reviewer reads the report. An agent is refused, so
// it cannot infer the activity of other agents from an aggregate. The workspace
// is the principal's: a request field cannot change it, and a credential of
// another workspace gets the answer for a missing object.
func Test36ERoleAndWorkspaceIsolationOnTheMetricsRoute(t *testing.T) {
	r := newMetricsRig(t, nil)
	path := "/v1/metrics/learning?" + window
	if code, _, _ := r.get("", path); code != http.StatusUnauthorized {
		t.Errorf("no credential: %d", code)
	}
	if code, _, _ := r.get("nonsense", path); code != http.StatusUnauthorized {
		t.Errorf("bad credential: %d", code)
	}
	code, _, body := r.get("agent", path)
	var denied map[string]string
	_ = json.Unmarshal([]byte(body), &denied)
	if code != http.StatusForbidden || denied["code"] != "forbidden" || denied["request_id"] == "" || strings.Contains(body, "numerator") {
		t.Errorf("agent: %d %s", code, body)
	}
	for _, token := range []string{"curator", "reviewer"} {
		if rep := r.report(t, token, window); rep.Workspace != r.ws {
			t.Errorf("%s read workspace %q", token, rep.Workspace)
		}
	}
	// A request field never selects the workspace.
	if code, _, _ := r.get("curator", path+"&workspace_id="+r.other); code != http.StatusForbidden {
		t.Errorf("a mismatched workspace_id: %d", code)
	}
	code, _, _ = r.get("curator", path+"&workspace_id="+r.ws)
	if code != http.StatusOK {
		t.Errorf("a matching workspace_id: %d", code)
	}
	// The other workspace's curator is not served this workspace's service.
	code, _, body = r.get("foreign", path)
	var missing map[string]string
	_ = json.Unmarshal([]byte(body), &missing)
	if code != http.StatusNotFound || missing["code"] != "not_found" || strings.Contains(body, r.ws) {
		t.Errorf("a foreign credential: %d %s", code, body)
	}
	// Every figure in a response is the principal's workspace's: the other
	// workspace has three failed runs and no successes.
	rep := r.report(t, "curator", window)
	for _, m := range rep.Metrics {
		if m.ID == learningmetrics.TaskSuccessRate && (*m.Numerator != 7 || *m.Denominator != 10) {
			t.Errorf("task success %d/%d", *m.Numerator, *m.Denominator)
		}
	}
}

// 36-F and 36-B: invalid requests are 400 with the coded error JSON: a stable
// code, a fixed safe message and a request ID. The input is never echoed and
// nothing is computed.
func Test36FValidationErrorsAreCodedJSON(t *testing.T) {
	r := newMetricsRig(t, nil)
	long := strings.Repeat("k", 200)
	for _, tc := range []struct{ name, query, code string }{
		{"over 90 days", "from=2026-01-01T00:00:00Z&to=2026-06-01T00:00:00Z", "range_too_large"},
		{"to before from", "from=2026-12-01T00:00:00Z&to=2026-11-01T00:00:00Z", "invalid_range"},
		{"not a time", "from=last-week", "invalid_range"},
		{"a date", "from=2026-11-01&to=2026-11-30", "invalid_range"},
		{"task kind too long", window + "&task_kind=" + long, "invalid_filter"},
		{"release not a sha", window + "&release=main", "invalid_filter"},
		{"bad breakdown", window + "&breakdown=actor", "invalid_filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, header, body := r.get("curator", "/v1/metrics/learning?"+tc.query)
			var e map[string]string
			if err := json.Unmarshal([]byte(body), &e); err != nil {
				t.Fatal(err)
			}
			if code != http.StatusBadRequest || e["code"] != tc.code || e["message"] == "" || e["request_id"] == "" {
				t.Errorf("%d %s", code, body)
			}
			if _, ok := e["error"]; ok {
				t.Errorf("body carries the removed error field: %s", body)
			}
			if !strings.HasPrefix(header.Get("Content-Type"), "application/json") {
				t.Errorf("content type %s", header.Get("Content-Type"))
			}
			for _, echoed := range []string{"last-week", "main", long, "actor"} {
				if strings.Contains(body, echoed) {
					t.Errorf("the response echoes %q", echoed)
				}
			}
		})
	}
	// Nothing was computed or audited for any of them.
	if n := r.auditCount(t); n != 0 {
		t.Errorf("%d audit records for refused requests", n)
	}
}

func (r *metricsRig) auditCount(t *testing.T) int {
	t.Helper()
	var n int
	err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id = $1 AND object_type = 'learning_metrics'`, r.ws).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// 36-F: the route returns the fixture's measured figures, the body satisfies the
// published schema, and the read is audited under the caller's actor.
func Test36FMetricsRouteReturnsMeasuredFixtureFiguresAndIsAudited(t *testing.T) {
	r := newMetricsRig(t, nil)
	code, header, body := r.get("reviewer", "/v1/metrics/learning?"+window+"&breakdown=task_kind")
	if code != http.StatusOK || header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", code, header)
	}
	root := metricstest.RepoRoot(t)
	path := filepath.Join(root, "schemas", "learning-metrics.schema.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- repository schema
	if err != nil {
		t.Fatal(err)
	}
	var schemaDoc, doc any
	if err := json.Unmarshal(raw, &schemaDoc); err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(path, schemaDoc); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("the response does not satisfy the schema: %v", err)
	}
	var rep learningmetrics.Report
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatal(err)
	}
	for _, want := range r.fx.Expected.All {
		var got *learningmetrics.Metric
		for i := range rep.Metrics {
			m := &rep.Metrics[i]
			match := m.ID == want.ID
			for k, v := range r.ids.Resolve(want.Cohort) {
				match = match && m.Cohort[k] == v
			}
			if match {
				got = m
			}
		}
		if got == nil || got.Status != learningmetrics.Status(want.Status) || (want.Numerator != nil && (got.Numerator == nil || *got.Numerator != *want.Numerator)) {
			t.Errorf("%s %v: %+v, want %+v", want.ID, want.Cohort, got, want)
		}
	}
	if !rep.AsOf.Equal(r.fx.Window.AsOf) || rep.Range.Interval != "[from,to)" {
		t.Errorf("as_of %v range %+v", rep.AsOf, rep.Range)
	}
	if n := r.auditCount(t); n != 1 {
		t.Fatalf("%d audit records", n)
	}
	var actor, action string
	if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT actor, action FROM audit_events WHERE workspace_id = $1 AND object_type = 'learning_metrics'`, r.ws).Scan(&actor, &action)
	}); err != nil {
		t.Fatal(err)
	}
	if actor != "reviewer-1" || action != "learning-metrics-read" {
		t.Errorf("audit actor %q action %q", actor, action)
	}
	// The default window is the 30 days before the clock, in UTC.
	def := r.report(t, "curator", "")
	if def.Range.Days != 30 || !def.Range.To.Equal(r.fx.Window.AsOf) {
		t.Errorf("default range %+v", def.Range)
	}
}

// 36-E: the response carries no raw trace, prompt, identity or source text: no
// run ID, actor ID, correction text, knowledge URI, gap or proposal UUID, check
// reference or release SHA of a run appears except as a labelled digest or
// revision the report is about.
func Test36ENoIdentifiersOrTextInTheResponse(t *testing.T) {
	r := newMetricsRig(t, nil)
	_, _, body := r.get("curator", "/v1/metrics/learning?"+window+"&breakdown=release")
	var forbidden []string
	for _, run := range r.fx.Runs {
		forbidden = append(forbidden, `"`+run.ID+`"`, "fixture-"+run.ID, "check-"+run.ID)
	}
	for _, ids := range []map[string]string{r.ids.Gaps, r.ids.Proposals, r.ids.Comparisons} {
		for _, id := range ids {
			forbidden = append(forbidden, id)
		}
	}
	forbidden = append(forbidden, "kb://", "correction_text", "prompt", "transcript", "api_key", "Bearer", "curator-1")
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Errorf("the response contains %q", f)
		}
	}
	if m := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`).FindString(body); m != "" {
		// The workspace name carries a UUID in tests; nothing else may.
		if !strings.Contains(r.ws, m) {
			t.Errorf("a UUID in the response: %s", m)
		}
	}
}

// 36-F: the route fails closed. An unconfigured service and an unreachable
// database are 503 with a stable code and Retry-After, and no figure or zero.
func Test36FMetricsRouteFailsClosed(t *testing.T) {
	r := newMetricsRig(t, func(d *api.Deps, _ *postgres.DB, _ string) { d.Metrics = nil })
	code, _, body := r.get("curator", "/v1/metrics/learning?"+window)
	var e map[string]string
	_ = json.Unmarshal([]byte(body), &e)
	if code != http.StatusServiceUnavailable || e["code"] != "metrics_unavailable" || strings.Contains(body, "numerator") {
		t.Errorf("unconfigured: %d %s", code, body)
	}

	down := newMetricsRig(t, nil)
	down.app.Close()
	code, header, body := down.get("curator", "/v1/metrics/learning?"+window)
	e = nil
	_ = json.Unmarshal([]byte(body), &e)
	if code != http.StatusServiceUnavailable || e["code"] != "metrics_unavailable" || header.Get("Retry-After") == "" || strings.Contains(body, "numerator") || strings.Contains(body, "ERROR") {
		t.Errorf("database down: %d %s", code, body)
	}
}

// 36-E: requests are counted by outcome in the process counters, with fixed
// labels. The counters carry no workspace, actor or request detail.
func Test36EMetricsRouteCountsOutcomesWithFixedLabels(t *testing.T) {
	r := newMetricsRig(t, nil)
	ok0, forbidden0, invalid0 := telemetry.LearningReports.Value("api", "ok"), telemetry.LearningReports.Value("api", "forbidden"), telemetry.LearningReports.Value("api", "invalid")
	r.get("curator", "/v1/metrics/learning?"+window)
	r.get("agent", "/v1/metrics/learning?"+window)
	r.get("curator", "/v1/metrics/learning?from=bad")
	if telemetry.LearningReports.Value("api", "ok") != ok0+1 || telemetry.LearningReports.Value("api", "forbidden") != forbidden0+1 || telemetry.LearningReports.Value("api", "invalid") != invalid0+1 {
		t.Errorf("counters did not follow the outcomes")
	}
	var out strings.Builder
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{r.ws, r.other, "curator-1", "reviewer-1", "agent-1"} {
		if strings.Contains(out.String(), leaked) {
			t.Errorf("the counters hold %q", leaked)
		}
	}
}
