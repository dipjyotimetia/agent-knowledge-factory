package workflows_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// pinnedFixture is a registered provider with a pinned fetch. Nothing in the
// workflows package names it.
type pinnedFixture struct {
	akfsource.Connector
	cfg     akfsource.HostConfig
	fetched *atomic.Int32
}

func (p pinnedFixture) PinnedRequests() int { return len(p.cfg.Paths) }

func (p pinnedFixture) FetchPinned(ctx context.Context) ([]akfsource.Pinned, error) {
	var out []akfsource.Pinned
	for _, path := range p.cfg.Paths {
		if err := p.cfg.Budget.Reserve(ctx); err != nil {
			return nil, err
		}
		p.fetched.Add(1)
		out = append(out, akfsource.Pinned{ID: p.cfg.SourceID + "/" + path, Location: "fixture://" + path, Version: "v1",
			Digest: "sha256:" + strings.Repeat("ab", 32), Classification: p.cfg.Classification, Content: []byte("body of " + path)})
	}
	return out, nil
}

// A provider is read for pinned evidence through the source registry alone:
// registering it is enough, and its plan counts against the fetch budget
// before any fetch.
func TestPinnedEvidenceUsesTheSourceRegistry(t *testing.T) {
	var fetched atomic.Int32
	if err := akfsource.Register("pinned-fixture", func(cfg akfsource.HostConfig) (akfsource.Connector, error) {
		return pinnedFixture{cfg: cfg, fetched: &fetched}, nil
	}); err != nil {
		t.Fatal(err)
	}
	src := config.Source{ID: "fx", Provider: "pinned-fixture", Paths: []string{"a", "b"}, Classification: map[string]string{"": "contract"}}
	over := config.Config{Sources: []config.Source{src}, Curation: config.Curation{MaxSourceFetches: 1}}
	if _, err := workflows.EvidenceFromConfig(t.Context(), over, nil); err == nil || !strings.Contains(err.Error(), "fetch budget") {
		t.Fatalf("over-budget plan: %v", err)
	}
	if fetched.Load() != 0 {
		t.Fatal("a fetch ran before the budget check")
	}
	got, err := workflows.EvidenceFromConfig(t.Context(), config.Config{Sources: []config.Source{src}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].SourceID != "fx" || got[0].ID != "fx/a" || got[1].Location != "fixture://b" ||
		got[0].Revision != "v1" || got[0].Classification != "contract" || got[1].Content != "body of b" {
		t.Fatalf("evidence = %+v", got)
	}
}

// SharePoint is tracked only: a pinned SharePoint source fails with the typed
// reason, before its credential is used for any request.
func TestPinnedSharePointFailsWithATypedReason(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()
	cfg := config.Config{Dev: true, Sources: []config.Source{{
		ID: "sp", Provider: "sharepoint", BaseURL: srv.URL + "/v1.0", TenantID: "tenant", ClientID: "client", SiteID: "site",
		CredentialRef: "env:SP_SECRET", Paths: []string{"item-1"},
	}}}
	_, err := workflows.EvidenceFromConfig(t.Context(), cfg, func(string) string { return "client-secret" })
	if !errors.Is(err, akfsource.ErrNoPinnedFetch) {
		t.Fatalf("err = %v, want ErrNoPinnedFetch", err)
	}
	if strings.Contains(err.Error(), "unsupported source provider") || !strings.Contains(err.Error(), "sp") {
		t.Fatalf("err = %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests were made", hits.Load())
	}
}
