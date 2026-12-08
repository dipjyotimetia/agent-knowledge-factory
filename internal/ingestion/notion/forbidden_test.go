package notion_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// A 403 is a refusal: a fetch must stop the source (ErrUnauthorized), not be
// skipped as vanished (ErrNotFound) while the cursor moves on. The permission
// check still reads it as a confirmed denial.
func TestForbiddenIsNotVanished(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"object":"error","status":403,"code":"restricted_resource"}`))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", true)
	_, err := conn.Fetch(context.Background(), ingestion.ImmutableSourceRef{Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z"})
	if !errors.Is(err, ingestion.ErrUnauthorized) || errors.Is(err, ingestion.ErrNotFound) {
		t.Fatalf("fetch: %v", err)
	}
	state, err := conn.Permissions(context.Background(), ingestion.SourceRef{Location: "notion://page-1"})
	if err != nil || state.Status != ingestion.PermissionDenied {
		t.Fatalf("permissions: %+v %v", state, err)
	}
}

// A 403 that carries Retry-After is a limit: the permission check must not
// read it as a denial, which would revoke the source and purge its evidence.
func TestForbiddenRetryAfterIsNotDenial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"object":"error","status":403}`))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", true)
	state, err := conn.Permissions(context.Background(), ingestion.SourceRef{Location: "notion://page-1"})
	if !errors.Is(err, ingestion.ErrRateLimited) || state.Status == ingestion.PermissionDenied {
		t.Fatalf("permissions: %+v %v", state, err)
	}
}
