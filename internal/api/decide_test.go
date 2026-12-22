package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

// A rejection reaches the signaler attributed to the authenticated reviewer,
// with a bounded reason that is screened for secrets and personal data.
func TestRejectIsAttributedAndItsReasonScreened(t *testing.T) {
	authn, err := auth.New([]config.Token{{Token: "review-secret", WorkspaceID: "ws", Role: auth.RoleReviewer, ActorID: "alice"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []domain.ReviewSignal
	var fail error
	srv := api.New(api.Deps{
		Authn: authn,
		Reviews: signalFunc(func(_ context.Context, _ string, s domain.ReviewSignal) error {
			got = append(got, s)
			return fail
		}),
	})
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/gaps/0b0c6e0e-9a8f-4f43-9d1e-0d6c1b2a3c4d/decision", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer review-secret")
		req.Header.Set("X-Request-ID", "req-12345678")
		rec := httptest.NewRecorder()
		api.Observe(nil, apicontract.Wrap(t, srv.Handler())).ServeHTTP(rec, req)
		return rec
	}
	if rec := post(`{"action":"reject","reason":"wrong limit, mail bob@example.com"}`); rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if len(got) != 1 || got[0].Actor != "alice" || got[0].Role != auth.RoleReviewer || !got[0].Rejected || got[0].RequestID != "req-12345678" {
		t.Fatalf("signal %+v", got)
	}
	if strings.Contains(got[0].Reason, "bob@example.com") || !strings.HasPrefix(got[0].Reason, "wrong limit") {
		t.Fatalf("reason not screened: %q", got[0].Reason)
	}
	if rec := post(`{"action":"reject","reason":"` + strings.Repeat("x", domain.MaxReviewReason+1) + `"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("long reason status %d", rec.Code)
	}
	if rec := post(`{"action":"reject","reason":"token ghp_` + strings.Repeat("A", 36) + `"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("secret reason status %d", rec.Code)
	}
	// The merge commit comes from the forge: a request that names one is
	// refused, and so is anything after the JSON value.
	for _, body := range []string{`{"action":"merged","merge_sha":"abc"}`, `{"action":"merged"} {}`} {
		if rec := post(body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", body, rec.Code)
		}
	}
	if len(got) != 1 {
		t.Fatalf("a refused reason reached the signaler: %d", len(got))
	}
	fail = domain.ErrNoReview
	if rec := post(`{"action":"reject"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("no review status %d", rec.Code)
	}
	fail = domain.ErrReviewClosed
	if rec := post(`{"action":"reject"}`); rec.Code != http.StatusConflict {
		t.Fatalf("merged status %d", rec.Code)
	}
}
