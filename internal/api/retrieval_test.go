package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

type httpRig struct {
	t       *testing.T
	handler http.Handler
	svc     *index.Service
	ws      string
	reindex func(sha string, files map[string]string)
}

func newHTTPRig(t *testing.T, mode retrieval.Mode, withRetrieval bool) *httpRig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "api-ret-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	svc := index.NewFixture(t, app)
	svc.Now = func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) }
	cfg := retrieval.DefaultConfig()
	cfg.Mode = mode
	cfg.Apply(svc)
	authn, err := auth.New([]config.Token{
		{Token: "agent-token", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "agent-actor"},
		{Token: "other-token", WorkspaceID: "someone-else", Role: auth.RoleAgent, ActorID: "other-actor"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := api.Deps{
		Ready:      app,
		Workspaces: app,
		Authn:      authn,
		Knowledge:  svc.Published(),
	}
	if withRetrieval {
		deps.Retrieval = retrieval.NewPublic(svc, retrieval.Engine{Config: cfg})
	}
	srv := api.New(deps)
	r := &httpRig{t: t, handler: apicontract.Wrap(t, srv.Handler()), svc: svc, ws: ws}
	r.reindex = func(sha string, files map[string]string) {
		root := t.TempDir()
		files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://h\n---\n# H\n"
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.Reindex(ctx, ws, sha, root); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *httpRig) do(method, target, token string, body []byte) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	return out
}

func httpTree() map[string]string {
	return map[string]string{
		"fields.md": "---\ntype: Note\ntitle: Movement fields\nstatus: stable\nx-akf-domain: events\n---\n\n# Schema\n\nThe `money.amount` field is decimal text.\n",
		"limits.md": "---\ntype: Note\ntitle: Payment limits\nstatus: stable\nx-akf-domain: payments\n---\n\n# Limits\n\nThe retail daily limit is 10,000 AUD.\n",
	}
}

// 34-F: search answers ranked results with release fields from the active
// release. It takes no revision: a pin is refused, never ignored.
func Test34FSearchRoute(t *testing.T) {
	r := newHTTPRig(t, retrieval.ModeLexical, true)
	r.reindex("h1", httpTree())
	route := func(extra string) *httptest.ResponseRecorder {
		return r.do(http.MethodGet, "/v1/search?q="+url.QueryEscape("retail daily limit")+extra, "agent-token", nil)
	}
	now := route("")
	if now.Code != http.StatusOK {
		t.Fatalf("status %d", now.Code)
	}
	body := decode(t, now)
	hits := body["results"].([]any)
	if len(hits) == 0 || hits[0].(map[string]any)["uri"] != "kb://h/limits" {
		t.Fatalf("results: %v", hits)
	}
	for i, hit := range hits {
		if hit.(map[string]any)["rank"].(float64) != float64(i+1) {
			t.Fatalf("rank %v at %d", hit.(map[string]any)["rank"], i)
		}
	}
	if body["release_sha"] != "h1" || body["ranking_version"] != retrieval.RankingVersion || body["release_session_id"] == "" || body["untrusted_content"] != true {
		t.Fatalf("release fields: %v", body)
	}
	for _, limit := range []string{"0", "21", "-1", "x"} {
		if got := route("&limit=" + limit); got.Code != http.StatusBadRequest || decode(t, got)["code"] != "invalid_request" {
			t.Fatalf("limit %q: %d %s", limit, got.Code, got.Body.String())
		}
	}
	for _, rev := range []string{"h1", "other"} {
		if got := route("&revision=" + rev); got.Code != http.StatusBadRequest || decode(t, got)["code"] != "invalid_request" {
			t.Fatalf("revision %q: %d %s", rev, got.Code, got.Body.String())
		}
	}
	if got := r.do(http.MethodGet, "/v1/search?q=x&type=script", "agent-token", nil); got.Code != http.StatusBadRequest || decode(t, got)["code"] != "invalid_request" {
		t.Fatalf("an unknown type: %d %s", got.Code, got.Body.String())
	}
	if got := r.do(http.MethodGet, "/v1/search?q=", "agent-token", nil); got.Code != http.StatusBadRequest {
		t.Fatalf("an empty query: %d", got.Code)
	}
}

// 34-F and 34-C: POST /v1/context returns the bounded bundle for the caller's
// workspace only, with the coded error shape on failure.
func Test34FContextRoute(t *testing.T) {
	r := newHTTPRig(t, retrieval.ModeSections, true)
	r.reindex("h1", httpTree())
	post := func(token string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		return r.do(http.MethodPost, "/v1/context", token, raw)
	}
	rec := post("agent-token", map[string]any{"query": "money.amount", "token_budget": 800})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	bundle := decode(t, rec)
	if bundle["status"] != "ok" || bundle["release_sha"] != "h1" || bundle["untrusted_content"] != true || bundle["estimator"] != retrieval.Estimator {
		t.Fatalf("bundle: %v", bundle)
	}
	if bundle["budget_used"].(float64) > 800 || len(bundle["items"].([]any)) == 0 || len(bundle["citations"].([]any)) == 0 {
		t.Fatalf("bundle bounds: %v", bundle)
	}
	for _, tc := range []struct {
		name  string
		token string
		body  any
		code  int
		kind  string
	}{
		{"unauthenticated", "", map[string]any{"query": "x1"}, http.StatusUnauthorized, ""},
		{"empty query", "agent-token", map[string]any{"query": ""}, http.StatusBadRequest, "invalid_request"},
		{"unknown type", "agent-token", map[string]any{"query": "x1", "types": []string{"script"}}, http.StatusBadRequest, "invalid_request"},
		{"budget", "agent-token", map[string]any{"query": "x1", "token_budget": 99999}, http.StatusBadRequest, "invalid_request"},
		{"unknown field", "agent-token", map[string]any{"query": "x1", "revision": "h1"}, http.StatusBadRequest, "invalid_request"},
		{"candidate field", "agent-token", map[string]any{"query": "x1", "candidate_id": uuid.NewString()}, http.StatusBadRequest, "invalid_request"},
		{"invented session", "agent-token", map[string]any{"query": "x1", "release_session_id": uuid.NewString()}, http.StatusConflict, "revision_changed"},
	} {
		got := post(tc.token, tc.body)
		if got.Code != tc.code {
			t.Fatalf("%s: status %d body %s", tc.name, got.Code, got.Body.String())
		}
		if tc.kind != "" {
			body := decode(t, got)
			if body["code"] != tc.kind || body["message"] == "" || body["error"] != nil {
				t.Fatalf("%s: error shape %v", tc.name, body)
			}
			if strings.Contains(got.Body.String(), "candidate_id") || strings.Contains(got.Body.String(), "script") {
				t.Fatalf("%s: input was echoed: %s", tc.name, got.Body.String())
			}
		}
	}
	big := bytes.Repeat([]byte("a"), 32<<10)
	if got := r.do(http.MethodPost, "/v1/context", "agent-token", append([]byte(`{"query":"`), append(big, []byte(`"}`)...)...)); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversize body: %d", got.Code)
	}
	// Another workspace's credential reads nothing of this one.
	other := post("other-token", map[string]any{"query": "money.amount"})
	if other.Code == http.StatusOK && strings.Contains(other.Body.String(), "kb://h/fields") {
		t.Fatalf("cross-workspace read: %s", other.Body.String())
	}
	if got := r.do(http.MethodPost, "/v1/context?workspace_id=someone-else", "agent-token", []byte(`{"query":"money.amount"}`)); got.Code != http.StatusForbidden {
		t.Fatalf("a workspace override: %d", got.Code)
	}
	// A stale session after the active release moves is a 409 with a stable code.
	sess := bundle["release_session_id"].(string)
	changed := httpTree()
	changed["limits.md"] = strings.ReplaceAll(changed["limits.md"], "10,000", "12,000")
	r.reindex("h2", changed)
	stale := post("agent-token", map[string]any{"query": "money.amount", "release_session_id": sess})
	if stale.Code != http.StatusConflict || decode(t, stale)["code"] != "revision_changed" {
		t.Fatalf("stale session: %d %s", stale.Code, stale.Body.String())
	}
	if got := r.do(http.MethodGet, "/v1/search?q=money.amount&release_session_id="+url.QueryEscape(sess), "agent-token", nil); got.Code != http.StatusConflict {
		t.Fatalf("stale session on search: %d", got.Code)
	}
}

// 34-F: without retrieval configured the search and context routes are
// unavailable.
func Test34FRetrievalRoutesAreUnavailableWithoutRetrieval(t *testing.T) {
	r := newHTTPRig(t, retrieval.ModeLexical, false)
	r.reindex("h1", httpTree())
	if got := r.do(http.MethodPost, "/v1/context", "agent-token", []byte(`{"query":"money.amount"}`)); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", got.Code)
	}
	if got := r.do(http.MethodGet, "/v1/search?q=money.amount", "agent-token", nil); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("search %d", got.Code)
	}
}

// ADR 0025: the HTTP context route takes include_standard_work like MCP and the
// SDK. With no standard work configured it is accepted and ignored.
func TestContextRouteAcceptsIncludeStandardWork(t *testing.T) {
	r := newHTTPRig(t, retrieval.ModeSections, true)
	r.reindex("h1", httpTree())
	raw, _ := json.Marshal(map[string]any{"query": "money.amount", "include_standard_work": true})
	rec := r.do(http.MethodPost, "/v1/context", "agent-token", raw)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	bundle := decode(t, rec)
	for _, it := range bundle["items"].([]any) {
		if it.(map[string]any)["reason"] == retrieval.ReasonStandard {
			t.Fatal("an unconfigured engine sent standard work")
		}
	}
}
