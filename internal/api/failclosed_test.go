package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

// 37-G: a control API built without an authenticator serves no protected route.
// Before remote MCP it registered every /v1 route unauthenticated and relied on each
// handler to notice the missing principal.
func Test37G_AuthlessControlAPIDeniesEveryProtectedRoute(t *testing.T) {
	srv := api.New(api.Deps{
		Ready: readyFunc(func(context.Context) error { return nil }),
	})
	h := apicontract.Wrap(t, srv.Handler())
	routes := []struct{ method, path string }{
		{"GET", "/v1/workspace"}, {"GET", "/v1/search?q=x"}, {"GET", "/v1/knowledge?uri=kb://a/b"}, {"POST", "/v1/context"},
		{"GET", "/v1/gaps"}, {"POST", "/v1/gaps"}, {"GET", "/v1/gaps/x"}, {"POST", "/v1/gaps/x/decision"}, {"GET", "/v1/proposals"},
		{"GET", "/v1/evaluations"}, {"GET", "/v1/review"}, {"POST", "/v1/experience/events"}, {"GET", "/v1/experience/runs"},
		{"GET", "/v1/experience/runs/r"}, {"GET", "/v1/experience/stats"}, {"POST", "/v1/feedback"}, {"GET", "/v1/feedback"},
		{"GET", "/v1/feedback/x"}, {"POST", "/v1/feedback/x/classification"}, {"POST", "/v1/feedback/x/dismissal"},
		{"GET", "/v1/learning-candidates"}, {"GET", "/v1/learning-candidates/x"},
		{"GET", "/v1/anything-registered-later"}, {"DELETE", "/v1/gaps/x"},
	}
	for _, r := range routes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(r.method, r.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer anything")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d", r.method, r.path, rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["code"] != "unauthenticated" || body["request_id"] == "" {
			t.Errorf("%s %s body = %q", r.method, r.path, rec.Body.String())
		}
	}
	// Health stays open for the process manager.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
}

// 37-E: readiness reports the remote MCP state without detail.
func Test37E_ReadyzReportsMCPStatus(t *testing.T) {
	srv := api.New(api.Deps{
		Ready: readyFunc(func(context.Context) error { return nil }),
	})
	read := func() map[string]string {
		rec := httptest.NewRecorder()
		apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if body := read(); body["mcp"] != "" {
		t.Fatalf("readyz = %v", body)
	}
	state := "enabled"
	srv = api.New(api.Deps{
		Ready:     readyFunc(func(context.Context) error { return nil }),
		MCPStatus: func() string { return state },
	})
	if body := read(); body["mcp"] != "enabled" || body["status"] != "ready" || len(body) != 2 {
		t.Fatalf("readyz = %v", body)
	}
	state = "degraded"
	if body := read(); body["mcp"] != "degraded" {
		t.Fatalf("readyz = %v", body)
	}
}
