package sharepoint_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
)

// graphFixture serves a token endpoint and answers every Graph request with
// the status and body handler returns.
type graphFixture struct {
	mu      sync.Mutex
	tokens  int
	handler func(r *http.Request) (int, string)
	token   func() (int, string)
}

func (f *graphFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/oauth2/v2.0/token" {
			f.tokens++
			if f.token != nil {
				status, body := f.token()
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"expires_in": 3600, "access_token": fmt.Sprintf("graph-token-%d", f.tokens)})
			return
		}
		status, body := f.handler(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newFixtureConnector(t *testing.T, srv *httptest.Server, siteID string, drives []string) *sharepoint.Connector {
	t.Helper()
	cfg := sharepoint.ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "client-secret", TenantID: "tenant", ClientID: "client",
		SiteID: siteID, Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, AllowLoopback: true, DriveIDs: drives,
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	if siteID == "" {
		cfg.SiteHost, cfg.SitePath = "contoso.sharepoint.com", "/sites/policies"
	}
	c, err := sharepoint.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A failed site or item probe follows ingestion.ClassifyPermission: a
// transient or credential failure is an error, never a recorded state, and
// no Graph answer is a confirmed denial.
func TestPermissionsClassifiesProbeFailures(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantErr  error
		wantStat ingestion.PermissionStatus
	}{
		{"rate limited", http.StatusTooManyRequests, ingestion.ErrRateLimited, ""},
		{"unauthorized", http.StatusUnauthorized, ingestion.ErrUnauthorized, ""},
		{"forbidden", http.StatusForbidden, ingestion.ErrUnauthorized, ""},
		{"not found", http.StatusNotFound, nil, ingestion.PermissionUnknown},
		{"server error", http.StatusInternalServerError, nil, ingestion.PermissionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &graphFixture{handler: func(*http.Request) (int, string) { return tc.status, `{}` }}
			c := newFixtureConnector(t, f.serve(t), "", nil)
			state, err := c.Permissions(t.Context(), ingestion.SourceRef{SourceID: "sp"})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || state.Status != tc.wantStat {
				t.Fatalf("state %+v err %v, want %s", state, err, tc.wantStat)
			}
		})
	}
	t.Run("item probe rate limited", func(t *testing.T) {
		f := &graphFixture{handler: func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/drives") {
				return http.StatusOK, `{"value":[{"id":"drive-docs","driveType":"documentLibrary"}]}`
			}
			return http.StatusTooManyRequests, `{}`
		}}
		c := newFixtureConnector(t, f.serve(t), "site-1", nil)
		_, err := c.Permissions(t.Context(), ingestion.SourceRef{SourceID: "sp", Location: "sharepoint://drives/drive-docs/items/item-1"})
		if !errors.Is(err, ingestion.ErrRateLimited) {
			t.Fatalf("err = %v, want rate limited", err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		f := &graphFixture{handler: func(*http.Request) (int, string) { return http.StatusOK, `{}` }}
		c := newFixtureConnector(t, f.serve(t), "", nil)
		ctx, cancel := contextCancelled(t)
		defer cancel()
		if _, err := c.Permissions(ctx, ingestion.SourceRef{SourceID: "sp"}); err == nil {
			t.Fatal("a cancelled probe returned a state")
		}
	})
}

// The drive allowlist does not depend on whether Discover ran first: a
// fresh connector lists the site's drives before it trusts a drive id.
func TestFetchOnFreshConnectorChecksDriveAgainstSite(t *testing.T) {
	var itemReads int
	f := &graphFixture{handler: func(r *http.Request) (int, string) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/drives"):
			return http.StatusOK, `{"value":[{"id":"drive-docs","driveType":"documentLibrary"}]}`
		case strings.Contains(r.URL.Path, "/items/"):
			itemReads++
			return http.StatusNotFound, `{}`
		}
		return http.StatusNotFound, `{}`
	}}
	c := newFixtureConnector(t, f.serve(t), "site-1", nil)
	_, err := c.Fetch(t.Context(), ingestion.ImmutableSourceRef{SourceID: "sp", Location: "sharepoint://drives/other-drive/items/item-1", Version: "v1"})
	if !errors.Is(err, ingestion.ErrNotAllowlisted) {
		t.Fatalf("drive outside the site: %v", err)
	}
	if itemReads != 0 {
		t.Fatalf("item read %d times for a drive outside the site", itemReads)
	}
	if _, err := c.Metadata(t.Context(), ingestion.SourceRef{SourceID: "sp", Location: "sharepoint://x"}); !errors.Is(err, ingestion.ErrNotAllowlisted) {
		t.Fatalf("a location of no known shape: %v", err)
	}
	md, err := c.Metadata(t.Context(), ingestion.SourceRef{SourceID: "sp", Location: "sharepoint://drives/drive-docs/items/item-1"})
	if err != nil || md.Kind != "file" {
		t.Fatalf("drive in the site: %+v %v", md, err)
	}
}

// A 400 from the login host is a refused credential or tenant, not an
// outage.
func TestTokenBadRequestIsUnauthorized(t *testing.T) {
	f := &graphFixture{
		handler: func(*http.Request) (int, string) { return http.StatusOK, `{}` },
		token:   func() (int, string) { return http.StatusBadRequest, `{"error":"invalid_client"}` },
	}
	c := newFixtureConnector(t, f.serve(t), "site-1", nil)
	_, err := c.Discover(t.Context(), ingestion.Scope{}, "", 10)
	if !errors.Is(err, ingestion.ErrUnauthorized) {
		t.Fatalf("err = %v, want unauthorized", err)
	}
}

// A 401 from Graph drops the cached token, so the next call fetches a new
// one instead of failing until the old one expires.
func TestGraph401DropsCachedToken(t *testing.T) {
	calls := 0
	f := &graphFixture{handler: func(r *http.Request) (int, string) {
		calls++
		if calls == 1 {
			return http.StatusUnauthorized, `{}`
		}
		return http.StatusOK, `{"value":[]}`
	}}
	srv := f.serve(t)
	c := newFixtureConnector(t, srv, "site-1", nil)
	if _, err := c.Discover(t.Context(), ingestion.Scope{}, "", 10); !errors.Is(err, ingestion.ErrUnauthorized) {
		t.Fatalf("first call: %v", err)
	}
	_, _ = c.Discover(t.Context(), ingestion.Scope{}, "", 10)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokens != 2 {
		t.Fatalf("token requests = %d, want 2", f.tokens)
	}
}

func TestConnectorConfigFormatsWithoutToken(t *testing.T) {
	cfg := sharepoint.ConnectorConfig{SourceID: "sp", Token: "-----BEGIN PRIVATE KEY----- secret"}
	for _, got := range []string{fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg), fmt.Sprint(&cfg)} {
		if strings.Contains(got, "secret") {
			t.Fatalf("token printed: %s", got)
		}
	}
}

func contextCancelled(t *testing.T) (ctx context.Context, cancel context.CancelFunc) {
	ctx, cancel = context.WithCancel(t.Context())
	cancel()
	return ctx, cancel
}

// A configured site id needs no lookup to list content, but the permission
// check still asks Graph for the site: a token alone proves nothing, and a
// failed site read follows the same classification as a host+path lookup.
func TestPermissionsWithConfiguredSiteProbesGraph(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantErr  error
		wantStat ingestion.PermissionStatus
	}{
		{"granted", http.StatusOK, nil, ingestion.PermissionGranted},
		{"forbidden", http.StatusForbidden, ingestion.ErrUnauthorized, ""},
		{"not found", http.StatusNotFound, nil, ingestion.PermissionUnknown},
		{"server error", http.StatusInternalServerError, nil, ingestion.PermissionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var siteReads int
			f := &graphFixture{handler: func(r *http.Request) (int, string) {
				if r.URL.Path == "/v1.0/sites/site-1" {
					siteReads++
					return tc.status, `{"id":"site-1"}`
				}
				t.Errorf("unexpected %s", r.URL.Path)
				return http.StatusNotFound, `{}`
			}}
			c := newFixtureConnector(t, f.serve(t), "site-1", nil)
			state, err := c.Permissions(t.Context(), ingestion.SourceRef{SourceID: "sp"})
			if siteReads != 1 {
				t.Fatalf("site reads = %d, want 1", siteReads)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || state.Status != tc.wantStat {
				t.Fatalf("state %+v err %v, want %s", state, err, tc.wantStat)
			}
		})
	}
}
