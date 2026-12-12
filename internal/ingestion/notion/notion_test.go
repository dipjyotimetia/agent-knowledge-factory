package notion_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/notion"
)

func TestFetchRendersPaginatedNestedBlocks(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.RequestURI())
		mu.Unlock()
		if r.Header.Get("Notion-Version") != "2022-06-28" {
			t.Errorf("Notion-Version %q", r.Header.Get("Notion-Version"))
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization missing bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/pages/page-1":
			_, _ = w.Write([]byte(notionPageFixture))
		case r.URL.Path == "/v1/blocks/page-1/children" && r.URL.Query().Get("start_cursor") == "":
			_, _ = w.Write([]byte(notionChildrenPage1))
		case r.URL.Path == "/v1/blocks/page-1/children" && r.URL.Query().Get("start_cursor") == "cur-2":
			_, _ = w.Write([]byte(notionChildrenPage2))
		case r.URL.Path == "/v1/blocks/toggle-1/children":
			_, _ = w.Write([]byte(notionToggleChildren))
		default:
			t.Errorf("unexpected %s %s", r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := mustHost(srv.URL)
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{host},
		Roots: []string{"page-1"}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		SourceID: "wiki", Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(snap.Content)
	for _, want := range []string{
		"# Movement notes",
		"Query the source.",
		"- Do not copy rows.",
		"1. Pin the version.",
		"- [x] Redact secrets.",
		"> Keep the quote.",
		"```go",
		"package evidence",
		"---",
		"$$e=mc^2$$",
		"Child outline",
		"linked page child-9",
		"handbook https://example.com/handbook",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "from the child page body") {
		t.Fatalf("child page body was inlined:\n%s", body)
	}
	if snap.Version != "2026-11-01T00:00:00.000Z" || snap.Metadata["title"] != "Movement notes" {
		t.Fatalf("snapshot pin = %+v", snap)
	}
	meta, err := conn.Metadata(t.Context(), ingestion.SourceRef{SourceID: "wiki", Location: "notion://page-1"})
	if err != nil || meta.Version != snap.Version || meta.Size != int64(len(body)) || meta.Kind != "page" {
		t.Fatalf("metadata = %+v %v", meta, err)
	}
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	for _, p := range got {
		if strings.Contains(p, "child-9") {
			t.Fatalf("fetched a child page: %s", p)
		}
	}
	pinnedConn, err := notion.NewConnector(notion.ConnectorConfig{SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{host}, Roots: []string{"page-1"}, AllowLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := pinnedConn.FetchPinned(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(pinned) != 1 || pinned[0].ID != "wiki" || pinned[0].Location != "notion://page-1" || pinned[0].Version != "2026-11-01T00:00:00.000Z" ||
		pinned[0].Classification != "secondary" || pinned[0].Digest != ingestion.DigestOf(pinned[0].Content) ||
		!strings.Contains(string(pinned[0].Content), "Do not copy rows.") || strings.Contains(string(pinned[0].Content), "UNTRUSTED SOURCE DATA") {
		t.Fatalf("pinned = %+v", pinned)
	}
	if string(pinned[0].Content) != body {
		t.Fatal("the pinned body differs from the bytes sync stores")
	}
	if _, err := notion.NewConnector(notion.ConnectorConfig{BaseURL: srv.URL, Token: "token", Hosts: []string{"example.invalid"}, Roots: []string{"page-1"}, AllowLoopback: true}); err == nil {
		t.Fatal("expected a host outside the allowlist to fail")
	}
}

func TestFetchVersionMovedDoesNotReadBlocks(t *testing.T) {
	var blocks int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/children") {
			blocks++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(notionPageFixture))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", false)
	_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "notion://page-1", Version: "2026-10-01T00:00:00.000Z",
	})
	if !errors.Is(err, ingestion.ErrVersionMoved) {
		t.Fatalf("err = %v", err)
	}
	if blocks != 0 {
		t.Fatalf("block reads after a moved version = %d", blocks)
	}
}

func TestFetchRateLimitIsRateLimited(t *testing.T) {
	var sleeps []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/children") {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"object":"error","status":429,"code":"rate_limited","message":"slow down"}`))
			return
		}
		_, _ = w.Write([]byte(notionPageFixture))
	}))
	defer srv.Close()
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{mustHost(srv.URL)},
		Roots: []string{"page-1"}, AllowLoopback: true,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z",
	})
	if !errors.Is(err, ingestion.ErrRateLimited) || errors.Is(err, ingestion.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if len(sleeps) == 0 || len(sleeps) > 2 {
		t.Fatalf("backoff count = %d", len(sleeps))
	}
	for _, d := range sleeps {
		if d > 5*time.Second {
			t.Fatalf("backoff %s exceeds the bound", d)
		}
	}
}

func TestFetchRejectsASecretInABlock(t *testing.T) {
	const secret = "api_key: s3cr3tvalue"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/children") {
			_, _ = w.Write([]byte(`{"object":"list","results":[{"object":"block","id":"b1","type":"paragraph","has_children":false,"archived":false,"in_trash":false,"paragraph":{"rich_text":[{"type":"text","plain_text":"` + secret + `"}]}}],"has_more":false,"next_cursor":null,"type":"block","block":{}}`))
			return
		}
		_, _ = w.Write([]byte(notionPageFixture))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", false)
	_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z",
	})
	if !errors.Is(err, ingestion.ErrContentRejected) {
		t.Fatalf("err = %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "s3cr3tvalue") {
		t.Fatal("the secret was copied into the error")
	}
}

func TestFetchRefusesAnUnallowlistedParentBeforeBlocks(t *testing.T) {
	var blocks int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/children") {
			blocks++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"page","id":"stranger","last_edited_time":"2026-11-01T00:00:00.000Z","archived":false,"in_trash":false,"parent":{"type":"page_id","page_id":"someone-else"},"properties":{}}`))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "root-1", true)
	_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "notion://stranger", Version: "2026-11-01T00:00:00.000Z",
	})
	if !errors.Is(err, ingestion.ErrNotAllowlisted) {
		t.Fatalf("err = %v", err)
	}
	if blocks != 0 {
		t.Fatalf("block reads of an unallowlisted page = %d", blocks)
	}
}

func TestArchivedPageIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/children") {
			t.Errorf("blocks requested for an archived page")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"page","id":"page-1","last_edited_time":"2026-11-01T00:00:00.000Z","archived":true,"in_trash":false,"parent":{"type":"workspace","workspace":true},"properties":{}}`))
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", false)
	_, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
		Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z",
	})
	if !errors.Is(err, ingestion.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestDiscoverListsChildPagesAndIgnoresContentBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/pages/page-1":
			_, _ = w.Write([]byte(notionPageFixture))
		case "/v1/blocks/page-1/children":
			_, _ = w.Write([]byte(`{"object":"list","results":[{"object":"block","id":"para-1","type":"paragraph","has_children":false,"paragraph":{"rich_text":[{"plain_text":"not a page"}]}},{"object":"block","id":"child-9","type":"child_page","has_children":true,"archived":false,"in_trash":false,"last_edited_time":"2026-11-02T00:00:00.000Z","child_page":{"title":"Child outline"}}],"has_more":false,"next_cursor":null,"type":"block","block":{}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	conn := testConn(t, srv, "page-1", true)
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var locs []string
	for _, ch := range page.Changes {
		locs = append(locs, ch.Location)
	}
	got := strings.Join(locs, ",")
	if !strings.Contains(got, "notion://page-1") || !strings.Contains(got, "notion://child-9") || strings.Contains(got, "para-1") {
		t.Fatalf("changes = %s", got)
	}
}

func testConn(t *testing.T, srv *httptest.Server, root string, tracked bool) *notion.Connector {
	t.Helper()
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{mustHost(srv.URL)},
		Roots: []string{root}, Tracked: tracked, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func mustHost(raw string) string {
	return strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
}

// Fixtures follow the Notion API 2022-06-28 page and block objects. The page
// object has no top-level plain_text; the body is the block children.
const notionPageFixture = `{
  "object": "page",
  "id": "page-1",
  "created_time": "2026-11-01T00:00:00.000Z",
  "last_edited_time": "2026-11-01T00:00:00.000Z",
  "archived": false,
  "in_trash": false,
  "parent": {"type": "workspace", "workspace": true},
  "properties": {
    "title": {
      "id": "title",
      "type": "title",
      "title": [{
        "type": "text",
        "text": {"content": "Movement notes", "link": null},
        "annotations": {"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false, "color": "default"},
        "plain_text": "Movement notes",
        "href": null
      }]
    }
  }
}`

const notionChildrenPage1 = `{
  "object": "list",
  "results": [
    {
      "object": "block",
      "id": "heading-1",
      "parent": {"type": "page_id", "page_id": "page-1"},
      "has_children": false,
      "archived": false,
      "in_trash": false,
      "type": "heading_1",
      "heading_1": {
        "rich_text": [{
          "type": "text",
          "text": {"content": "Movement notes", "link": null},
          "annotations": {"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false, "color": "default"},
          "plain_text": "Movement notes",
          "href": null
        }],
        "color": "default",
        "is_toggleable": false
      }
    },
    {
      "object": "block",
      "id": "para-1",
      "parent": {"type": "page_id", "page_id": "page-1"},
      "has_children": false,
      "archived": false,
      "in_trash": false,
      "type": "paragraph",
      "paragraph": {
        "rich_text": [{
          "type": "text",
          "text": {"content": "Query the source.", "link": null},
          "annotations": {"bold": false, "italic": false, "strikethrough": false, "underline": false, "code": false, "color": "default"},
          "plain_text": "Query the source.",
          "href": null
        }],
        "color": "default"
      }
    }
  ],
  "next_cursor": "cur-2",
  "has_more": true,
  "type": "block",
  "block": {}
}`

const notionChildrenPage2 = `{
  "object": "list",
  "results": [
    {
      "object": "block",
      "id": "toggle-1",
      "parent": {"type": "page_id", "page_id": "page-1"},
      "has_children": true,
      "archived": false,
      "in_trash": false,
      "type": "toggle",
      "toggle": {"rich_text": [{"type": "text", "text": {"content": "Details", "link": null}, "plain_text": "Details", "href": null}], "color": "default"}
    },
    {
      "object": "block",
      "id": "todo-1",
      "has_children": false,
      "archived": false,
      "in_trash": false,
      "type": "to_do",
      "to_do": {"rich_text": [{"type": "text", "plain_text": "Redact secrets.", "text": {"content": "Redact secrets.", "link": null}}], "checked": true, "color": "default"}
    },
    {
      "object": "block",
      "id": "code-1",
      "has_children": false,
      "type": "code",
      "code": {"rich_text": [{"type": "text", "plain_text": "package evidence", "text": {"content": "package evidence", "link": null}}], "language": "go", "caption": []}
    },
    {
      "object": "block",
      "id": "eq-1",
      "has_children": false,
      "type": "equation",
      "equation": {"expression": "e=mc^2"}
    },
    {
      "object": "block",
      "id": "div-1",
      "has_children": false,
      "type": "divider",
      "divider": {}
    },
    {
      "object": "block",
      "id": "mark-1",
      "has_children": false,
      "type": "bookmark",
      "bookmark": {"caption": [{"type": "text", "plain_text": "handbook", "text": {"content": "handbook", "link": null}}], "url": "https://example.com/handbook"}
    },
    {
      "object": "block",
      "id": "child-9",
      "has_children": true,
      "archived": false,
      "in_trash": false,
      "type": "child_page",
      "child_page": {"title": "Child outline"}
    },
    {
      "object": "block",
      "id": "link-1",
      "has_children": false,
      "type": "link_to_page",
      "link_to_page": {"type": "page_id", "page_id": "child-9"}
    }
  ],
  "next_cursor": null,
  "has_more": false,
  "type": "block",
  "block": {}
}`

const notionToggleChildren = `{
  "object": "list",
  "results": [
    {
      "object": "block",
      "id": "bullet-1",
      "has_children": false,
      "type": "bulleted_list_item",
      "bulleted_list_item": {"rich_text": [{"type": "text", "plain_text": "Do not copy rows.", "text": {"content": "Do not copy rows.", "link": null}}], "color": "default"}
    },
    {
      "object": "block",
      "id": "num-1",
      "has_children": false,
      "type": "numbered_list_item",
      "numbered_list_item": {"rich_text": [{"type": "text", "plain_text": "Pin the version.", "text": {"content": "Pin the version.", "link": null}}], "color": "default"}
    },
    {
      "object": "block",
      "id": "quote-1",
      "has_children": false,
      "type": "quote",
      "quote": {"rich_text": [{"type": "text", "plain_text": "Keep the quote.", "text": {"content": "Keep the quote.", "link": null}}], "color": "default"}
    }
  ],
  "next_cursor": null,
  "has_more": false,
  "type": "block",
  "block": {}
}`

func TestNewConnectorRejectsEmptyRoots(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		_, err := notion.NewConnector(notion.ConnectorConfig{
			SourceID: "wiki", BaseURL: "https://api.notion.com", Hosts: []string{"api.notion.com"}, Tracked: tracked,
		})
		if !errors.Is(err, ingestion.ErrNotAllowlisted) {
			t.Fatalf("tracked=%v: err = %v, want ErrNotAllowlisted", tracked, err)
		}
	}
}

// In pinned mode, one configured page that is gone or no longer shared
// becomes a delete for that page, and the other roots are still listed.
func TestPinnedMissingPageIsADelete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/pages/page-1":
			_, _ = w.Write([]byte(notionPageFixture))
		case "/v1/pages/page-2":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"object":"error","code":"object_not_found"}`))
		default:
			// The hot-page digest may read page-1's blocks.
			_, _ = w.Write([]byte(`{"results":[],"has_more":false}`))
		}
	}))
	defer srv.Close()
	conn, err := notion.NewConnector(notion.ConnectorConfig{
		SourceID: "wiki", BaseURL: srv.URL, Token: "token", Hosts: []string{mustHost(srv.URL)},
		Roots: []string{"page-2", "page-1"}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]ingestion.ChangeKind{}
	for _, ch := range page.Changes {
		if ch.Version == "" {
			t.Fatalf("change without a version: %+v", ch)
		}
		kinds[ch.Location] = ch.Kind
	}
	if kinds["notion://page-2"] != ingestion.ChangeDelete || kinds["notion://page-1"] != ingestion.ChangeUpsert {
		t.Fatalf("changes = %+v", page.Changes)
	}
}

// A block whose in_trash or archived flag cannot be decoded is not read as a
// live block. The fetch fails as unavailable and the trashed text is never
// returned as page content. A well-formed trashed block is skipped and the
// rest of the page is kept.
func TestFetchFailsClosedOnAMalformedTrashFlag(t *testing.T) {
	for name, flags := range map[string]string{
		"in_trash string": `"archived":false,"in_trash":"yes"`,
		"in_trash object": `"archived":false,"in_trash":{}`,
		"archived number": `"archived":1,"in_trash":false`,
		"in_trash true":   `"archived":false,"in_trash":true`,
		"archived true":   `"archived":true`,
	} {
		malformed := !strings.HasSuffix(name, " true")
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "/children") {
					_, _ = w.Write([]byte(`{"object":"list","results":[` +
						`{"object":"block","id":"b0","type":"paragraph","has_children":false,"archived":false,"in_trash":false,"paragraph":{"rich_text":[{"plain_text":"live text"}]}},` +
						`{"object":"block","id":"b1","type":"paragraph","has_children":false,` + flags + `,"paragraph":{"rich_text":[{"plain_text":"trashed text"}]}}` +
						`],"has_more":false,"next_cursor":null,"type":"block","block":{}}`))
					return
				}
				_, _ = w.Write([]byte(notionPageFixture))
			}))
			defer srv.Close()
			conn := testConn(t, srv, "page-1", false)
			doc, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{
				Location: "notion://page-1", Version: "2026-11-01T00:00:00.000Z",
			})
			if malformed != errors.Is(err, ingestion.ErrUnavailable) || (!malformed && (err != nil || !strings.Contains(string(doc.Content), "live text"))) {
				t.Fatalf("err = %v, doc = %+v", err, doc)
			}
			if strings.Contains(string(doc.Content), "trashed text") {
				t.Fatal("a block with a malformed trash flag was ingested")
			}
		})
	}
}
