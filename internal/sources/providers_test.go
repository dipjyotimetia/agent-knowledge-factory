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
	// cursorOK is how many children requests that carry a start cursor are
	// served before limitCursor starts answering 429. A page's block walk
	// reads that later page while the first discover page is still prepared.
	cursorOK int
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
	if strings.HasSuffix(r.URL.Path, "/children") && r.URL.Query().Get("start_cursor") != "" {
		if f.cursorOK > 0 {
			f.cursorOK--
		} else if f.limitCursor > 0 {
			f.limitCursor--
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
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
		parent := map[string]any{"type": "workspace", "workspace": true}
		if p.Parent != "" {
			parent = map[string]any{"type": "page_id", "page_id": p.Parent}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "page", "id": p.ID, "last_edited_time": p.Edited, "archived": p.Archived, "in_trash": false,
			"parent": parent,
			"properties": map[string]any{"title": map[string]any{"id": "title", "type": "title", "title": []map[string]any{{
				"type": "text", "plain_text": "Title " + p.ID, "text": map[string]any{"content": "Title " + p.ID, "link": nil},
			}}}},
		})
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
		if start == 0 {
			text := ""
			if p := f.pages[root]; p != nil {
				text = p.Text
			}
			results = append(results, map[string]any{
				"object": "block", "id": "b-" + root, "type": "paragraph", "has_children": false, "archived": false, "in_trash": false,
				"paragraph": map[string]any{"rich_text": []map[string]any{{"type": "text", "plain_text": text}}},
			})
		}
		for _, id := range ids[start:end] {
			p := f.pages[id]
			results = append(results, map[string]any{
				"object": "block", "id": id, "type": "child_page", "has_children": true,
				"last_edited_time": p.Edited, "archived": p.Archived, "in_trash": false,
				"child_page": map[string]any{"title": "Title " + id},
			})
		}
		resp := map[string]any{"object": "list", "type": "block", "block": map[string]any{}, "results": results, "has_more": end < len(ids), "next_cursor": nil}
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
	TS, Text, Edited, Subtype, ThreadTS string
	ReplyCount                          int
	Replies                             []slackMessage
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

func (f *fakeSlack) tombstoneReply(parent, ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.messages {
		if f.messages[i].TS != parent {
			continue
		}
		for j := range f.messages[i].Replies {
			if f.messages[i].Replies[j].TS == ts {
				f.messages[i].Replies[j].Subtype = "tombstone"
				f.messages[i].Replies[j].Text = ""
			}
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
			out = append(out, slackWire(m))
		}
		resp := map[string]any{"ok": true, "messages": out, "has_more": end < len(sorted)}
		if end < len(sorted) {
			resp["response_metadata"] = map[string]string{"next_cursor": fmt.Sprintf("p%d", end)}
		}
		_ = json.NewEncoder(w).Encode(resp)
	case "/api/conversations.replies":
		parent, ok := f.thread(q.Get("ts"))
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "thread_not_found"})
			return
		}
		msgs := []map[string]any{slackWire(parent)}
		for _, rpl := range parent.Replies {
			if oldest := q.Get("oldest"); oldest != "" && rpl.TS <= oldest {
				continue
			}
			msgs = append(msgs, slackWire(rpl))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": msgs, "has_more": false, "response_metadata": map[string]string{"next_cursor": ""}})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeSlack) thread(ts string) (slackMessage, bool) {
	for _, m := range f.messages {
		if m.TS == ts {
			return m, true
		}
		for _, rpl := range m.Replies {
			if rpl.TS == ts {
				return m, true
			}
		}
	}
	return slackMessage{}, false
}

func slackWire(m slackMessage) map[string]any {
	msg := map[string]any{"type": "message", "ts": m.TS, "text": m.Text}
	if m.Subtype != "" {
		msg["subtype"] = m.Subtype
	}
	if m.Edited != "" {
		msg["edited"] = map[string]string{"ts": m.Edited}
	}
	if m.ThreadTS != "" {
		msg["thread_ts"] = m.ThreadTS
	}
	if m.ReplyCount > 0 {
		msg["reply_count"] = m.ReplyCount
	}
	return msg
}

func trackedSlack(f *fakeSlack, id string) config.Source {
	return config.Source{ID: id, Provider: "slack", Mode: "tracked", BaseURL: f.srv.URL, AllowHosts: []string{f.host()}, Channel: "C1",
		CredentialRef: "env:TEST_TOKEN", WorkspaceShareable: true, ShareableUntil: "2099-01-01T00:00:00Z", OverlapSeconds: 300, MaxRequests: 200}
}
