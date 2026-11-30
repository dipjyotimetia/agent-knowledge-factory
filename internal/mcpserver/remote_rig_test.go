package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	publicHost = "akf.test"
	wsA        = "ws-a"
	wsB        = "ws-b"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// store is a deterministic, workspace-partitioned stand-in for the index. It
// records every workspace it was asked to read so a test can prove a call that
// was refused never reached it.
type store struct {
	mu     sync.Mutex
	items  map[string]map[string]index.Item // workspace -> uri -> item
	reads  []string                         // workspaces read, in order
	block  chan struct{}                    // when non-nil, reads wait for it or ctx
	inside chan struct{}                    // signalled when a blocked call is inside
	err    error
	// cancelled is signalled when a blocked read sees its context end.
	cancelled chan struct{}
}

func newStore() *store {
	return &store{cancelled: make(chan struct{}, 64), items: map[string]map[string]index.Item{
		wsA: {"kb://bank/a/one": {Hit: index.Hit{URI: "kb://bank/a/one", Title: "A one", Revision: "sha-a"}, Body: "alpha body"}},
		wsB: {"kb://bank/b/one": {Hit: index.Hit{URI: "kb://bank/b/one", Title: "B one", Revision: "sha-b"}, Body: "bravo body"}},
	}}
}

func (s *store) touch(ctx context.Context, ws string) error {
	s.mu.Lock()
	s.reads = append(s.reads, ws)
	block, inside, err := s.block, s.inside, s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if block != nil {
		if inside != nil {
			inside <- struct{}{}
		}
		select {
		case <-block:
		case <-ctx.Done():
			s.cancelled <- struct{}{}
			return ctx.Err()
		}
	}
	return nil
}

func (s *store) readCount() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.reads) }

func (s *store) readWorkspaces() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reads...)
}

func (s *store) SearchRevision(ctx context.Context, ws, query, _ string, _ int, revision string) ([]index.Hit, error) {
	if err := s.touch(ctx, ws); err != nil {
		return nil, err
	}
	var out []index.Hit
	for _, it := range s.items[ws] {
		if revision == "" || revision == it.Revision {
			out = append(out, it.Hit)
		}
	}
	return out, nil
}

func (s *store) Get(ctx context.Context, ws, uri, revision string) (index.Item, error) {
	if err := s.touch(ctx, ws); err != nil {
		return index.Item{}, err
	}
	it, ok := s.items[ws][uri]
	if !ok || (revision != "" && revision != it.Revision) {
		return index.Item{}, index.ErrNotFound
	}
	return it, nil
}

func (s *store) Search(ctx context.Context, ws string, req retrieval.SearchRequest) (retrieval.SearchResponse, error) {
	if err := s.touch(ctx, ws); err != nil {
		return retrieval.SearchResponse{}, err
	}
	if req.ReleaseSessionID != "" && req.ReleaseSessionID != "rel-"+ws {
		return retrieval.SearchResponse{}, index.ErrRevisionChanged
	}
	var hits []index.Hit
	for _, it := range s.items[ws] {
		hits = append(hits, it.Hit)
	}
	return retrieval.SearchResponse{ReleaseSHA: "sha-" + strings.TrimPrefix(ws, "ws-"), ReleaseSessionID: "rel-" + ws, Results: hits}, nil
}

func (s *store) Context(ctx context.Context, ws string, req retrieval.ContextRequest) (retrieval.ContextBundle, error) {
	if err := s.touch(ctx, ws); err != nil {
		return retrieval.ContextBundle{}, err
	}
	if req.ReleaseSessionID != "" && req.ReleaseSessionID != "rel-"+ws {
		return retrieval.ContextBundle{}, index.ErrRevisionChanged
	}
	return retrieval.ContextBundle{ReleaseSessionID: "rel-" + ws, ReleaseSHA: "sha-" + strings.TrimPrefix(ws, "ws-")}, nil
}

// dedupGaps wraps the memory store with the idempotency the Postgres service
// provides, and records the principal of each write.
type dedupGaps struct {
	*gaps.Memory
	mu         sync.Mutex
	byKey      map[string]domain.Gap
	principals []auth.Principal
	feedbacks  []domain.Feedback
}

func newDedupGaps() *dedupGaps {
	return &dedupGaps{Memory: gaps.NewMemory(), byKey: map[string]domain.Gap{}}
}

func (g *dedupGaps) ReportAs(ctx context.Context, r domain.GapReport, agent string, p auth.Principal) (domain.Gap, error) {
	key := r.WorkspaceID + "/" + r.ClientEventID
	g.mu.Lock()
	defer g.mu.Unlock()
	g.principals = append(g.principals, p)
	if existing, ok := g.byKey[key]; ok {
		return existing, nil
	}
	gap, err := g.Memory.ReportAs(ctx, r, agent, p)
	if err == nil {
		g.byKey[key] = gap
	}
	return gap, err
}

func (g *dedupGaps) FeedbackAs(ctx context.Context, fb domain.Feedback, p auth.Principal) (feedback.Ack, error) {
	g.mu.Lock()
	g.feedbacks = append(g.feedbacks, fb)
	g.principals = append(g.principals, p)
	g.mu.Unlock()
	return g.Memory.FeedbackAs(ctx, fb, p)
}

func (g *dedupGaps) writers() []auth.Principal {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]auth.Principal(nil), g.principals...)
}

// events is a recording experience service with per-event idempotency.
type events struct {
	mu        sync.Mutex
	seen      map[string]experience.Receipt
	principal []auth.Principal
	batches   int
}

func (e *events) IngestNative(_ context.Context, p auth.Principal, raw []byte) (experience.Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.seen == nil {
		e.seen = map[string]experience.Receipt{}
	}
	e.batches++
	e.principal = append(e.principal, p)
	batch, err := experience.DecodeBatch(raw, experience.DefaultLimits())
	if err != nil {
		return experience.Result{}, err
	}
	res := experience.Result{BatchID: "batch"}
	for i, raw := range batch.Events {
		var env struct {
			ClientEventID string `json:"client_event_id"`
		}
		_ = json.Unmarshal(raw, &env)
		key := p.WorkspaceID + "/" + p.ActorID + "/" + env.ClientEventID
		if r, ok := e.seen[key]; ok {
			r.Index, r.Status = i, experience.StatusDuplicate
			res.Receipts = append(res.Receipts, r)
			continue
		}
		r := experience.Receipt{Index: i, ClientEventID: env.ClientEventID, ReceiptID: "rcpt-" + key, Status: experience.StatusAccepted}
		e.seen[key] = r
		res.Receipts = append(res.Receipts, r)
	}
	return res, nil
}

type rig struct {
	t      *testing.T
	iss    *fakeissuer.Issuer
	clock  *fakeClock
	store  *store
	gaps   *dedupGaps
	events *events
	cfg    config.MCPHTTP
	remote *mcpserver.Remote
	srv    *httptest.Server
	logs   *syncBuffer
	// finished receives one value per completed /mcp request, so a test can
	// wait for the server side without sleeping.
	finished chan struct{}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func baseConfig(iss *fakeissuer.Issuer) config.MCPHTTP {
	return config.MCPHTTP{
		Enabled:   true,
		PublicURL: "https://" + publicHost,
		TLS:       config.MCPTLS{Mode: config.MCPTLSProxy, TrustedProxies: []string{"127.0.0.0/8", "::1/128"}},
		Auth: config.MCPAuth{
			Mode: config.MCPAuthOAuth, Issuer: iss.Name, JWKSURL: "https://issuer.test/jwks", Audience: iss.Audience,
			Principals: []config.MCPPrincipal{
				{Subject: "agent-a", WorkspaceID: wsA, ActorID: "actor-a", Role: "agent"},
				{Subject: "agent-a2", WorkspaceID: wsA, ActorID: "actor-a2", Role: "agent"},
				{Subject: "agent-b", WorkspaceID: wsB, ActorID: "actor-b", Role: "agent"},
				{Subject: "reader-a", WorkspaceID: wsA, ActorID: "reader-a", Role: "agent", Scopes: []string{config.ScopeKnowledgeRead}},
			},
		},
	}
}

var allScopes = []string{config.ScopeKnowledgeRead, config.ScopeKnowledgeReport, config.ScopeExperienceWrite}

func newRig(t *testing.T, mod func(*config.MCPHTTP, *mcpserver.RemoteOptions)) *rig {
	t.Helper()
	r := &rig{t: t, iss: fakeissuer.New(t), clock: &fakeClock{t: time.Now()}, store: newStore(), gaps: newDedupGaps(), events: &events{}, logs: &syncBuffer{}, finished: make(chan struct{}, 256)}
	r.cfg = baseConfig(r.iss)
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{
		Issuer: r.iss.Name, Audience: r.iss.Audience, JWKSURL: r.iss.JWKSURL(), ClockSkew: 5 * time.Second,
		Principals: r.cfg.Auth.Principals, AllowInsecureHTTP: true, HTTPClient: r.iss.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := mcpserver.RemoteOptions{Verifier: verifier, Ready: verifier.Ready, Logger: log, Now: r.clock.Now}
	if mod != nil {
		mod(&r.cfg, &opts)
	}
	opts.Config = r.cfg
	opts.Server = mcpserver.NewRemote(mcpserver.RemoteDeps{
		Reader: r.store, Retrieval: r.store, Gaps: r.gaps, Experience: r.events, Logger: log,
	})
	remote, err := mcpserver.NewRemoteHandler(opts)
	if err != nil {
		t.Fatal(err)
	}
	r.remote = remote
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		remote.Handler().ServeHTTP(w, req)
		r.finished <- struct{}{}
	}))
	mux.Handle("/.well-known/oauth-protected-resource/mcp", remote.MetadataHandler())
	mux.Handle("/.well-known/oauth-protected-resource", remote.MetadataHandler())
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

// transport adds what a TLS-terminating reverse proxy and an OAuth client add.
type transport struct {
	token   func() string
	host    string
	headers http.Header
	base    http.RoundTripper
}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Host = t.host
	req.Header.Set("X-Forwarded-Proto", "https")
	if t.token != nil {
		if tok := t.token(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	for k, v := range t.headers {
		req.Header[k] = v
	}
	return t.base.RoundTrip(req)
}

func (r *rig) httpClient(token string) *http.Client {
	return &http.Client{Transport: transport{token: func() string { return token }, host: publicHost, base: http.DefaultTransport}}
}

func (r *rig) url() string { return r.srv.URL + "/mcp" }

// connect opens an MCP client session over the Streamable HTTP transport.
func (r *rig) connect(token string) *mcp.ClientSession {
	r.t.Helper()
	session, err := r.tryConnect(context.Background(), token)
	if err != nil {
		r.t.Fatalf("connect: %v", err)
	}
	r.t.Cleanup(func() { _ = session.Close() })
	return session
}

func (r *rig) tryConnect(ctx context.Context, token string) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: r.url(), HTTPClient: r.httpClient(token), DisableStandaloneSSE: true}, nil)
}

func (r *rig) token(sub string, scopes ...string) string {
	if len(scopes) == 0 {
		scopes = allScopes
	}
	return r.iss.Token(sub, scopes...)
}

// req builds a well-formed request as a TLS-terminating proxy would forward
// it. A test changes the one thing it is probing.
func (r *rig) req(method, token, body string) *http.Request {
	r.t.Helper()
	req, err := http.NewRequest(method, r.url(), strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Host = publicHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Forwarded-Proto", "https")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// do sends the request exactly as built.
func (r *rig) do(req *http.Request) (*http.Response, string) {
	r.t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

// post sends a raw request through the same proxy shim and returns it.
func (r *rig) post(token, method, body string, hdr http.Header) (*http.Response, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.url(), strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range hdr {
		req.Header[k] = v
	}
	c := &http.Client{Transport: transport{token: func() string { return token }, host: publicHost, base: http.DefaultTransport}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func rpc(id int, method, params string) string {
	if params == "" {
		params = "{}"
	}
	return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"` + method + `","params":` + params + `}`
}

func itoa(n int) string { return strconv.Itoa(n) }

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	return contentText(t, res)
}

func callTool(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()
	return s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
}
