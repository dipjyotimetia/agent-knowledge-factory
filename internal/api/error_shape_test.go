package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// writeError answers the coded shape with the legacy error field kept, and a
// code derived from the status.
func TestWriteErrorEmitsCodedShape(t *testing.T) {
	cases := map[int]string{
		http.StatusBadRequest:          "invalid_request",
		http.StatusUnauthorized:        "unauthenticated",
		http.StatusForbidden:           "forbidden",
		http.StatusNotFound:            "not_found",
		http.StatusInternalServerError: "internal_error",
		http.StatusBadGateway:          "unavailable",
		http.StatusServiceUnavailable:  "unavailable",
	}
	for status, code := range cases {
		rec := httptest.NewRecorder()
		rec.Header().Set("X-Request-ID", "req-abc")
		writeError(rec, status, "something failed")
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != status || body["code"] != code || body["message"] != "something failed" ||
			body["error"] != body["message"] || body["request_id"] != "req-abc" {
			t.Fatalf("status %d: %v", status, body)
		}
	}
	// Without a request id header the body still carries one.
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusNotFound, "x")
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["request_id"] == "" {
		t.Fatalf("missing request_id: %v", body)
	}
}
