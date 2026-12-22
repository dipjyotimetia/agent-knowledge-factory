package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

// slowRetrieval blocks a search long enough to trip a short request timeout.
type slowRetrieval struct{ delay time.Duration }

func (k slowRetrieval) Search(context.Context, string, retrieval.SearchRequest) (retrieval.SearchResponse, error) {
	time.Sleep(k.delay)
	return retrieval.SearchResponse{}, nil
}

func (slowRetrieval) Context(context.Context, string, retrieval.ContextRequest) (retrieval.ContextBundle, error) {
	return retrieval.ContextBundle{}, nil
}

func TestRequestTimeoutReturnsJSON(t *testing.T) {
	token := "timeout-token-0123456789abcdef"
	authn, err := auth.New([]config.Token{{Token: token, WorkspaceID: "ws", Role: "agent", ActorID: "agent-a"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Deps{
		Authn:          authn,
		Retrieval:      slowRetrieval{delay: 300 * time.Millisecond},
		RequestTimeout: 20 * time.Millisecond,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"timeout"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

// With a request timeout configured (the default), the metrics and access log
// must still name the matched route, not "other".
func TestRouteLabelSurvivesTheTimeoutWrapper(t *testing.T) {
	token := "route-token-0123456789abcdefgh"
	authn, err := auth.New([]config.Token{{Token: token, WorkspaceID: "ws", Role: "agent", ActorID: "agent-a"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Deps{
		Authn:          authn,
		RequestTimeout: 5 * time.Second,
	})
	handler := Observe(slog.New(slog.NewTextHandler(io.Discard, nil)), apicontract.Wrap(t, srv.Handler()))
	req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	class := func(code int) string { return telemetry.CodeClass(code) }
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := telemetry.HTTPRequests.Value("GET /v1/workspace", "GET", class(rec.Code)); got < 1 {
		t.Fatalf("route label lost under the timeout wrapper: status %d, labelled count %d", rec.Code, got)
	}
}

// A request that timed out keeps its in-flight slot until its handler really
// returns: TimeoutHandler answers on time but leaves the handler running.
func TestTimedOutRequestHoldsInFlightSlot(t *testing.T) {
	token := "inflight-token-0123456789abcdef"
	authn, err := auth.New([]config.Token{{Token: token, WorkspaceID: "ws", Role: "agent", ActorID: "agent-a"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Deps{
		Authn:          authn,
		Retrieval:      slowRetrieval{delay: 500 * time.Millisecond},
		RequestTimeout: 20 * time.Millisecond,
		ActorLimits:    ActorLimits{InFlight: ratelimit.NewGate(1)},
	})
	handler := apicontract.Wrap(t, srv.Handler())
	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/search?q=x", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	if rec := do(); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request while the first handler still runs: %d %s", rec.Code, rec.Body)
	}
}
