package sharepoint_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
)

func newSPServer(t *testing.T, group *atomic.Value) *sharepoint.Connector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth2/v2.0/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": "graph-token"})
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/drives"):
			_, _ = w.Write([]byte(`{"value":[{"id":"drive-docs","driveType":"documentLibrary"}]}`))
		case strings.Contains(r.URL.Path, "/root/delta"):
			if r.URL.Query().Get("token") == "dead" {
				w.WriteHeader(http.StatusGone)
				return
			}
			_, _ = w.Write([]byte(`{"value":[{"id":"item-a","name":"a.docx","eTag":"e1","file":{"mimeType":"application/vnd.openxmlformats-officedocument.wordprocessingml.document"}}],"@odata.deltaLink":"http://` + r.Host + `/v1.0/drives/drive-docs/root/delta?token=fresh"}`))
		case strings.Contains(r.URL.Path, "/permissions"):
			g := group.Load().(string)
			_, _ = w.Write([]byte(`{"value":[{"id":"p","grantedToV2":{"group":{"id":"` + g + `"}}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	conn, err := sharepoint.NewConnector(sharepoint.ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "s", TenantID: "t", ClientID: "c",
		SiteID: "site-1", Hosts: []string{strings.TrimPrefix(srv.URL, "http://")}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// A permission-only change keeps the eTag, so the content identity must move
// or the object is skipped as unchanged and keeps stale authz tags.
func TestPermissionChangeMovesContentID(t *testing.T) {
	var group atomic.Value
	group.Store("aaaaaaaa-1111-2222-3333-444444444444")
	conn := newSPServer(t, &group)
	first, err := conn.Discover(context.Background(), ingestion.Scope{}, "", 50)
	if err != nil || len(first.Changes) != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	again, _ := conn.Discover(context.Background(), ingestion.Scope{}, "", 50)
	if again.Changes[0].ContentID != first.Changes[0].ContentID {
		t.Fatal("content id is not stable for an unchanged ACL")
	}
	group.Store("bbbbbbbb-1111-2222-3333-444444444444")
	changed, _ := conn.Discover(context.Background(), ingestion.Scope{}, "", 50)
	if changed.Changes[0].ContentID == first.Changes[0].ContentID || changed.Changes[0].Version != first.Changes[0].Version {
		t.Fatalf("permission change not reflected: %q vs %q", changed.Changes[0].ContentID, first.Changes[0].ContentID)
	}
}

// An expired delta token (410) restarts the scan as a full listing rather
// than reissuing the dead link forever.
func TestExpiredDeltaTokenRestartsFullScan(t *testing.T) {
	var group atomic.Value
	group.Store("aaaaaaaa-1111-2222-3333-444444444444")
	conn := newSPServer(t, &group)
	// Walk one scan so the cursor holds a stored delta link.
	page, err := conn.Discover(context.Background(), ingestion.Scope{}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	for {
		if err := json.Unmarshal([]byte(page.Next), &st); err != nil {
			t.Fatal(err)
		}
		d, _ := st["drives"].(map[string]any)
		if len(d) > 0 || !page.More {
			break
		}
		if page, err = conn.Discover(context.Background(), ingestion.Scope{}, page.Next, 50); err != nil {
			t.Fatal(err)
		}
	}
	drives, _ := st["drives"].(map[string]any)
	if drives == nil {
		t.Fatalf("no stored delta link in %v", st)
	}
	link, _ := drives["drive-docs"].(string)
	drives["drive-docs"] = strings.Replace(link, "token=fresh", "token=dead", 1)
	st["phase"], st["order"], st["i"] = "drives", []string{"drive-docs"}, 0
	delete(st, "next")
	raw, _ := json.Marshal(st)
	restart, err := conn.Discover(context.Background(), ingestion.Scope{}, ingestion.Cursor(raw), 50)
	if err != nil || !restart.More || !restart.Full {
		t.Fatalf("410 did not restart a full scan: %+v %v", restart, err)
	}
	var restarted map[string]any
	_ = json.Unmarshal([]byte(restart.Next), &restarted)
	if d, _ := restarted["drives"].(map[string]any); len(d) != 0 {
		t.Fatalf("dead delta link kept: %v", restarted)
	}
	next, err := conn.Discover(context.Background(), ingestion.Scope{}, restart.Next, 50)
	if err != nil || len(next.Changes) != 1 {
		t.Fatalf("full listing after restart: %+v %v", next, err)
	}
}
