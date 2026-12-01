package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func TestRequestTimeoutReturnsJSON(t *testing.T) {
	token := "timeout-token-0123456789abcdef"
	authn, err := auth.New([]config.Token{{Token: token, WorkspaceID: "ws", Role: "agent", ActorID: "agent-a"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(nil, nil, nil, authn)
	srv.requestTimeout = 20 * time.Millisecond
	srv.testDelay = 300 * time.Millisecond
	req := httptest.NewRequest(http.MethodGet, "/v1/test-delay", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"timeout"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}
