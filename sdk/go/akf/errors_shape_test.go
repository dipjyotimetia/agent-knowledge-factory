package akf

import (
	"errors"
	"net/http"
	"testing"
)

// The service answers one error shape (code, message, request_id) and keeps the
// legacy error field. The client reads either, so an older server that sent
// only {"error"} still yields a typed error with a code and a request id.
func TestFailureFromReadsCodedAndLegacyShapes(t *testing.T) {
	coded := failureFrom(404, http.Header{}, []byte(`{"code":"not_found","message":"gap not found","error":"gap not found","request_id":"req-1"}`))
	if coded.Code != "not_found" || coded.Message != "gap not found" || coded.RequestID != "req-1" || !errors.Is(coded, ErrNotFound) {
		t.Fatalf("coded: %+v", coded)
	}
	h := http.Header{}
	h.Set("X-Request-ID", "req-2")
	legacy := failureFrom(500, h, []byte(`{"error":"internal error"}`))
	if legacy.Code != "internal_error" || legacy.Message != "internal error" || legacy.RequestID != "req-2" {
		t.Fatalf("legacy: %+v", legacy)
	}
	unavailable := failureFrom(503, http.Header{}, []byte(`{"error":"store is not configured"}`))
	if !errors.Is(unavailable, ErrUnavailable) || !unavailable.Retryable() {
		t.Fatalf("503: %+v", unavailable)
	}
}
