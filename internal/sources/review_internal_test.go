package sources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

func TestDecodeWebhookRefusesTrailingData(t *testing.T) {
	for _, body := range []string{`{"kind":"upsert"}}`, `{"kind":"upsert"}]`, `{"kind":"upsert"} {}`, `{"kind":"upsert"} x`} {
		if _, err := decodeWebhook([]byte(body)); !errors.Is(err, ErrWebhookInvalid) {
			t.Errorf("decodeWebhook(%q) = %v, want ErrWebhookInvalid", body, err)
		}
	}
	if ev, err := decodeWebhook([]byte(" {\"kind\":\"delete\",\"locations\":[\"a\"]}\n")); err != nil || ev.Kind != "delete" {
		t.Fatalf("one object with whitespace: %+v %v", ev, err)
	}
}

func TestFailureCodeSeparatesStoreFromProvider(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", errStore, errors.New("pg down")), codeInternal},
		{fmt.Errorf("%w: %w", errStore, context.Canceled), codeCanceled},
		{fmt.Errorf("%w: x", ingestion.ErrUnavailable), codeProviderUnavailable},
		{ErrCheckpointMoved, codeCheckpointMoved},
		{errors.New("unclassified"), codeProviderUnavailable},
	}
	for _, tc := range cases {
		if got := failureCode(tc.err); got != tc.want {
			t.Errorf("failureCode(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

// An unknown provider fails closed: its objects are always refetched, never
// retagged from static configuration.
func TestProviderTraits(t *testing.T) {
	if tr := traitsOf("custom"); !tr.perObjectACL || tr.staticTags || tr.withdrawOnDelete {
		t.Fatalf("unknown provider traits: %+v", tr)
	}
	if tr := traitsOf(""); tr.perObjectACL || !tr.staticTags || tr.withdrawOnDelete {
		t.Fatalf("default (github) traits: %+v", tr)
	}
	if !traitsOf(ProviderSharePoint).perObjectACL || traitsOf(ProviderSharePoint).staticTags {
		t.Fatal("sharepoint must map per-object ACLs and never be retagged")
	}
	for _, p := range []string{ProviderNotion, ProviderSlack, ProviderSharePoint} {
		if !WithdrawsOnDelete(p) {
			t.Errorf("%s does not withdraw on delete", p)
		}
	}
	if WithdrawsOnDelete(ProviderGitHub) {
		t.Error("github withdraws on delete")
	}
	if got := probeLocation(config.Source{Provider: "slack", Channel: "C1"}); got != "slack://C1/0.0" {
		t.Errorf("slack probe = %q", got)
	}
	if got := probeLocation(config.Source{Provider: "notion", Paths: []string{"p1"}}); got != "notion://p1" {
		t.Errorf("notion probe = %q", got)
	}
	if got := probeLocation(config.Source{Provider: "notion"}); got != "" {
		t.Errorf("notion probe without paths = %q", got)
	}
	if got := probeLocation(config.Source{}); got != "" {
		t.Errorf("github probe = %q", got)
	}
}

func TestFactoryOptionsFormatWithoutToken(t *testing.T) {
	opts := FactoryOptions{Token: "xoxb-secret"}
	for _, got := range []string{fmt.Sprintf("%v", opts), fmt.Sprintf("%+v", opts), fmt.Sprintf("%#v", opts)} {
		if strings.Contains(got, "secret") {
			t.Fatalf("token printed: %s", got)
		}
	}
}

func TestResolveReturnsLookupError(t *testing.T) {
	conns := []Connection{{SourceID: "wiki", Provider: ProviderNotion, Mode: "tracked"}}
	boom := errors.New("lookup failed")
	_, ok, err := Resolve("notion://child", conns, func(string, string) (bool, error) { return false, boom })
	if ok || !errors.Is(err, boom) {
		t.Fatalf("Resolve = %v %v, want the lookup error", ok, err)
	}
	ref, ok, err := Resolve("notion://child", conns, func(string, string) (bool, error) { return true, nil })
	if !ok || err != nil || ref.SourceID != "wiki" {
		t.Fatalf("Resolve known = %+v %v %v", ref, ok, err)
	}
}

// A GitHub allow path covers its own directory, never a sibling that shares
// the prefix text.
func TestGitHubAllowPathsMatchOnSegmentBoundary(t *testing.T) {
	conns := []Connection{{SourceID: "repo", Provider: ProviderGitHub, Scope: Scope{Owner: "acme", Repo: "docs", AllowPaths: []string{"docs"}}}}
	if _, ok, err := Resolve("github://acme/docs/docs/a.md", conns, nil); !ok || err != nil {
		t.Fatalf("in scope: %v %v", ok, err)
	}
	if _, ok, err := Resolve("github://acme/docs/docs-internal/a.md", conns, nil); ok || err != nil {
		t.Fatalf("sibling resolved: %v %v", ok, err)
	}
	scope := Scope{AllowPaths: []string{"docs"}}
	if !locationInScope(scope, "github://acme/docs/docs/a.md") {
		t.Fatal("webhook location in scope refused")
	}
	if locationInScope(scope, "github://acme/docs/docs-internal/a.md") {
		t.Fatal("webhook sibling location accepted")
	}
}

// SharePoint pages of the configured site and items of configured drives
// resolve from scope. Pages of a host+path site and items of discovered
// drives resolve only when the source stored them. Foreign or malformed
// locations never resolve.
func TestResolveSharePointLocations(t *testing.T) {
	byID := []Connection{{SourceID: "sp", Provider: ProviderSharePoint, Scope: Scope{Roots: []string{"site-1", "drive-a"}}}}
	byPath := []Connection{{SourceID: "sp", Provider: ProviderSharePoint, Scope: Scope{Roots: []string{"contoso.sharepoint.com/sites/eng"}}}}
	stored := map[string]bool{"sharepoint://drives/drive-z/items/9": true, "sharepoint://sites/graph-site/pages/p1": true}
	known := func(sourceID, location string) (bool, error) { return sourceID == "sp" && stored[location], nil }
	cases := []struct {
		conns    []Connection
		location string
		want     bool
	}{
		{byID, "sharepoint://sites/site-1/pages/p1", true},
		{byID, "sharepoint://drives/drive-a/items/1", true},
		{byID, "sharepoint://drives/drive-z/items/9", true},
		{byID, "sharepoint://drives/drive-b/items/1", false},
		{byID, "sharepoint://sites/site-2/pages/p1", false},
		{byID, "sharepoint://sites/other/pages/site-1", false},
		{byID, "sharepoint://drives/site-1/items/1", false},
		{byID, "sharepoint://sites/site-1/pages/p1/extra", false},
		{byID, "sharepoint://sites/site-1", false},
		{byPath, "sharepoint://sites/graph-site/pages/p1", true},
		{byPath, "sharepoint://drives/drive-z/items/9", true},
		{byPath, "sharepoint://sites/graph-site/pages/p2", false},
		{byPath, "sharepoint://drives/drive-z/items/10", false},
	}
	for _, tc := range cases {
		ref, ok, err := Resolve(tc.location, tc.conns, known)
		if err != nil || ok != tc.want || (ok && ref.SourceID != "sp") {
			t.Errorf("Resolve(%q) = %+v %v %v, want %v", tc.location, ref, ok, err, tc.want)
		}
	}
	boom := errors.New("lookup failed")
	if _, ok, err := Resolve("sharepoint://drives/drive-z/items/9", byID, func(string, string) (bool, error) { return false, boom }); ok || !errors.Is(err, boom) {
		t.Fatalf("lookup error: %v %v", ok, err)
	}
}
