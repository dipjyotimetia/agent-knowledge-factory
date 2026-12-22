package api_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/jackc/pgx/v5"
)

type failingDB struct{}

func (failingDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	return errors.New("permission denied for table proposals")
}

// A store failure answered with a generic status is logged with its cause and
// the request id the response carries, so it can be traced from the access log.
func TestSwallowedStoreErrorsAreLoggedWithRequestID(t *testing.T) {
	authn, err := auth.New([]config.Token{{Token: "cur", WorkspaceID: "banking-demo", Role: auth.RoleCurator, ActorID: "cara"}})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	srv := api.New(api.Deps{
		Logger: log,
		Authn:  authn,
		DB:     failingDB{},
	})
	handler := api.Observe(log, apicontract.Wrap(t, srv.Handler()))
	for _, path := range []string{"/v1/review", "/v1/proposals", "/v1/evaluations"} {
		buf.Reset()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer cur")
		req.Header.Set("X-Request-ID", "req-12345678")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		var errLine string
		for line := range strings.SplitSeq(buf.String(), "\n") {
			if strings.Contains(line, "level=ERROR") {
				errLine = line
			}
		}
		if !strings.Contains(errLine, "permission denied for table proposals") || !strings.Contains(errLine, "request_id=req-12345678") {
			t.Fatalf("%s: error not logged with request id:\n%s", path, buf.String())
		}
	}
}
