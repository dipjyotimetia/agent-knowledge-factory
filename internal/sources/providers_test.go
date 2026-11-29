package sources_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

type notionPage struct {
	ID, Edited, Parent, Text string
	Archived                 bool
}

// fakeNotion serves pages and child listings with its own small page size, so
// a scan has to paginate whatever page size the client asks for.
type fakeNotion struct {
	mu         sync.Mutex
	srv        *httptest.Server
	pages      map[string]*notionPage
	children   map[string][]string
	pageSize   int
	hits       map[string]int
	limit      int
	retryAfter string
	status     int
	tokens     []string
	// limitCursor answers 429 to this many child-listing requests that carry a
	// start cursor, that is, to later pages only.
	limitCursor int
}

func newFakeNotion(t *testing.T) *fakeNotion {
	t.Helper()
	f := &fakeNotion{pages: map[string]*notionPage{}, children: map[string][]string{}, pageSize: 2, hits: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeNotion) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeNotion) put(id, parent, edited, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.pages[id]; !ok && parent != "" {
		f.children[parent] = append(f.children[parent], id)
	}
	f.pages[id] = &notionPage{ID: id, Edited: edited, Parent: parent, Text: text}
}

func (f *fakeNotion) archive(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages[id].Archived = true
}

func (f *fakeNotion) hitCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[key]
}

func (f *fakeNotion) setLimit(n int, retryAfter string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limit, f.retryAfter = n, retryAfter
}

func (f *fakeNotion) setLaterPageLimit(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limitCursor = n
}

func (f *fakeNotion) setStatus(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = code
}

func (f *fakeNotion) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	if f.limit > 0 {
		f.limit--
		w.Header().Set("Retry-After", f.retryAfter)
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	if f.limitCursor > 0 && strings.HasSuffix(r.URL.Path, "/children") && r.URL.Query().Get("start_cursor") != "" {
		f.limitCursor--
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/pages/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/pages/")
		f.hits["page:"+id]++
		p, ok := f.pages[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": p.ID, "last_edited_time": p.Edited, "archived": p.Archived, "plain_text": p.Text,
			"parent":     map[string]string{"page_id": p.Parent},
			"properties": map[string]any{"title": map[string]any{"title": []map[string]string{{"plain_text": "Title " + p.ID}}}}})
	case strings.HasPrefix(r.URL.Path, "/v1/blocks/") && strings.HasSuffix(r.URL.Path, "/children"):
		root := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/blocks/"), "/children")
		start := 0
		if c := r.URL.Query().Get("start_cursor"); c != "" {
			start, _ = strconv.Atoi(strings.TrimPrefix(c, "c"))
		}
		f.hits["children:"+root+":"+strconv.Itoa(start)]++
		ids := f.children[root]
		end := min(start+f.pageSize, len(ids))
		var results []map[string]any
		for _, id := range ids[start:end] {
			p := f.pages[id]
			results = append(results, map[string]any{"object": "block", "id": id, "type": "child_page", "last_edited_time": p.Edited, "archived": p.Archived})
		}
		resp := map[string]any{"results": results, "has_more": end < len(ids)}
		if end < len(ids) {
			resp["next_cursor"] = "c" + strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(resp)
	default:
		http.NotFound(w, r)
	}
}

func trackedNotion(f *fakeNotion, id, root string) config.Source {
	return config.Source{ID: id, Provider: "notion", Mode: "tracked", BaseURL: f.srv.URL, AllowHosts: []string{f.host()}, Paths: []string{root},
		CredentialRef: "env:TEST_TOKEN", WorkspaceShareable: true, ShareableUntil: "2099-01-01T00:00:00Z", MaxRequests: 200}
}

type slackMessage struct {
	TS, Text, Edited, Subtype string
}

// fakeSlack serves channel history newest first with a server-side page size.
type fakeSlack struct {
	mu         sync.Mutex
	srv        *httptest.Server
	messages   []slackMessage
	pageSize   int
	oldest     []string
	limit      int
	retryAfter string
	infoError  string
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{pageSize: 2}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeSlack) add(m slackMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, m)
}

func (f *fakeSlack) edit(ts, text, editedTS string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.messages {
		if f.messages[i].TS == ts {
			f.messages[i].Text, f.messages[i].Edited = text, editedTS
		}
	}
}

func (f *fakeSlack) tombstone(ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.messages {
		if f.messages[i].TS == ts {
			f.messages[i].Subtype, f.messages[i].Text = "tombstone", ""
		}
	}
}

func (f *fakeSlack) remove(ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var kept []slackMessage
	for _, m := range f.messages {
		if m.TS != ts {
			kept = append(kept, m)
		}
	}
	f.messages = kept
}

func (f *fakeSlack) oldestSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.oldest...)
}

func (f *fakeSlack) setLimit(n int, retryAfter string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limit, f.retryAfter = n, retryAfter
}

func (f *fakeSlack) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.limit > 0 {
		f.limit--
		w.Header().Set("Retry-After", f.retryAfter)
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	q := r.URL.Query()
	switch r.URL.Path {
	case "/api/conversations.info":
		if f.infoError != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": f.infoError})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": map[string]string{"id": q.Get("channel")}})
	case "/api/conversations.history":
		if o := q.Get("oldest"); o != "" {
			f.oldest = append(f.oldest, o)
		}
		sorted := append([]slackMessage(nil), f.messages...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].TS > sorted[j].TS })
		if latest := q.Get("latest"); latest != "" {
			var kept []slackMessage
			for _, m := range sorted {
				if m.TS <= latest {
					kept = append(kept, m)
				}
			}
			sorted = kept
		}
		if oldest := q.Get("oldest"); oldest != "" {
			var kept []slackMessage
			for _, m := range sorted {
				if m.TS >= oldest {
					kept = append(kept, m)
				}
			}
			sorted = kept
		}
		size := f.pageSize
		if l, _ := strconv.Atoi(q.Get("limit")); l > 0 && l < size {
			size = l
		}
		start := 0
		if c := q.Get("cursor"); c != "" {
			start, _ = strconv.Atoi(strings.TrimPrefix(c, "p"))
		}
		end := min(start+size, len(sorted))
		var out []map[string]any
		for _, m := range sorted[start:end] {
			msg := map[string]any{"ts": m.TS, "text": m.Text}
			if m.Subtype != "" {
				msg["subtype"] = m.Subtype
			}
			if m.Edited != "" {
				msg["edited"] = map[string]string{"ts": m.Edited}
			}
			out = append(out, msg)
		}
		resp := map[string]any{"ok": true, "messages": out, "has_more": end < len(sorted)}
		if end < len(sorted) {
			resp["response_metadata"] = map[string]string{"next_cursor": fmt.Sprintf("p%d", end)}
		}
		_ = json.NewEncoder(w).Encode(resp)
	default:
		http.NotFound(w, r)
	}
}

func trackedSlack(f *fakeSlack, id string) config.Source {
	return config.Source{ID: id, Provider: "slack", Mode: "tracked", BaseURL: f.srv.URL, AllowHosts: []string{f.host()}, Channel: "C1",
		CredentialRef: "env:TEST_TOKEN", WorkspaceShareable: true, ShareableUntil: "2099-01-01T00:00:00Z", OverlapSeconds: 300, MaxRequests: 200}
}
