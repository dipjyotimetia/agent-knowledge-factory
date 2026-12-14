package telemetry_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/google/uuid"
)

// 36-E: a label can only take its declared values. A workspace, a run, a gap, a
// user or free text passed as a label is recorded as "other", so the series of
// an instrument are bounded by construction and no identifier appears in them.
func Test36ELabelsAreFixedSetsNeverIdentifiers(t *testing.T) {
	reg := telemetry.NewRegistry()
	c := reg.NewCounter("t_events_total", "events", telemetry.Label{Name: "kind", Allowed: []string{"a", "b"}}, telemetry.Label{Name: "result", Allowed: []string{"ok"}})
	hostile := []string{uuid.NewString(), "workspace-acme-bank", "alice@example.com", "kb://banking/secret/path", "run-" + uuid.NewString(), strings.Repeat("x", 4096), "", "A"}
	for _, v := range hostile {
		c.Inc(v, "ok")
		c.Inc("a", v)
	}
	c.Inc("a", "ok")
	c.Add(2, "b", "ok")
	c.Inc() // too few labels: both are "other"
	if got := c.Value("a", "ok"); got != 1 {
		t.Errorf("a/ok = %d", got)
	}
	if got := c.Value("b", "ok"); got != 2 {
		t.Errorf("b/ok = %d", got)
	}
	allowed := map[string]bool{"a": true, "b": true, "ok": true, telemetry.Other: true}
	for _, s := range reg.Series() {
		for _, v := range s[1:] {
			if !allowed[v] {
				t.Errorf("series label %q is not a declared value", v)
			}
		}
	}
	var out bytes.Buffer
	if err := reg.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, v := range hostile {
		if len(v) > 3 && strings.Contains(text, v) {
			t.Errorf("the exposition holds %q", v[:min(len(v), 20)])
		}
	}
	if regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-`).MatchString(text) {
		t.Errorf("a UUID reached the exposition")
	}
	if len(reg.Series()) > 3*3 {
		t.Errorf("series are not bounded by the label sets: %d", len(reg.Series()))
	}
}

// 36-E: the shipped instruments use fixed sets only, and an unexpected value is
// "other" for each of them.
func Test36EDefaultInstrumentsRejectIdentifiers(t *testing.T) {
	id := uuid.NewString()
	telemetry.LearningReports.Inc(id, id)
	telemetry.ExperienceEvents.Inc(id, id)
	telemetry.ExperienceRejections.Inc(id)
	telemetry.DetectorSignals.Inc(id)
	telemetry.ReplayComparisons.Inc(id, id)
	telemetry.LearningReportSeconds.Observe(0.2, id)
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), id) {
		t.Fatal("an identifier became a label")
	}
	if !strings.Contains(out.String(), `result="other"`) {
		t.Errorf("an unexpected value must be recorded as other:\n%s", out.String())
	}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		if regexp.MustCompile(`(workspace|actor|run_id|gap|user|uri)=`).MatchString(line) {
			t.Errorf("a high-cardinality label name: %s", line)
		}
	}
}

// 36-E: the exposition is deterministic and a histogram is cumulative.
func TestOperationalSeriesAreExposed(t *testing.T) {
	telemetry.HTTPRequests.Inc("GET /healthz", "GET", "2xx")
	telemetry.HTTPRequestSeconds.Observe(0.01, "GET /healthz")
	telemetry.PublicationOperations.Inc("push", "promoted")
	telemetry.InvestigationSteps.Inc("prepare", "ok")
	telemetry.GitHubRequests.Inc("GET", "ok")
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, series := range []string{
		"akf_http_requests_total",
		"akf_http_request_seconds",
		"akf_publication_operations_total",
		"akf_investigation_steps_total",
		"akf_github_requests_total",
	} {
		if !strings.Contains(text, series) {
			t.Errorf("missing %s", series)
		}
	}
}

func Test36EExpositionIsDeterministicAndCumulative(t *testing.T) {
	reg := telemetry.NewRegistry()
	h := reg.NewHistogram("t_seconds", "t", []float64{1, 5}, telemetry.Label{Name: "surface", Allowed: []string{"api", "cli"}})
	for _, v := range []float64{0.5, 2, 9} {
		h.Observe(v, "api")
	}
	render := func() string {
		var b bytes.Buffer
		if err := reg.WriteText(&b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	first := render()
	if first != render() {
		t.Errorf("exposition is not deterministic")
	}
	for _, want := range []string{`t_seconds_bucket{surface="api",le="1"} 1`, `t_seconds_bucket{surface="api",le="5"} 2`, `t_seconds_bucket{surface="api",le="+Inf"} 3`, `t_seconds_count{surface="api"} 3`} {
		if !strings.Contains(first, want) {
			t.Errorf("missing %q in\n%s", want, first)
		}
	}
	if h.Count("api") != 3 {
		t.Errorf("count %d", h.Count("api"))
	}
}

// 36-E: the scrape endpoint is off unless addressed, refuses a non-loopback
// address without a token, requires the token when one is set and serves
// nothing but /metrics.
func Test36EScrapeEndpointIsRestricted(t *testing.T) {
	for _, tc := range []struct {
		addr, token string
		ok          bool
	}{
		{"", "", true},
		{"127.0.0.1:9100", "", true},
		{"[::1]:9100", "", true},
		{"localhost:9100", "", true},
		{":9100", "", false},
		{"0.0.0.0:9100", "", false},
		{"10.1.2.3:9100", "", false},
		{"0.0.0.0:9100", "secret", true},
		{"not an address", "", false},
	} {
		if err := telemetry.CheckAddress(tc.addr, tc.token); (err == nil) != tc.ok {
			t.Errorf("%q token=%q: %v", tc.addr, tc.token, err)
		}
	}
	reg := telemetry.NewRegistry()
	reg.NewCounter("t_total", "t").Inc()
	do := func(h http.Handler, path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	secured := telemetry.Handler(reg, "secret", telemetry.Health{})
	if rec := do(secured, "/metrics", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := do(secured, "/metrics", "Bearer wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", rec.Code)
	}
	if rec := do(secured, "/metrics", "secret"); rec.Code != http.StatusUnauthorized {
		t.Errorf("token without the Bearer scheme: %d", rec.Code)
	}
	if rec := do(secured, "/metrics", "Bearer secret"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "t_total 1") {
		t.Errorf("right token: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/", "/v1/workspace", "/metrics/extra"} {
		if rec := do(secured, path, "Bearer secret"); rec.Code != http.StatusNotFound {
			t.Errorf("%s served %d", path, rec.Code)
		}
	}
	if rec := do(telemetry.Handler(reg, "", telemetry.Health{}), "/metrics", ""); rec.Code != http.StatusOK {
		t.Errorf("loopback handler: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/metrics", nil)
	rec := httptest.NewRecorder()
	telemetry.Handler(reg, "", telemetry.Health{}).ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Errorf("POST /metrics succeeded")
	}
	_ = io.Discard
}

func TestHealthAndReadyHideErrors(t *testing.T) {
	h := telemetry.Handler(telemetry.NewRegistry(), "secret", telemetry.Health{Ready: func(context.Context) error {
		return errors.New("database password=secret down")
	}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) || !strings.Contains(rec.Body.String(), `"version":"dev"`) {
		t.Fatalf("health %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "password") || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("ready %d %s", rec.Code, rec.Body)
	}
	ready := telemetry.Handler(telemetry.NewRegistry(), "", telemetry.Health{Ready: func(context.Context) error { return nil }})
	rec = httptest.NewRecorder()
	ready.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ready"`) {
		t.Fatalf("ready ok %d %s", rec.Code, rec.Body)
	}
}

func TestNilInstrumentsAreSafe(t *testing.T) {
	var c *telemetry.Counter
	var h *telemetry.Histogram
	c.Inc()
	h.Observe(1)
	if c.Value() != 0 || h.Count() != 0 {
		t.Fatal("a nil instrument reported a value")
	}
}

func TestPublicationReadinessDoesNotRequireTemporal(t *testing.T) {
	h := telemetry.HealthHandler(telemetry.Health{
		Ready:            func(context.Context) error { return errors.New("temporal unavailable") },
		PublicationReady: func(context.Context) error { return nil },
	})
	for path, want := range map[string]int{"/readyz": 503, "/readyz/publication": 200} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want || strings.Contains(rec.Body.String(), "temporal") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}
