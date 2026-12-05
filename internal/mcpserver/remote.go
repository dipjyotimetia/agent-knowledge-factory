package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
	"github.com/google/uuid"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// RemoteProtocolVersions is the MCP protocol revisions the Streamable HTTP
// endpoint negotiates (ADR 0007). The SDK also knows newer revisions. They are
// not enabled here: a revision is added only after its behaviour is reviewed.
// Stdio keeps negotiating the SDK default.
var RemoteProtocolVersions = []string{"2025-11-25", "2025-06-18"}

// RemoteDeps is the process boundary of the remote server. It has no workspace
// and no actor: a workspace is bound per request from the credential.
type RemoteDeps struct {
	Reader     Reader
	Retrieval  Retrieval
	Gaps       Reporter
	Experience Experience
	// Start begins curation for a gap. It runs only for a gap in
	// StartWorkspace, the one workspace this process orchestrates.
	Start          func(ctx context.Context, gapID string) error
	StartWorkspace string
	// AgentID labels the reporting channel. Defaults to mcp-http.
	AgentID string
	Logger  *slog.Logger
}

// NewRemote builds the MCP server behind the Streamable HTTP endpoint. It is
// stateless: it holds no per-client state, so no session can be shared between
// principals. A call without a verified credential is refused.
func NewRemote(deps RemoteDeps) *mcp.Server {
	agent := deps.AgentID
	if agent == "" {
		agent = "mcp-http"
	}
	h := &handlers{
		log: loggerOr(deps.Logger), reader: deps.Reader, retrieval: deps.Retrieval, gaps: deps.Gaps, experience: deps.Experience,
		agentID: agent, start: deps.Start, startWorkspace: deps.StartWorkspace,
	}
	return h.build(&mcp.ServerOptions{SupportedProtocolVersions: RemoteProtocolVersions})
}

// RemoteOptions configures the HTTP layer in front of the MCP server.
type RemoteOptions struct {
	Server *mcp.Server
	Config config.MCPHTTP
	// Dev is AKF_DEV. It permits plain http on loopback and loopback origins.
	Dev      bool
	Verifier auth.BearerVerifier
	// Ready reports whether the verifier can currently verify tokens. Nil means
	// always ready (static tokens).
	Ready  func() bool
	Logger *slog.Logger
	// Now is the clock. Tests replace it.
	Now func() time.Time
	// Timeout overrides the configured request timeout. It exists for tests
	// and embedders that need a deadline shorter than the 1s configuration
	// minimum.
	Timeout time.Duration
	// BoundWorkspace is the only workspace this process serves. Empty leaves
	// the credential's workspace in force, which is how the isolation tests
	// cover more than one workspace on one server.
	BoundWorkspace string
}

// Remote is the network-facing MCP endpoint. Every request is authenticated
// before the SDK handler sees it.
type Remote struct {
	cfg      config.MCPHTTP
	dev      bool
	verifier auth.BearerVerifier
	ready    func() bool
	log      *slog.Logger
	now      func() time.Time
	sdk      http.Handler

	hosts          map[string]struct{}
	origins        map[string]struct{}
	proxies        []netip.Prefix
	scheme         string
	limit          *limiter
	inflight       *gate
	maxBytes       int64
	timeout        time.Duration
	metaURL        string
	oauthMode      bool
	boundWorkspace string

	mu       sync.Mutex
	outcomes map[string]int64
}

// NewRemoteHandler validates the options and builds the endpoint. The
// configuration must already have passed config.MCPHTTP.Validate.
func NewRemoteHandler(opts RemoteOptions) (*Remote, error) {
	cfg := opts.Config
	if !cfg.Enabled {
		return nil, errors.New("remote mcp is not enabled")
	}
	if opts.Server == nil || opts.Verifier == nil {
		return nil, errors.New("remote mcp needs a server and a verifier")
	}
	if err := cfg.Validate(opts.Dev, ""); err != nil {
		return nil, err
	}
	public, err := url.Parse(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	r := &Remote{
		cfg: cfg, dev: opts.Dev, verifier: opts.Verifier, ready: opts.Ready, log: loggerOr(opts.Logger), now: opts.Now,
		scheme: public.Scheme, maxBytes: cfg.MaxBytes(), timeout: cfg.Timeout(), oauthMode: cfg.Auth.Mode == config.MCPAuthOAuth,
		hosts: map[string]struct{}{}, origins: map[string]struct{}{}, outcomes: map[string]int64{},
		metaURL:        strings.TrimRight(cfg.PublicURL, "/") + "/.well-known/oauth-protected-resource" + config.MCPResourcePath,
		boundWorkspace: opts.BoundWorkspace,
	}
	if r.now == nil {
		r.now = time.Now
	}
	for _, host := range cfg.Hosts() {
		r.hosts[r.normHost(host)] = struct{}{}
	}
	for _, origin := range cfg.AllowedOrigins {
		r.origins[strings.ToLower(origin)] = struct{}{}
	}
	if cfg.TLS.Mode == config.MCPTLSProxy {
		if r.proxies, err = cfg.TLS.TrustedProxyPrefixes(); err != nil {
			return nil, err
		}
	}
	if opts.Timeout > 0 {
		r.timeout = opts.Timeout
	}
	r.limit = newLimiter(cfg.CallsPerMinute(), r.now)
	r.inflight = newGate(cfg.ConcurrentCalls())
	r.sdk = sdkauth.RequireBearerToken(func(ctx context.Context, _ string, _ *http.Request) (*sdkauth.TokenInfo, error) {
		v, ok := ctx.Value(verifiedKey{}).(auth.Verified)
		if !ok {
			return nil, sdkauth.ErrInvalidToken
		}
		return tokenInfo(ctx, v), nil
	}, &sdkauth.RequireBearerTokenOptions{AllowMissingExpiration: true})(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return opts.Server },
		&mcp.StreamableHTTPOptions{
			// Stateless: no session exists, so none can be hijacked, shared or
			// left to expire. Every request carries its own credential.
			Stateless:    true,
			JSONResponse: true,
			// The Host allowlist below replaces the SDK's loopback-only check.
			DisableLocalhostProtection: true,
			MaxRequestBodyBytes:        r.maxBytes,
		}))
	return r, nil
}

type verifiedKey struct{}

// tokenInfo carries a credential the HTTP layer has already verified to the
// tool handlers. UserID names the principal for the SDK's own checks.
func tokenInfo(ctx context.Context, v auth.Verified) *sdkauth.TokenInfo {
	id := v.Principal.WorkspaceID + "/" + v.Principal.ActorID
	return &sdkauth.TokenInfo{Scopes: v.Scopes, Expiration: v.Expires, UserID: id,
		Extra: map[string]any{callerKey: v, requestCtxKey: ctx}}
}

// Handler serves POST /mcp.
func (r *Remote) Handler() http.Handler { return http.HandlerFunc(r.serve) }

// MetadataHandler serves the RFC 9728 protected resource metadata. It is
// public by design and carries no CORS header.
func (r *Remote) MetadataHandler() http.Handler { return http.HandlerFunc(r.metadata) }

// Status reports "enabled" when the endpoint can verify tokens and "degraded"
// when it cannot (for example the issuer's key set is not loaded). It never
// carries issuer or key detail.
func (r *Remote) Status() string {
	if r.ready != nil && !r.ready() {
		return "degraded"
	}
	return "enabled"
}

// Stats returns request counts by outcome. The outcomes are a fixed small set.
func (r *Remote) Stats() map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int64, len(r.outcomes))
	for k, v := range r.outcomes {
		out[k] = v
	}
	return out
}

func (r *Remote) count(outcome string) {
	r.mu.Lock()
	r.outcomes[outcome]++
	r.mu.Unlock()
}

type reqState struct {
	id       string
	outcome  string
	identity *auth.Verified
	rpc      string
	tool     string
}

func (r *Remote) serve(w http.ResponseWriter, req *http.Request) {
	start := r.now()
	st := &reqState{id: uuid.NewString(), outcome: "ok"}
	w.Header().Set("X-Request-Id", st.id)
	w.Header().Set("Cache-Control", "no-store")
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		r.count(st.outcome)
		attrs := []any{"request_id", st.id, "outcome", st.outcome, "status", rec.status, "http_method", req.Method, "ms", r.now().Sub(start).Milliseconds()}
		if st.identity != nil {
			attrs = append(attrs, "workspace", st.identity.Principal.WorkspaceID, "actor", st.identity.Principal.ActorID)
		}
		if st.rpc != "" {
			attrs = append(attrs, "rpc", st.rpc)
		}
		if st.tool != "" {
			attrs = append(attrs, "tool", st.tool)
		}
		if st.outcome == "ok" {
			r.log.Info("mcp request", attrs...)
		} else {
			r.log.Warn("mcp request", attrs...)
		}
	}()
	r.handle(rec, req, st)
}

func (r *Remote) handle(w *recorder, req *http.Request, st *reqState) {
	if !r.hostAllowed(req) {
		r.deny(w, st, http.StatusForbidden, "host", "forbidden", "the request was refused")
		return
	}
	if !r.originAllowed(req) {
		r.deny(w, st, http.StatusForbidden, "origin", "forbidden", "the request was refused")
		return
	}
	if !r.transportSecure(req) {
		r.deny(w, st, http.StatusForbidden, "transport", "forbidden", "the request was refused")
		return
	}
	verified, ok := r.authenticate(w, req, st)
	if !ok {
		return
	}
	st.identity = &verified
	if req.Method != http.MethodPost {
		// No standalone event stream and no session to delete: the endpoint is
		// request/response only (ADR 0007), so there is nothing to resume.
		w.Header().Set("Allow", http.MethodPost)
		r.deny(w, st, http.StatusMethodNotAllowed, "method", "method_not_allowed", "only POST is supported")
		return
	}
	if req.Header.Get("Mcp-Session-Id") != "" {
		// The server issues no session. A session id is not accepted as, or in
		// addition to, authentication.
		r.deny(w, st, http.StatusNotFound, "session", "session_not_found", "session not found")
		return
	}
	if mediaType(req.Header.Get("Content-Type")) != "application/json" {
		r.deny(w, st, http.StatusUnsupportedMediaType, "content_type", "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	if req.ContentLength > r.maxBytes {
		r.deny(w, st, http.StatusRequestEntityTooLarge, "too_large", "payload_too_large", "the request body is too large")
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), r.timeout)
	defer cancel()
	_ = http.NewResponseController(w).SetReadDeadline(r.now().Add(r.timeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, r.maxBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		r.deny(w, st, http.StatusRequestEntityTooLarge, "too_large", "payload_too_large", "the request body is too large")
		return
	case err != nil:
		r.deny(w, st, http.StatusBadRequest, "bad_request", "invalid_request", "the request body could not be read")
		return
	}
	call, err := inspect(body)
	if err != nil {
		r.deny(w, st, http.StatusBadRequest, "bad_request", "invalid_request", "the request is not a single JSON-RPC message")
		return
	}
	st.rpc, st.tool = call.method, call.tool
	if call.counted {
		key := rateKey(verified)
		if wait, ok := r.limit.allow(key); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			r.deny(w, st, http.StatusTooManyRequests, "rate_limited", "rate_limited", "the tool call quota is exhausted")
			return
		}
		release, ok := r.inflight.acquire(key)
		if !ok {
			w.Header().Set("Retry-After", "1")
			r.deny(w, st, http.StatusTooManyRequests, "busy", "too_many_requests", "too many calls in flight")
			return
		}
		defer release()
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req = req.WithContext(context.WithValue(ctx, verifiedKey{}, verified))
	// The SDK handler runs only here: after origin, host, transport, method,
	// authentication, quota and size checks.
	r.sdk.ServeHTTP(w, req)
	switch {
	case w.status == http.StatusRequestEntityTooLarge:
		st.outcome = "too_large"
	case w.status >= 500:
		st.outcome = "server_error"
	case w.status >= 400:
		st.outcome = "protocol_error"
	}
}

// InFlight is the number of tool calls currently running across all actors.
func (r *Remote) InFlight() int { return r.inflight.total() }

// authenticate verifies the bearer credential. A request without one, with an
// unacceptable one, or with one that grants no known scope never reaches the
// SDK.
func (r *Remote) authenticate(w *recorder, req *http.Request, st *reqState) (auth.Verified, bool) {
	fields := strings.Fields(req.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		r.challenge(w, st, "", "unauthenticated", "authentication required")
		return auth.Verified{}, false
	}
	verified, err := r.verifier.VerifyBearer(req.Context(), fields[1])
	switch {
	case errors.Is(err, auth.ErrAuthUnavailable):
		w.Header().Set("Retry-After", "5")
		r.deny(w, st, http.StatusServiceUnavailable, "auth_unavailable", "authorization_unavailable", "authorization is temporarily unavailable")
		return auth.Verified{}, false
	case err != nil:
		r.log.Debug("mcp token rejected", "request_id", st.id, "reason", auth.Reason(err))
		r.challenge(w, st, "invalid_token", "unauthenticated", "the access token was not accepted")
		return auth.Verified{}, false
	}
	if verified.Principal.WorkspaceID == "" || verified.Principal.Role != auth.RoleAgent {
		r.deny(w, st, http.StatusForbidden, "forbidden", "forbidden", "this credential may not use the MCP surface")
		return auth.Verified{}, false
	}
	if err := workspace.Allows(r.boundWorkspace, verified.Principal.WorkspaceID); err != nil {
		r.deny(w, st, http.StatusForbidden, "workspace_refused", "workspace_refused", "this process serves a different workspace")
		return auth.Verified{}, false
	}
	if len(verified.Scopes) == 0 {
		r.challenge(w, st, "insufficient_scope", "insufficient_scope", "the token grants no scope this service accepts")
		return auth.Verified{}, false
	}
	return verified, true
}

// challenge answers 401 (or 403 for a scope failure) with an RFC 6750 /
// RFC 9728 WWW-Authenticate header. Static development tokens get a plain
// Bearer challenge: they are not an OAuth profile and advertise no metadata.
func (r *Remote) challenge(w *recorder, st *reqState, errCode, code, message string) {
	params := []string{}
	if r.oauthMode {
		params = append(params, fmt.Sprintf("resource_metadata=%q", r.metaURL))
	}
	if errCode != "" {
		params = append(params, fmt.Sprintf("error=%q", errCode))
	}
	if r.oauthMode {
		params = append(params, fmt.Sprintf("scope=%q", strings.Join(config.MCPScopes(), " ")))
	}
	challenge := "Bearer"
	if len(params) > 0 {
		challenge += " " + strings.Join(params, ", ")
	}
	w.Header().Set("WWW-Authenticate", challenge)
	status := http.StatusUnauthorized
	if errCode == "insufficient_scope" {
		status = http.StatusForbidden
	}
	r.deny(w, st, status, code, code, message)
}

// deny writes the V2 error shape. The message is fixed text and never echoes
// input.
func (r *Remote) deny(w http.ResponseWriter, st *reqState, status int, outcome, code, message string) {
	st.outcome = outcome
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message, "error": message, "request_id": st.id})
}

func (r *Remote) metadata(w http.ResponseWriter, req *http.Request) {
	if !r.oauthMode || !r.hostAllowed(req) {
		http.NotFound(w, req)
		return
	}
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource":                 r.cfg.Resource(),
		"authorization_servers":    []string{r.cfg.Auth.Issuer},
		"scopes_supported":         config.MCPScopes(),
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Agent Knowledge Factory",
	})
}

func (r *Remote) hostAllowed(req *http.Request) bool {
	_, ok := r.hosts[r.normHost(req.Host)]
	return ok
}

// normHost lowercases a Host value and drops the default port of the public
// scheme so "example.com" and "example.com:443" compare equal.
func (r *Remote) normHost(host string) string {
	host = strings.ToLower(host)
	if r.scheme == "https" {
		return strings.TrimSuffix(host, ":443")
	}
	return strings.TrimSuffix(host, ":80")
}

// originAllowed applies the MCP DNS-rebinding rule: a request that carries an
// Origin must carry an allowlisted one. A request with no Origin is not from a
// browser and is allowed. Loopback origins are accepted only under AKF_DEV=1.
func (r *Remote) originAllowed(req *http.Request) bool {
	origins := req.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	origin := strings.ToLower(origins[0])
	if _, ok := r.origins[origin]; ok {
		return true
	}
	if !r.dev {
		return false
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Path == "" && isLoopback(u.Hostname())
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// transportSecure requires TLS. Behind a reverse proxy the connection must come
// from a configured proxy, and only then is X-Forwarded-Proto believed.
func (r *Remote) transportSecure(req *http.Request) bool {
	switch r.cfg.TLS.Mode {
	case config.MCPTLSServer:
		return req.TLS != nil
	case config.MCPTLSProxy:
		if req.TLS != nil {
			return true
		}
		host, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil {
			return false
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return false
		}
		addr = addr.Unmap()
		trusted := false
		for _, prefix := range r.proxies {
			trusted = trusted || prefix.Contains(addr)
		}
		protos := req.Header.Values("X-Forwarded-Proto")
		return trusted && len(protos) == 1 && strings.EqualFold(strings.TrimSpace(protos[0]), "https")
	}
	// No TLS configured is accepted only for loopback development, which
	// config validation already restricted.
	return r.dev
}

func mediaType(v string) string {
	mt, _, _ := strings.Cut(v, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

func rateKey(v auth.Verified) string {
	actor := v.Principal.ActorID
	if actor == "" {
		actor = "role:" + v.Principal.Role
	}
	return v.Principal.WorkspaceID + "/" + actor
}

// callInfo is what the quota needs to know about one JSON-RPC message.
type callInfo struct {
	method  string
	tool    string
	counted bool
}

// cheap methods do no retrieval, storage or write work. Anything else, and
// anything that cannot be understood, counts against the quota: the quota
// never depends on this parser agreeing with the SDK's.
var cheapMethods = map[string]bool{
	"initialize": true, "notifications/initialized": true, "notifications/cancelled": true, "ping": true,
	"tools/list": true, "resources/templates/list": true, "resources/list": true, "server/discover": true,
}

func inspect(body []byte) (callInfo, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return callInfo{}, errors.New("not a single message")
	}
	// encoding/json matches keys case-insensitively and keeps the last
	// duplicate; the SDK is case-sensitive. A body where the two could differ
	// for a key that decides routing or quota is refused, not parsed twice.
	top, err := strictObject(trimmed, "method", "params", "id")
	if err != nil {
		return callInfo{}, err
	}
	var method, tool string
	if raw, ok := top["method"]; ok {
		if err := json.Unmarshal(raw, &method); err != nil {
			return callInfo{}, err
		}
	}
	info := callInfo{method: boundedLabel(method), counted: !cheapMethods[method]}
	if method == "tools/call" {
		params, err := strictObject(top["params"], "name")
		if err != nil {
			return callInfo{}, err
		}
		if raw, ok := params["name"]; ok {
			if err := json.Unmarshal(raw, &tool); err != nil {
				return callInfo{}, err
			}
		}
		info.tool = boundedLabel(tool)
	}
	return info, nil
}

// strictObject decodes one JSON object and refuses it when a guarded key
// appears more than once or in a case variant ("Method"). It returns the
// members by exact key.
func strictObject(raw []byte, guarded ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	members := map[string]json.RawMessage{}
	seen := map[string]int{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		for _, g := range guarded {
			if strings.EqualFold(key, g) {
				if seen[g]++; seen[g] > 1 || key != g {
					return nil, errors.New("duplicate or case-variant key")
				}
			}
		}
		members[key] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return members, nil
}

func boundedLabel(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

// recorder captures the status for the request log.
type recorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// limiter is a per-key token bucket of n tokens per minute. The clock is
// injected so tests need no sleeping.
type limiter struct {
	perMinute int
	now       func() time.Time
	mu        sync.Mutex
	buckets   map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newLimiter(perMinute int, now func() time.Time) *limiter {
	return &limiter{perMinute: perMinute, now: now, buckets: map[string]*bucket{}}
}

// allow takes one token. When there is none it reports how long until one.
func (l *limiter) allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(l.perMinute), at: now}
		l.buckets[key] = b
	}
	rate := float64(l.perMinute) / 60.0
	b.tokens = min(float64(l.perMinute), b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / rate * float64(time.Second)), false
	}
	b.tokens--
	return 0, true
}

// gate bounds in-flight calls per key. A call that would exceed the bound is
// refused, never queued.
type gate struct {
	max int
	mu  sync.Mutex
	n   map[string]int
}

func newGate(max int) *gate { return &gate{max: max, n: map[string]int{}} }

func (g *gate) total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, v := range g.n {
		n += v
	}
	return n
}

func (g *gate) acquire(key string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n[key] >= g.max {
		return nil, false
	}
	g.n[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.n[key]--; g.n[key] <= 0 {
				delete(g.n, key)
			}
		})
	}, true
}
