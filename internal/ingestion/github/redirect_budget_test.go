package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

func loopbackAdapter(t *testing.T, base string) (*Adapter, *int) {
	t.Helper()
	host := strings.TrimPrefix(base, "http://")
	a := newAdapter(Allowlist{Hosts: []string{host}, Owner: "o", Repo: "r"}, "")
	a.BaseURL = base
	a.HTTP = safeClient([]string{host}, true, redirectBudget{a})
	reserved := 0
	a.Reserve = func(context.Context) error {
		reserved++
		if reserved > 2 {
			return ingestion.ErrBudgetExhausted
		}
		return nil
	}
	return a, &reserved
}

// Every redirect hop reserves a unit of the request budget, including a
// Reserve set after the client was built, and a spent budget stops the hop.
func TestRedirectHopsReserveBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("hop") {
		case "":
			http.Redirect(w, r, "/repos/o/r?hop=1", http.StatusFound)
		case "1":
			http.Redirect(w, r, "/repos/o/r?hop=2", http.StatusFound)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	a, reserved := loopbackAdapter(t, srv.URL)
	a.MaxRetries = 0
	u, _ := url.Parse(srv.URL + "/repos/o/r")
	_, _, _, err := a.get(t.Context(), u, "", 1<<20)
	if !errors.Is(err, ingestion.ErrBudgetExhausted) {
		t.Fatalf("third reservation (second hop) should exhaust the budget: %v", err)
	}
	if *reserved != 3 {
		t.Fatalf("reservations = %d, want the request and both hops", *reserved)
	}
}

// A transport failure leaves the adapter as a fixed reason, never the URL.
func TestTransportErrorCarriesNoURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	a, _ := loopbackAdapter(t, base)
	a.MaxRetries = 0
	u, _ := url.Parse(base + "/repos/o/r/contents/docs/secret-plan.md?ref=main")
	_, _, _, err := a.get(t.Context(), u, "", 1<<20)
	if _, ok := errors.AsType[*safehttp.TransportError](err); !ok {
		t.Fatalf("error = %T %v, want a TransportError", err, err)
	}
	for _, leak := range []string{"secret-plan", "/repos/", "ref=main", strings.TrimPrefix(base, "http://")} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error %q leaks %q", err, leak)
		}
	}
}
