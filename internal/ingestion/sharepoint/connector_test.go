package sharepoint_test

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/sharepoint"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

func TestDiscoverPinsEtagAndSkipsBinaries(t *testing.T) {
	docx := mustDocx(t, "The daily limit is 500")
	var mu sync.Mutex
	var downloads int
	var sawSecretOnDownload bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/oauth2/v2.0/token" {
			if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_secret") != "client-secret" {
				t.Errorf("token form")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": "graph-token"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer graph-token" && !strings.HasPrefix(r.URL.Path, "/download/") {
			t.Errorf("graph auth missing on %s", r.URL.Path)
		}
		if strings.HasPrefix(r.URL.Path, "/download/") {
			downloads++
			if r.Header.Get("Authorization") != "" || strings.Contains(r.URL.RawQuery, "client-secret") {
				sawSecretOnDownload = true
			}
			_, _ = w.Write(docx)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/drives") && strings.HasSuffix(r.URL.Path, "/drives"):
			_, _ = w.Write([]byte(`{"value":[{"id":"drive-docs","name":"Documents","driveType":"documentLibrary","webUrl":"https://contoso.sharepoint.com/sites/policies/Shared Documents"}]}`))
		case strings.Contains(r.URL.Path, "/root/delta"):
			delta := srvDelta(r)
			_, _ = w.Write([]byte(delta))
		case strings.Contains(r.URL.Path, "/permissions"):
			_, _ = w.Write([]byte(`{"value":[{"id":"perm-1","roles":["read"],"grantedToV2":{"user":{"id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","displayName":"Ada Lovelace"}}},{"id":"perm-2","roles":["write"],"grantedToIdentitiesV2":[{"group":{"id":"ffffffff-1111-2222-3333-444444444444","displayName":"Finance"}}]}]}`))
		case strings.Contains(r.URL.Path, "/items/"):
			_, _ = w.Write([]byte(`{"id":"item-docx","name":"limit.docx","eTag":"\"{AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA},1\"","size":1200,"file":{"mimeType":"application/vnd.openxmlformats-officedocument.wordprocessingml.document"},"@microsoft.graph.downloadUrl":"` + downloadURL(r) + `"}`))
		case strings.Contains(r.URL.Path, "/pages/") && strings.Contains(r.URL.RawQuery, "expand"):
			_, _ = w.Write([]byte(`{"@odata.type":"#microsoft.graph.sitePage","id":"page-1","title":"Daily limit","eTag":"\"{EEEEEEEE-EEEE-EEEE-EEEE-EEEEEEEEEEEE},3\"","canvasLayout":{"horizontalSections":[{"layout":"oneColumn","columns":[{"webparts":[{"@odata.type":"#microsoft.graph.textWebPart","innerHtml":"<p>The daily limit is 500 AUD.</p><script>alert(1)</script>"}]}]}]}}`))
		case strings.HasSuffix(r.URL.Path, "/pages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"page-1","name":"Daily-limit.aspx","title":"Daily limit","eTag":"\"{EEEEEEEE-EEEE-EEEE-EEEE-EEEEEEEEEEEE},3\"","lastModifiedDateTime":"2026-11-02T00:00:00Z","webUrl":"https://contoso.sharepoint.com/sites/policies/SitePages/Daily-limit.aspx","pageLayout":"article","publishingState":{"level":"published","versionId":"1.0"}}]}`))
		case r.URL.Path == "/v1.0/sites/site-1":
			_, _ = w.Write([]byte(`{"id":"site-1"}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	conn, err := sharepoint.NewConnector(sharepoint.ConnectorConfig{
		SourceID: "sp", BaseURL: srv.URL + "/v1.0", Token: "client-secret", TenantID: "tenant", ClientID: "client",
		SiteID: "site-1", Hosts: []string{host}, AllowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := conn.Discover(t.Context(), ingestion.Scope{}, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var docxChange, deleteChange ingestion.Change
	for _, ch := range page.Changes {
		switch ch.Location {
		case "sharepoint://drives/drive-docs/items/item-docx":
			docxChange = ch
		case "sharepoint://drives/drive-docs/items/item-gone":
			deleteChange = ch
		default:
			if strings.Contains(ch.Location, "png") {
				t.Fatalf("binary was listed: %+v", ch)
			}
		}
	}
	if docxChange.Version != `"{AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA},1"` || docxChange.Kind != ingestion.ChangeUpsert {
		t.Fatalf("docx change: %+v", docxChange)
	}
	if deleteChange.Kind != ingestion.ChangeDelete {
		t.Fatalf("delete: %+v", deleteChange)
	}
	if _, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{SourceID: "sp", Location: docxChange.Location, Version: "other-etag"}); !errors.Is(err, ingestion.ErrVersionMoved) {
		t.Fatalf("version moved: %v", err)
	}
	snap, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{SourceID: "sp", Location: docxChange.Location, Version: docxChange.Version})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharepointPin(snap); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(snap.Content), "The daily limit is 500") {
		t.Fatalf("body: %s", snap.Content)
	}
	if len(snap.Permission.AuthzTags) != 2 {
		t.Fatalf("tags: %v", snap.Permission.AuthzTags)
	}
	for _, tag := range snap.Permission.AuthzTags {
		if strings.Contains(tag, "Ada") || strings.Contains(tag, "Finance") || strings.Contains(tag, " ") {
			t.Fatalf("tag carries a display name: %s", tag)
		}
	}
	// Walk until pages are included.
	cur := page.Next
	var pageChange ingestion.Change
	for i := 0; i < 5 && pageChange.Location == ""; i++ {
		next, err := conn.Discover(t.Context(), ingestion.Scope{}, cur, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range next.Changes {
			if strings.Contains(ch.Location, "/pages/") {
				pageChange = ch
			}
		}
		if !next.More {
			break
		}
		cur = next.Next
	}
	if pageChange.Version == "" {
		t.Fatal("site page was not discovered")
	}
	pageSnap, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{SourceID: "sp", Location: pageChange.Location, Version: pageChange.Version})
	if err != nil {
		t.Fatal(err)
	}
	// A page's ACL cannot be mapped, so it is never left untagged (visible
	// to the whole workspace). It carries the fail-closed tag.
	if len(pageSnap.Permission.AuthzTags) != 1 || pageSnap.Permission.AuthzTags[0] != akfsource.TagACLUnknown {
		t.Fatalf("page tags: %v", pageSnap.Permission.AuthzTags)
	}
	pagePerm, err := conn.Permissions(t.Context(), ingestion.SourceRef{SourceID: "sp", Location: pageChange.Location})
	if err != nil || len(pagePerm.AuthzTags) != 1 || pagePerm.AuthzTags[0] != akfsource.TagACLUnknown {
		t.Fatalf("page permission tags: %v %v", pagePerm.AuthzTags, err)
	}
	body := string(pageSnap.Content)
	if !strings.Contains(body, "500 AUD") || strings.Contains(body, "alert") {
		t.Fatalf("page text: %s", body)
	}
	if downloads == 0 || sawSecretOnDownload {
		t.Fatalf("downloads=%d secret=%v", downloads, sawSecretOnDownload)
	}
	if _, err := conn.Fetch(t.Context(), ingestion.ImmutableSourceRef{Location: "sharepoint://drives/other/items/x", Version: "v"}); !errors.Is(err, ingestion.ErrNotAllowlisted) {
		t.Fatalf("foreign site: %v", err)
	}
}

func sharepointPin(snap ingestion.Snapshot) (any, error) {
	if snap.SourceID == "" || snap.Location == "" || snap.Version == "" || !strings.HasPrefix(snap.Digest, "sha256:") {
		return nil, errors.New("unpinned")
	}
	return snap.Digest, nil
}

func srvDelta(r *http.Request) string {
	base := "http://" + r.Host
	return `{"value":[
		{"id":"item-docx","name":"limit.docx","size":1200,"eTag":"\"{AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA},1\"","cTag":"\"c:{BBBBBBBB-BBBB-BBBB-BBBB-BBBBBBBBBBBB},1\"","lastModifiedDateTime":"2026-11-01T00:00:00Z","parentReference":{"driveId":"drive-docs","path":"/drives/drive-docs/root:"},"file":{"mimeType":"application/vnd.openxmlformats-officedocument.wordprocessingml.document"}},
		{"id":"item-png","name":"logo.png","size":40,"eTag":"\"{DDDDDDDD-DDDD-DDDD-DDDD-DDDDDDDDDDDD},1\"","file":{"mimeType":"image/png"},"parentReference":{"driveId":"drive-docs"}},
		{"id":"item-gone","name":"old.docx","deleted":{"state":"deleted"},"parentReference":{"driveId":"drive-docs"}}
	],"@odata.deltaLink":"` + base + `/v1.0/drives/drive-docs/root/delta?token=delta-1"}`
}

func downloadURL(r *http.Request) string {
	return "http://" + r.Host + "/download/limit.docx?tempauth=short-lived"
}

func mustDocx(t *testing.T, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:body></w:document>`))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestPDFRejectsScriptAndReadsText(t *testing.T) {
	plain := []byte("%PDF-1.4\nBT (The daily limit is 500) Tj ET\n%%EOF\n")
	got, err := sharepoint.ExtractPDF(plain, 1<<20)
	if err != nil || !strings.Contains(got, "The daily limit is 500") {
		t.Fatalf("pdf: %q %v", got, err)
	}
	if _, err := sharepoint.ExtractPDF(append(plain, []byte("/JavaScript (alert)")...), 1<<20); err == nil {
		t.Fatal("javascript pdf was extracted")
	}
	var compressed bytes.Buffer
	zw, _ := flate.NewWriter(&compressed, flate.BestSpeed)
	_, _ = zw.Write([]byte("BT (Compressed limit) Tj ET"))
	_ = zw.Close()
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n1 0 obj << /Length ")
	pdf.WriteString(itoa(compressed.Len()))
	pdf.WriteString(" /Filter /FlateDecode >> stream\n")
	pdf.Write(compressed.Bytes())
	pdf.WriteString("\nendstream\nendobj\n%%EOF\n")
	got, err = sharepoint.ExtractPDF(pdf.Bytes(), 1<<20)
	if err != nil || !strings.Contains(got, "Compressed limit") {
		t.Fatalf("flate pdf: %q %v", got, err)
	}
}

func TestHTMLDropsScript(t *testing.T) {
	got, err := sharepoint.ExtractHTML(`<p>The daily limit is 500</p><script>alert(1)</script>`, 1000)
	if err != nil || strings.Contains(got, "alert") || !strings.Contains(got, "500") {
		t.Fatalf("html: %q %v", got, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
