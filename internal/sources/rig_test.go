package sources_test

import (
	"context"
	"crypto/sha1" // #nosec G505 -- test fixture content ids, not security
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// sha returns a deterministic 40-character commit SHA.
func sha(n int) string { return fmt.Sprintf("%040x", n) }

// fakeGitHub is a deterministic GitHub REST fake. It is the only network the
// default tests use, and it serves tracked-ref scans: ref resolution, trees,
// compare, contents and repository visibility.
type fakeGitHub struct {
	mu       sync.Mutex
	srv      *httptest.Server
	owner    string
	repo     string
	refs     map[string]string
	trees    map[string]map[string]string
	diverged map[string]bool
	// repoStatus is the status of GET /repos/{o}/{r}.
	repoStatus int
	// fetches counts contents requests by "path@sha".
	fetches  map[string]int
	requests int
	// limitCommits answers 429 to this many commit-resolution requests.
	limitCommits int
	retryAfter   string
	// failContents makes every contents request fail with this status.
	failContents int
	oversize     map[string]bool
	// contents answers a contents request for a path with this status and
	// raw body instead of the file, for any commit.
	contents map[string]rawResponse
	tokens   []string
}

type rawResponse struct {
	status int
	body   string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{owner: "acme", repo: "docs", refs: map[string]string{}, trees: map[string]map[string]string{}, diverged: map[string]bool{},
		repoStatus: http.StatusOK, fetches: map[string]int{}, oversize: map[string]bool{}, contents: map[string]rawResponse{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) host() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func blobSHA(content string) string {
	sum := sha1.Sum([]byte("blob " + content)) // #nosec G401 -- fixture content id
	return hex.EncodeToString(sum[:])
}

func (f *fakeGitHub) commit(id string, files map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trees[id] = files
}

func (f *fakeGitHub) point(ref, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs[ref] = id
}

func (f *fakeGitHub) fetchCount(path, id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches[path+"@"+id]
}

func (f *fakeGitHub) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeGitHub) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	base := "/repos/" + f.owner + "/" + f.repo
	path := r.URL.Path
	switch {
	case path == base:
		if f.repoStatus != http.StatusOK {
			w.WriteHeader(f.repoStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"private": true, "visibility": "private"})
	case strings.HasPrefix(path, base+"/commits/"):
		if f.limitCommits > 0 {
			f.limitCommits--
			w.Header().Set("Retry-After", firstNonEmpty(f.retryAfter, "1"))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ref := strings.TrimPrefix(path, base+"/commits/")
		id, ok := f.refs[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"sha": id})
	case strings.HasPrefix(path, base+"/git/trees/"):
		files, ok := f.trees[strings.TrimPrefix(path, base+"/git/trees/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var entries []map[string]any
		for p, c := range files {
			entries = append(entries, map[string]any{"path": p, "type": "blob", "sha": blobSHA(c), "size": len(c)})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i]["path"].(string) < entries[j]["path"].(string) })
		_ = json.NewEncoder(w).Encode(map[string]any{"truncated": false, "tree": entries})
	case strings.HasPrefix(path, base+"/compare/"):
		f.compare(w, r, strings.TrimPrefix(path, base+"/compare/"))
	case strings.HasPrefix(path, base+"/contents/"):
		p := strings.TrimPrefix(path, base+"/contents/")
		id := r.URL.Query().Get("ref")
		f.fetches[p+"@"+id]++
		if f.failContents != 0 {
			w.WriteHeader(f.failContents)
			return
		}
		if raw, ok := f.contents[p]; ok {
			w.WriteHeader(raw.status)
			_, _ = w.Write([]byte(raw.body))
			return
		}
		content, ok := f.trees[id][p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if f.oversize[p] {
			content = strings.Repeat("x", 3<<20)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "encoding": "base64", "size": len(content), "content": base64.StdEncoding.EncodeToString([]byte(content))})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) compare(w http.ResponseWriter, r *http.Request, spec string) {
	a, b, _ := strings.Cut(spec, "...")
	from, okA := f.trees[a]
	to, okB := f.trees[b]
	if !okA || !okB {
		http.NotFound(w, r)
		return
	}
	status := "ahead"
	if f.diverged[b] {
		status = "diverged"
	}
	var files []map[string]any
	var paths []string
	for p := range from {
		paths = append(paths, p)
	}
	for p := range to {
		if _, ok := from[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	removed := map[string]string{}
	for _, p := range paths {
		if _, still := to[p]; !still {
			removed[from[p]] = p
		}
	}
	for _, p := range paths {
		old, inFrom := from[p]
		now, inTo := to[p]
		switch {
		case inFrom && !inTo:
			if _, renamed := f.renamedTo(to, from, p); renamed {
				continue
			}
			files = append(files, map[string]any{"filename": p, "status": "removed", "sha": blobSHA(old)})
		case !inFrom && inTo:
			if prev, ok := removed[now]; ok {
				files = append(files, map[string]any{"filename": p, "previous_filename": prev, "status": "renamed", "sha": blobSHA(now)})
				continue
			}
			files = append(files, map[string]any{"filename": p, "status": "added", "sha": blobSHA(now)})
		case old != now:
			files = append(files, map[string]any{"filename": p, "status": "modified", "sha": blobSHA(now)})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "files": files})
}

// renamedTo reports whether the removed path's content now lives at a new path.
func (f *fakeGitHub) renamedTo(to, from map[string]string, p string) (string, bool) {
	for q, c := range to {
		if _, existed := from[q]; !existed && c == from[p] {
			return q, true
		}
	}
	return "", false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// rig is one workspace on the real database under the RLS application role.
type rig struct {
	t      *testing.T
	admin  *postgres.DB
	app    *postgres.DB
	ws     string
	sleeps []time.Duration
	mu     sync.Mutex
	now    time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "src-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, admin: admin, app: app, ws: ws, now: time.Now().UTC()}
}

func (r *rig) workspace(id string) *rig {
	r.t.Helper()
	if err := r.admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: id, DisplayName: id}); err != nil {
		r.t.Fatal(err)
	}
	return &rig{t: r.t, admin: r.admin, app: r.app, ws: id, now: r.clock()}
}

func (r *rig) clock() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func (r *rig) sleep(_ context.Context, d time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sleeps = append(r.sleeps, d)
	return nil
}

func (r *rig) store() sources.Store { return sources.Store{DB: r.app, Workspace: r.ws, Now: r.clock} }

func (r *rig) syncer(cfg []config.Source) *sources.Syncer {
	return &sources.Syncer{Store: r.store(), Sources: cfg, Lookup: func(k string) string {
		if k == "TEST_TOKEN" {
			return "sentinel-token-value"
		}
		return ""
	}, AllowLoopback: true, Sleep: r.sleep}
}

func (r *rig) tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	r.t.Helper()
	if err := r.app.WithWorkspace(context.Background(), r.ws, fn); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, append([]any{r.ws}, args...)...).Scan(&n)
	})
	return n
}

// trackedGitHub is the standard tracked GitHub source over the fake.
func trackedGitHub(f *fakeGitHub, id string) config.Source {
	return config.Source{
		ID: id, Provider: "github", Owner: f.owner, Repo: f.repo, Mode: "tracked", TrackedRef: "main", CredentialRef: "env:TEST_TOKEN",
		AllowHosts: []string{f.host()}, BaseURL: f.srv.URL, AllowPaths: []string{"docs/"}, Classification: map[string]string{"docs/": "contract"},
		WorkspaceShareable: true, MaxRequests: 100,
	}
}

func mustSync(t *testing.T, s *sources.Syncer, id string) sources.Result {
	t.Helper()
	if _, err := s.Reconcile(context.Background(), s.Sources); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncSource(context.Background(), id, "test")
	if err != nil {
		t.Fatalf("sync: %v (%+v)", err, res)
	}
	return res
}

func (f *fakeGitHub) setRepoStatus(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repoStatus = code
}

func (f *fakeGitHub) setRateLimit(n int, retryAfter string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limitCommits, f.retryAfter = n, retryAfter
}

func (f *fakeGitHub) setContentsStatus(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failContents = code
}

func (f *fakeGitHub) seenTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

type snapshotRow struct {
	ID, SourceID, Connection, Provider, Location, Revision, Digest, Content, Identity string
	Purged                                                                            bool
}

func (r *rig) snapshots(location string) []snapshotRow {
	r.t.Helper()
	var out []snapshotRow
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT s.id::text, coalesce(s.source_id,''), coalesce(s.connection_id::text,''), coalesce(c.provider,''), s.location, s.revision,
			s.digest, s.content, s.identity_state, s.purged_at IS NOT NULL FROM source_snapshots s LEFT JOIN source_connections c ON c.id=s.connection_id
			WHERE s.workspace_id=$1 AND ($2='' OR s.location=$2) ORDER BY s.location, s.revision, s.source_id`, r.ws, location)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s snapshotRow
			if err := rows.Scan(&s.ID, &s.SourceID, &s.Connection, &s.Provider, &s.Location, &s.Revision, &s.Digest, &s.Content, &s.Identity, &s.Purged); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	return out
}

type changeRow struct {
	Location, Version, Kind, State, Reject, Detail, PrevVersion, PrevDigest, Digest string
}

func (r *rig) changes(source string) []changeRow {
	r.t.Helper()
	var out []changeRow
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT location, version, kind, state, reject_code, detail, previous_version, previous_digest, digest FROM source_changes
			WHERE workspace_id=$1 AND source_id=$2 ORDER BY recorded_at, id`, r.ws, source)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c changeRow
			if err := rows.Scan(&c.Location, &c.Version, &c.Kind, &c.State, &c.Reject, &c.Detail, &c.PrevVersion, &c.PrevDigest, &c.Digest); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out
}

func (r *rig) objectState(source, location string) string {
	r.t.Helper()
	var state string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT state FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND location=$3`, r.ws, source, location).Scan(&state)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	})
	return state
}

func sourcesConnectionID(ws, id string) string { return sources.ConnectionID(ws, id) }

func ingestionRef(source, location, version string) ingestion.ImmutableSourceRef {
	return ingestion.ImmutableSourceRef{SourceID: source, Location: location, Version: version}
}
