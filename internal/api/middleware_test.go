package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

func TestRequestIDRouteAndErrorBody(t *testing.T) {
	token := "middleware-token-0123456789abcd"
	authn, err := auth.New([]config.Token{{Token: token, WorkspaceID: "ws", Role: "agent", ActorID: "agent-a"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Deps{
		Authn: authn,
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := Observe(log, apicontract.Wrap(t, srv.Handler()))

	req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("X-Request-ID", "req-12345678")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-ID") != "req-12345678" {
		t.Fatalf("header %q", rec.Header().Get("X-Request-ID"))
	}
	var unauth map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &unauth); err != nil {
		t.Fatal(err)
	}
	if unauth["request_id"] != "req-12345678" {
		t.Fatalf("error request_id %q", unauth["request_id"])
	}

	bad := httptest.NewRequest(http.MethodGet, "/v1/gaps/abc", nil)
	bad.Header.Set("Authorization", "Bearer "+token)
	bad.Header.Set("X-Request-ID", "bad")
	rec = httptest.NewRecorder()
	before := telemetry.HTTPRequests.Value("GET /v1/gaps/{id}", "GET", "5xx") + telemetry.HTTPRequests.Value("GET /v1/gaps/{id}", "GET", "4xx")
	handler.ServeHTTP(rec, bad)
	if rec.Header().Get("X-Request-ID") == "bad" || len(rec.Header().Get("X-Request-ID")) < 8 {
		t.Fatalf("invalid id kept: %q", rec.Header().Get("X-Request-ID"))
	}
	var body map[string]string
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
	}
	if body["request_id"] != "" && body["request_id"] != rec.Header().Get("X-Request-ID") {
		t.Fatalf("body request_id %q header %q", body["request_id"], rec.Header().Get("X-Request-ID"))
	}
	after := telemetry.HTTPRequests.Value("GET /v1/gaps/{id}", "GET", "5xx") + telemetry.HTTPRequests.Value("GET /v1/gaps/{id}", "GET", "4xx")
	if after != before+1 {
		t.Fatalf("route counter %d -> %d status %d", before, after, rec.Code)
	}
	if telemetry.HTTPRequests.Value("/v1/gaps/abc", "GET", "5xx") != 0 {
		t.Fatal("raw path became a route label")
	}
}

func TestStatusRecorderUnwrapsForResponseController(t *testing.T) {
	inner := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: inner}
	if err := http.NewResponseController(rec).Flush(); err != nil || !inner.Flushed {
		t.Fatalf("flush through the recorder: err %v flushed %v", err, inner.Flushed)
	}
}

// The logged status is the one the client saw: the first final status, not a
// later superfluous WriteHeader or an informational 1xx.
func TestStatusRecorderKeepsFirstStatus(t *testing.T) {
	inner := httptest.NewRecorder()
	rec := &statusRecorder{ResponseWriter: inner}
	rec.WriteHeader(http.StatusEarlyHints)
	rec.WriteHeader(http.StatusCreated)
	rec.WriteHeader(http.StatusInternalServerError)
	if rec.status != http.StatusCreated {
		t.Fatalf("status %d", rec.status)
	}
	var flusher http.Flusher = rec
	flusher.Flush()
	if !inner.Flushed {
		t.Fatal("Flush did not reach the inner writer")
	}
}
