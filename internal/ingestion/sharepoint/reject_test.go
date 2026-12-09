package sharepoint_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
)

// fixture serves the token, an item lookup per item id, a download per item
// and a site-page list of pageCount pages with no next link.
func fixture(t *testing.T, maxBytes, pageCount int, download func(item string) []byte, deltaPage string) *sharepoint.Connector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/oauth2/v2.0/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"expires_in": 3600, "access_token": "graph-token"})
		case strings.HasPrefix(r.URL.Path, "/download/"):
			_, _ = w.Write(download(strings.TrimPrefix(r.URL.Path, "/download/")))
		case strings.HasSuffix(r.URL.Path, "/drives"):
			_, _ = w.Write([]byte(`{"value":[{"id":"drive-docs","driveType":"documentLibrary"}]}`))
		case strings.Contains(r.URL.Path, "/root/delta"):
			_, _ = w.Write([]byte(deltaPage))
		case strings.HasSuffix(r.URL.Path, "/pages"):
			var refs []string
			for i := range pageCount {
				refs = append(refs, fmt.Sprintf(`{"id":"page-%03d","eTag":"e%d"}`, i, i))
			}
			_, _ = w.Write([]byte(`{"value":[` + strings.Join(refs, ",") + `]}`))
		case strings.Contains(r.URL.Path, "/items/"):
			item := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			dl := `,"@microsoft.graph.downloadUrl":"http://` + r.Host + `/download/` + item + `"`
			if item == "item-nourl" {
				dl = ""
			}
			_, _ = w.Write([]byte(`{"id":"` + item + `","name":"` + item + `.pdf","eTag":"v1","file":{"mimeType":"application/pdf"}` + dl + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	conn, err := sharepoint.NewConnector(sharepoint.ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "s", TenantID: "t", ClientID: "c", SiteID: "site-1",
		Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, AllowLoopback: true, MaxBytes: maxBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// One oversized file, or one with no download URL, is a per-object content
// rejection. It used to be ErrUnavailable, which aborted the page and kept
// the checkpoint on that file for every later run.
func TestOversizedOrUndownloadableItemIsRejectedNotUnavailable(t *testing.T) {
	conn := fixture(t, 1024, 0, func(item string) []byte {
		return []byte("%PDF-1.4\nBT (" + strings.Repeat("a", 4096) + ") Tj ET\n")
	}, `{"value":[]}`)
	for _, item := range []string{"item-big", "item-nourl"} {
		_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{SourceID: "sp", Location: "sharepoint://drives/drive-docs/items/" + item, Version: "v1"})
		if !errors.Is(err, ingestion.ErrContentRejected) || errors.Is(err, ingestion.ErrUnavailable) {
			t.Fatalf("%s: %v", item, err)
		}
	}
}

// A listing is read under its own cap, not the per-document one, so a delta
// page larger than max_bytes still lists.
func TestListingIsNotBoundByDocumentCap(t *testing.T) {
	var items []string
	for i := range 40 {
		items = append(items, fmt.Sprintf(`{"id":"item-%d","name":"n%d.png","eTag":"e","file":{"mimeType":"image/png"},"padding":"%s"}`, i, i, strings.Repeat("x", 100)))
	}
	conn := fixture(t, 1024, 0, nil, `{"value":[`+strings.Join(items, ",")+`],"@odata.deltaLink":"https://unused.invalid/x"}`)
	_, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 50)
	// The delta link host is refused, which proves the page itself was read.
	if !errors.Is(err, ingestion.ErrNotAllowlisted) {
		t.Fatalf("listing: %v", err)
	}
}

// A site-page response longer than the page limit is resumed at an offset.
// The pages past limit used to be dropped, and a full scan then inferred
// them deleted.
func TestSitePagesPastLimitAreNotDropped(t *testing.T) {
	const total = 120
	conn := fixture(t, 0, total, nil, `{"value":[]}`)
	cursor, _ := json.Marshal(map[string]any{"phase": "pages", "full": true})
	cur := ingestion.Cursor(cursor)
	seen := map[string]bool{}
	for range 10 {
		page, err := conn.Discover(t.Context(), ingestion.Scope{}, cur, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Changes) > 50 {
			t.Fatalf("page over limit: %d", len(page.Changes))
		}
		for _, ch := range page.Changes {
			if seen[ch.Location] {
				t.Fatalf("listed twice: %s", ch.Location)
			}
			seen[ch.Location] = true
		}
		if !page.More {
			if !page.ListsAll {
				t.Fatal("full scan did not end with ListsAll")
			}
			break
		}
		cur = page.Next
	}
	if len(seen) != total {
		t.Fatalf("listed %d of %d pages", len(seen), total)
	}
}

// A 404 on the site-page listing is not a listing. A full scan that ends on
// it must not claim it listed everything, or every known page would be
// inferred deleted.
func TestSitePagesNotFoundDoesNotListAll(t *testing.T) {
	f := &graphFixture{handler: func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/pages") {
			return http.StatusNotFound, `{}`
		}
		t.Errorf("unexpected %s", r.URL.Path)
		return http.StatusNotFound, `{}`
	}}
	conn := newFixtureConnector(t, f.serve(t), "site-1", nil)
	cursor, _ := json.Marshal(map[string]any{"phase": "pages", "full": true})
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, ingestion.Cursor(cursor), 50)
	if err != nil {
		t.Fatal(err)
	}
	if page.More || page.ListsAll || len(page.Changes) != 0 {
		t.Fatalf("page = %+v, want no more and not ListsAll", page)
	}
}
