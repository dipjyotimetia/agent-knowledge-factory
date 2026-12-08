package github_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
)

// A 403 with a rate-limit signal is a limit, not a denial. Only a bare 403
// is mapped to not-found, which the connector treats as a refused repository.
func TestForbiddenRateLimitSignals(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		body    string
		limited bool
	}{
		{"retry-after", map[string]string{"Retry-After": "0"}, `{"message":"forbidden"}`, true},
		{"secondary message", nil, `{"message":"You have exceeded a secondary rate limit."}`, true},
		{"remaining zero", map[string]string{"X-RateLimit-Remaining": "0"}, `{}`, true},
		{"plain denial", map[string]string{"X-RateLimit-Remaining": "40"}, `{"message":"Resource not accessible"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			_, err := newAdapter(t, srv.URL).Fetch(context.Background(), "contracts/avro/README.md", pin, "")
			if got := errors.Is(err, github.ErrRateLimited); got != tc.limited {
				t.Fatalf("rate limited = %v, want %v (err %v)", got, tc.limited, err)
			}
		})
	}
}

// A rate-limited 403 on the permission check is transient, never a denial:
// two denials in a row revoke the source and purge its evidence.
func TestPermissionsRateLimitIsNotDenial(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		denied  bool
	}{
		{"retry-after", map[string]string{"Retry-After": "0"}, false},
		{"remaining zero", map[string]string{"X-RateLimit-Remaining": "0"}, false},
		{"plain denial", map[string]string{"X-RateLimit-Remaining": "40"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"forbidden"}`))
			}))
			t.Cleanup(srv.Close)
			conn := github.NewConnector(github.ConnectorConfig{
				SourceID: "gh", Owner: "o", Repo: "r", TrackedRef: "main", BaseURL: srv.URL,
				Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, PathPrefixes: []string{"docs/"},
				MaxBytes: 1 << 20, MaxEntries: 5000, AllowLoopback: true, HTTP: srv.Client(),
			})
			state, err := conn.Permissions(context.Background(), ingestion.SourceRef{})
			if tc.denied {
				if err != nil || state.Status != ingestion.PermissionDenied {
					t.Fatalf("plain 403: %+v %v", state, err)
				}
				return
			}
			if !errors.Is(err, ingestion.ErrRateLimited) || state.Status == ingestion.PermissionDenied {
				t.Fatalf("rate limit read as %+v %v", state, err)
			}
		})
	}
}
