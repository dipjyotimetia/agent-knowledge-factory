package sharepoint

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

const (
	userA = "aaaaaaaa-1111-2222-3333-444444444444"
	userB = "bbbbbbbb-1111-2222-3333-444444444444"
)

// aclFixture serves one drive whose delta feed lists the item only on a
// listing without a token, the way Graph omits an item whose only change is
// its permissions. users is the item's current grant list, served across two
// permission pages. Drives are served across two pages too.
type aclFixture struct {
	mu    sync.Mutex
	users []string
	full  int // delta requests without a token
}

func (f *aclFixture) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		base := "http://" + r.Host + "/v1.0"
		switch {
		case r.URL.Path == "/oauth2/v2.0/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": "graph-token"})
		case strings.HasSuffix(r.URL.Path, "/drives") && r.URL.Query().Get("page") == "":
			_, _ = w.Write([]byte(`{"value":[{"id":"drive-other","driveType":"documentLibrary"}],"@odata.nextLink":"` + base + `/sites/site-1/drives?page=2"}`))
		case strings.HasSuffix(r.URL.Path, "/drives"):
			_, _ = w.Write([]byte(`{"value":[{"id":"drive-docs","driveType":"documentLibrary"}]}`))
		case strings.Contains(r.URL.Path, "/drive-other/root/delta"):
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + base + `/drives/drive-other/root/delta?token=t"}`))
		case strings.Contains(r.URL.Path, "/root/delta"):
			items := `[]`
			if r.URL.Query().Get("token") == "" {
				f.full++
				items = `[{"id":"item-a","name":"a.docx","eTag":"e1","file":{"mimeType":"application/pdf"}}]`
			}
			_, _ = w.Write([]byte(`{"value":` + items + `,"@odata.deltaLink":"` + base + `/drives/drive-docs/root/delta?token=t"}`))
		case strings.HasSuffix(r.URL.Path, "/permissions") && r.URL.Query().Get("page") == "":
			_, _ = w.Write([]byte(`{"value":[{"id":"p0","grantedToV2":{"siteGroup":{"id":"5","displayName":"Members"}}}],"@odata.nextLink":"` + base + r.URL.Path[len("/v1.0"):] + `?page=2"}`))
		case strings.HasSuffix(r.URL.Path, "/permissions"):
			var perms []string
			for _, u := range f.users {
				perms = append(perms, `{"id":"p-`+u[:4]+`","grantedToV2":{"user":{"id":"`+u+`"}}}`)
			}
			_, _ = w.Write([]byte(`{"value":[` + strings.Join(perms, ",") + `]}`))
		case strings.HasSuffix(r.URL.Path, "/pages"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasPrefix(r.URL.Path, "/v1.0/sites/") && strings.Count(r.URL.Path, "/") == 3:
			_, _ = w.Write([]byte(`{"id":"site"}`))
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// scan walks one complete scan from cursor and returns the changes and the
// next scan's cursor.
func scan(t *testing.T, conn *Connector, cursor ingestion.Cursor) ([]ingestion.Change, ingestion.Cursor, bool) {
	t.Helper()
	var out []ingestion.Change
	listsAll := false
	for range 20 {
		page, err := conn.Discover(t.Context(), ingestion.Scope{}, cursor, 50)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page.Changes...)
		cursor = page.Next
		listsAll = listsAll || page.ListsAll
		if !page.More {
			return out, cursor, listsAll
		}
	}
	t.Fatal("scan did not finish")
	return nil, "", false
}

// A permission-only narrowing is invisible to a delta scan. The bounded full
// scan re-reads the item's permissions, so its content id moves and its tags
// narrow. Drives and permissions past the first Graph page are read.
func TestFullScanRefreshesNarrowedACL(t *testing.T) {
	fx := &aclFixture{users: []string{userA, userB}}
	srv := fx.server(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	conn, err := NewConnector(ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "s", TenantID: "t", ClientID: "c",
		SiteID: "contoso.sharepoint.com,11111111-aaaa-bbbb-cccc-000000000000,22222222-aaaa-bbbb-cccc-000000000000",
		Hosts:  []string{strings.TrimPrefix(srv.URL, "http://")}, AllowLoopback: true,
		FullScanEvery: 6 * time.Hour, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, cursor, listsAll := scan(t, conn, "")
	if len(first) != 1 || !listsAll {
		t.Fatalf("first scan: %+v listsAll=%v", first, listsAll)
	}
	state, err := conn.Permissions(t.Context(), ingestion.SourceRef{Location: first[0].Location})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"spgroup:22222222-aaaa-bbbb-cccc-000000000000:5", "user:" + userA, "user:" + userB}
	if got := slices.Sorted(slices.Values(state.AuthzTags)); !slices.Equal(got, want) {
		t.Fatalf("tags across permission pages = %v, want %v", got, want)
	}

	fx.mu.Lock()
	fx.users = []string{userA}
	fx.mu.Unlock()

	now = now.Add(time.Hour)
	delta, cursor, listsAll := scan(t, conn, cursor)
	if len(delta) != 0 || listsAll {
		t.Fatalf("delta scan before the full-scan interval: %+v listsAll=%v", delta, listsAll)
	}

	now = now.Add(6 * time.Hour)
	refreshed, _, listsAll := scan(t, conn, cursor)
	if len(refreshed) != 1 || !listsAll {
		t.Fatalf("forced full scan: %+v listsAll=%v", refreshed, listsAll)
	}
	if refreshed[0].Version != first[0].Version || refreshed[0].ContentID == first[0].ContentID {
		t.Fatalf("narrowed ACL did not move the content id: %q -> %q", first[0].ContentID, refreshed[0].ContentID)
	}
	fx.mu.Lock()
	fulls := fx.full
	fx.mu.Unlock()
	if fulls != 2 {
		t.Fatalf("full listings = %d, want 2", fulls)
	}
}

func TestPermissionTagsUnmappableGrantsFailClosed(t *testing.T) {
	site := "contoso.sharepoint.com,11111111-aaaa-bbbb-cccc-000000000000,22222222-aaaa-bbbb-cccc-000000000000"
	decode := func(raw string) []permission {
		var perms []permission
		if err := json.Unmarshal([]byte(raw), &perms); err != nil {
			t.Fatal(err)
		}
		return perms
	}
	cases := []struct {
		name, raw string
		want      []string
	}{
		{"site group", `[{"grantedToV2":{"siteGroup":{"id":"3"}}}]`, []string{"spgroup:22222222-aaaa-bbbb-cccc-000000000000:3"}},
		{"site user only", `[{"grantedToV2":{"siteUser":{"id":"12","loginName":"i:0#.f|membership|a@b"}}}]`, []string{akfsource.TagACLUnknown}},
		{"site user with entra id", `[{"grantedToV2":{"user":{"id":"` + userA + `"},"siteUser":{"id":"12"}}}]`, []string{"user:" + userA}},
		{"organization link", `[{"link":{"scope":"organization","type":"view"}}]`, []string{akfsource.TagACLUnknown}},
		{"specific people link", `[{"link":{"scope":"users"},"grantedToIdentitiesV2":[{"user":{"id":"` + userB + `"}}]}]`, []string{"user:" + userB}},
		{"application", `[{"grantedToV2":{"application":{"id":"app"}}},{"grantedToV2":{"group":{"id":"` + userA + `"}}}]`, []string{"group:" + userA, akfsource.TagACLUnknown}},
		{"bad id", `[{"grantedToV2":{"user":{"id":"x"}}}]`, []string{akfsource.TagACLUnknown}},
		{"none", `[]`, []string{}},
	}
	for _, tc := range cases {
		got := permissionTags(site, decode(tc.raw))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := permissionTags("bad site,id with space", decode(`[{"grantedToV2":{"siteGroup":{"id":"3"}}}]`)); !slices.Equal(got, []string{akfsource.TagACLUnknown}) {
		t.Errorf("unusable site id: %v", got)
	}
}

// A permission list longer than the page bound fails rather than yielding a
// truncated tag set.
func TestPermissionPagesBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth2/v2.0/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "graph-token", "expires_in": 3600})
			return
		}
		_, _ = w.Write([]byte(`{"value":[],"@odata.nextLink":"http://` + r.Host + r.URL.Path + `"}`))
	}))
	t.Cleanup(srv.Close)
	conn, err := NewConnector(ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "s", TenantID: "t", ClientID: "c", SiteID: "site-1",
		Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.authorize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.itemTags(t.Context(), "drive", "item"); !errors.Is(err, ingestion.ErrUnavailable) {
		t.Fatalf("endless permission pages: %v", err)
	}
}
