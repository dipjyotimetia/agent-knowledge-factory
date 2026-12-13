package akf

import (
	"errors"
	"net/http"
	"strings"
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

// MCP tool errors get the code, status and retry decision the REST API gives
// the same failure, and the library's schema errors never echo input.
func TestToolErrorsMatchRESTCodes(t *testing.T) {
	gid := "0b0c6e0e-9a8f-4f43-9d1e-0d6c1b2a3c4d"
	for _, tc := range []struct {
		text, code string
		status     int
		retryable  bool
	}{
		{"store_unavailable: gap could not be recorded; retry with the same client_event_id", "store_unavailable", 503, true},
		{"investigation_unavailable: gap " + gid + " was recorded but its investigation could not be queued", "investigation_unavailable", 503, true},
		{"request_cancelled: the request was cancelled", "request_cancelled", 503, true},
		{"not_found: gap not found", "not_found", 404, false},
		{"gap rejected: trace_not_found", "trace_not_found", 404, false},
		{"actor_required: a stable actor identity is required", "actor_required", 403, false},
		{"gap rejected: daily_limit", "daily_limit", 429, false},
		{"experience rejected: experience_disabled", "experience_disabled", 503, false},
		{"profile_disabled: this deployment is retrieval-only; gap reports and feedback need the full factory", "profile_disabled", 503, false},
		{"internal_error: retrieval failed", "internal_error", 500, false},
		{"internal_error: gap could not be recorded", "internal_error", 500, false},
		{"internal_error: the request could not be processed", "internal_error", 500, false},
		{"unauthenticated: authentication required", "unauthenticated", 401, false},
		{`validating "arguments": validating root: enum: "secret-ish" does not equal any of`, "invalid_request", 400, false},
		{"gap rejected: invalid_report field=summary reason=too_long", "invalid_report", 400, false},
	} {
		e := parseToolError("op", tc.text)
		if e.Code != tc.code || e.Status != tc.status || e.Retryable() != tc.retryable {
			t.Errorf("%q = %s %d retry=%v", tc.text, e.Code, e.Status, e.Retryable())
		}
	}
	if e := parseToolError("op", `validating "arguments": enum: "secret-ish"`); e.Message == "" || errors.Is(e, ErrNotFound) || strings.Contains(e.Error(), "secret-ish") {
		t.Fatalf("schema error echoed input: %v", e)
	}
	e := parseToolError("op", "gap rejected: invalid_report field=summary reason=too_long")
	if e.Field != "summary" || e.Reason != "too_long" || !errors.Is(e, ErrInvalidRequest) {
		t.Fatalf("field/reason: %+v", e)
	}
	if e := parseToolError("op", "investigation_unavailable: gap "+gid+" was recorded"); e.GapID != gid {
		t.Fatalf("gap id: %+v", e)
	}
	if e := parseToolError("op", "gap rejected: trace_not_found"); !errors.Is(e, ErrNotFound) {
		t.Fatal("trace_not_found is a not-found")
	}
	if e := parseToolError("op", "actor_required: x"); !errors.Is(e, ErrActorRequired) || !errors.Is(e, ErrForbidden) {
		t.Fatal("actor_required is forbidden")
	}
	rest := failureFrom(503, http.Header{}, []byte(`{"code":"investigation_unavailable","message":"m","request_id":"r","gap_id":"`+gid+`"}`))
	if rest.GapID != gid || !rest.Retryable() {
		t.Fatalf("rest gap id: %+v", rest)
	}
	rest = failureFrom(400, http.Header{}, []byte(`{"code":"invalid_report","message":"m","request_id":"r","field":"summary","reason":"too_long"}`))
	if rest.Field != "summary" || rest.Reason != "too_long" {
		t.Fatalf("rest field: %+v", rest)
	}
	if disabled := failureFrom(503, http.Header{}, []byte(`{"code":"experience_disabled","message":"m","request_id":"r"}`)); disabled.Retryable() || !errors.Is(disabled, ErrExperienceDisabled) {
		t.Fatalf("experience_disabled is not retryable: %+v", disabled)
	}
}

// profile_disabled is final on both transports: a retrieval-only deployment
// refuses the same way until it runs the full factory.
func TestProfileDisabledIsFinalOnBothTransports(t *testing.T) {
	rest := failureFrom(503, http.Header{}, []byte(`{"code":"profile_disabled","message":"m","request_id":"r"}`))
	tool := parseToolError("report", "profile_disabled: this deployment is retrieval-only; gap reports and feedback need the full factory")
	for name, e := range map[string]*Error{"rest": rest, "tool": tool} {
		if e.Code != "profile_disabled" || e.Status != 503 || e.Retryable() {
			t.Errorf("%s: code=%q status=%d retryable=%v", name, e.Code, e.Status, e.Retryable())
		}
		if !errors.Is(e, ErrProfileDisabled) || !errors.Is(e, ErrUnavailable) {
			t.Errorf("%s: errors.Is profile/unavailable = %v/%v", name, errors.Is(e, ErrProfileDisabled), errors.Is(e, ErrUnavailable))
		}
	}
}
