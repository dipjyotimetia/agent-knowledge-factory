package safehttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

type countingBudget struct{ n int }

func (b *countingBudget) Reserve(context.Context) error { b.n++; return nil }

// Each redirect hop of HTTPClient reserves the budget, as the package doc says.
func TestHTTPClientRedirectHopReservesBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	budget := &countingBudget{}
	client := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true, MaxRedirects: 2, Budget: budget}).HTTPClient()
	resp, err := client.Get(srv.URL + "/start")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if budget.n != 1 {
		t.Fatalf("redirect hop reservations = %d, want 1", budget.n)
	}
}
