package apicontract

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// recorder collects what Wrap reports.
type recorder struct {
	testing.TB
	problems int
}

func (r *recorder) Helper()               {}
func (r *recorder) Errorf(string, ...any) { r.problems++ }

// The checker passes a documented exchange and reports each way a server can
// leave the spec. Without this a checker that accepts everything looks green.
func TestWrapReportsDrift(t *testing.T) {
	const (
		times  = `"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"`
		report = `{"workspace_id":"w","agent_run_id":"r","task_kind":"t","category":"missing-knowledge","summary":"s","observed":"o","expected":"e","client_event_id":"c"}`
		marker = `"untrusted_content":true,"notice":"n"`
		gap    = `"id":"0b0c6e0e-9a8f-4f43-9d1e-0d6c1b2a3c4d","state":"new",` + times
	)
	for _, tc := range []struct {
		name, method, path, sent string
		status                   int
		body                     string
		drift                    bool
	}{
		{"documented", "GET", "/v1/gaps/x", "", 200, `{` + gap + `,"report":` + report + `,` + marker + `}`, false},
		{"undeclared field", "GET", "/v1/gaps/x", "", 200, `{` + gap + `,"report":` + report + `,` + marker + `,"extra":1}`, true},
		{"undeclared nested field", "GET", "/v1/gaps/x", "", 200, `{` + gap + `,"report":` + report + `,` + marker + `,"pull_request":{"number":1,"author":"a"}}`, true},
		{"missing field", "GET", "/v1/gaps/x", "", 200, `{` + gap + `,` + marker + `}`, true},
		{"null list", "GET", "/v1/proposals", "", 200, `{"proposals":null}`, true},
		{"empty list", "GET", "/v1/proposals?limit=5", "", 200, `{"proposals":[]}`, false},
		{"undocumented parameter", "GET", "/v1/proposals?page=2", "", 200, `{"proposals":[]}`, true},
		{"parameter out of range", "GET", "/v1/proposals?limit=1000", "", 200, `{"proposals":[]}`, true},
		{"undocumented status", "GET", "/v1/proposals", "", 418, `{"code":"teapot","message":"m","request_id":"r"}`, true},
		{"undocumented route", "GET", "/v1/nothing", "", 200, `{}`, true},
		{"refused body accepted", "POST", "/v1/gaps", `{"category":"nope"}`, 202, `{` + gap + `,"report":` + report + `}`, true},
		{"refused body refused", "POST", "/v1/gaps", `{"category":"nope"}`, 400, `{"code":"invalid_report","message":"m","request_id":"r"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{TB: t}
			h := Wrap(rec, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			out := httptest.NewRecorder()
			h.ServeHTTP(out, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.sent)))
			if (rec.problems > 0) != tc.drift {
				t.Errorf("%d problems reported, want drift %v", rec.problems, tc.drift)
			}
			if out.Code != tc.status || out.Body.String() != tc.body {
				t.Errorf("the answer was changed: %d %s", out.Code, out.Body)
			}
		})
	}
}
