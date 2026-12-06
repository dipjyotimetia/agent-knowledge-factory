package akf

import (
	"errors"
	"net/http"
	"testing"
)

// The service answers one error shape: code, message and request_id.
func TestFailureFromReadsCodedShape(t *testing.T) {
	coded := failureFrom(404, http.Header{}, []byte(`{"code":"not_found","message":"gap not found","request_id":"req-1"}`))
	if coded.Code != "not_found" || coded.Message != "gap not found" || coded.RequestID != "req-1" || !errors.Is(coded, ErrNotFound) {
		t.Fatalf("coded: %+v", coded)
	}
}

// A body that is not the coded shape (a proxy's HTML page, an empty body)
// still yields a typed error: the code comes from the status and the request
// id from the X-Request-ID header.
func TestFailureFromFallsBackForNonJSONBodies(t *testing.T) {
	h := http.Header{}
	h.Set("X-Request-ID", "req-2")
	plain := failureFrom(500, h, []byte(`<html>Internal Server Error</html>`))
	if plain.Code != "internal_error" || plain.RequestID != "req-2" || plain.Message != "" {
		t.Fatalf("non-JSON: %+v", plain)
	}
	unavailable := failureFrom(503, http.Header{}, nil)
	if unavailable.Code != "unavailable" || !errors.Is(unavailable, ErrUnavailable) || !unavailable.Retryable() {
		t.Fatalf("503: %+v", unavailable)
	}
	// The removed "error" field is not read.
	old := failureFrom(400, http.Header{}, []byte(`{"error":"bad"}`))
	if old.Message != "" || old.Code != "invalid_request" {
		t.Fatalf("error field: %+v", old)
	}
}
