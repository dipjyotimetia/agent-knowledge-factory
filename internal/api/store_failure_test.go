package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Only a plausibly transient gap store failure is 503 with Retry-After; a
// permanent one is 500 internal_error, which a client does not retry.
func TestGapStoreFailureIsRetryableOnlyWhenTransient(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&pgconn.PgError{Code: "40001"}, http.StatusServiceUnavailable, "store_unavailable"},
		{fmt.Errorf("insert: %w", &pgconn.PgError{Code: "08006"}), http.StatusServiceUnavailable, "store_unavailable"},
		{context.DeadlineExceeded, http.StatusServiceUnavailable, "store_unavailable"},
		{&pgconn.PgError{Code: "23514"}, http.StatusInternalServerError, "internal_error"},
		{errors.New("scan: unexpected column"), http.StatusInternalServerError, "internal_error"},
	} {
		rec := httptest.NewRecorder()
		writeStoreFailure(rec, tc.err)
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != tc.status || body.Code != tc.code {
			t.Fatalf("%v: %d %s", tc.err, rec.Code, rec.Body.String())
		}
		if retry := rec.Header().Get("Retry-After"); (tc.status == http.StatusServiceUnavailable) != (retry != "") {
			t.Fatalf("%v: Retry-After %q", tc.err, retry)
		}
	}
}
