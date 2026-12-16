// Package safehttp is the only outbound HTTP path of the source connectors
// (source connectors). It enforces, in one place:
//
//   - https to an allowlisted host and port, with an optional path scope, no
//     credentials in the URL, and no redirect to another origin;
//   - connection only to vetted addresses: every address a name resolves to
//     must be public, and the connection goes to the vetted address itself, so
//     a rebinding DNS answer cannot redirect the request (loopback is accepted
//     only for an explicit dev or test fixture; link-local and metadata
//     addresses never are);
//   - a budget reservation before every request, including retries, pages and
//     redirects;
//   - a hard cap on the response body, no decompression, a timeout and no
//     proxy from the environment;
//   - bounded backoff that respects Retry-After; and
//   - errors that never contain the token or the query string.
package safehttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Errors. Their text is safe to log.
var (
	// ErrNotAllowed means policy refused the URL, redirect or address.
	ErrNotAllowed = errors.New("request not allowed by source transport policy")
	// ErrTooLarge means the response exceeded the byte cap.
	ErrTooLarge = errors.New("source response exceeds the byte limit")
)

// ListingMaxBytes caps a provider listing or metadata response (a Git tree,
// a compare, a Graph delta page). Listings grow with the size of the
// repository or library, not with one document, so they get their own fixed
// bound instead of the per-document cap. A connector reads document content
// with a client capped at the per-document limit.
const ListingMaxBytes = 8 << 20

// RateLimitError is returned when the provider kept asking to slow down after
// the bounded number of retries.
type RateLimitError struct{ RetryAfter time.Duration }

// Error implements error.
// The text stays fixed apart from the wait, so it carries no URL or token.
func (e *RateLimitError) Error() string {
	msg := "source provider rate limit"
	if e.RetryAfter > 0 {
		msg += " (retry after " + e.RetryAfter.Round(time.Second).String() + ")"
	}
	return msg + "; a source without credential_ref uses the provider's anonymous limit, so set credential_ref to a read-only token"
}

// TransportError wraps a network failure without the URL, so it carries no
// query string or token.
type TransportError struct{ Reason string }

// Error implements error. It holds only the fixed reason.
func (e *TransportError) Error() string { return "source request failed: " + e.Reason }

// NewTransportError classifies a network failure of a caller that drives its
// own requests through HTTPClient. The result keeps only a fixed reason
// (timeout, tls or network), never the URL, query or token of err.
func NewTransportError(err error) *TransportError { return &TransportError{Reason: reason(err)} }

// Budget reserves one unit before every request attempt.
type Budget interface {
	Reserve(ctx context.Context) error
}

// Resolver looks up addresses. Tests replace it.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Policy is the full scope of one client.
type Policy struct {
	// Hosts are the allowed "host" or "host:port" values. A host without a
	// port allows the scheme's default port only.
	Hosts []string
	// PathPrefixes, when set, restrict the request path.
	PathPrefixes []string
	// AllowLoopback permits plain http and loopback addresses. It exists for
	// local fixtures and tests and is never set by production configuration.
	AllowLoopback bool
	MaxBytes      int64
	Timeout       time.Duration
	MaxRetries    int
	MaxBackoff    time.Duration
	MaxRedirects  int
	Budget        Budget
	Sleep         func(context.Context, time.Duration) error
	Resolver      Resolver
}

// Client performs policy-checked GETs.
type Client struct {
	p    Policy
	http *http.Client
}

// Request is one GET. Bearer, when set, is sent only to the origin of URL.
type Request struct {
	URL    *url.URL
	Bearer string
	Header http.Header
}

// Response is a fully read, size-capped response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// New builds a client from a policy.
func New(p Policy) *Client {
	if p.MaxBytes <= 0 {
		p.MaxBytes = 1 << 20
	}
	if p.Timeout <= 0 {
		p.Timeout = 15 * time.Second
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = 5 * time.Second
	}
	if p.MaxRetries < 0 {
		p.MaxRetries = 0
	}
	if p.MaxRedirects < 0 {
		p.MaxRedirects = 0
	}
	if p.Sleep == nil {
		p.Sleep = sleep
	}
	if p.Resolver == nil {
		p.Resolver = net.DefaultResolver
	}
	c := &Client{p: p}
	c.http = &http.Client{
		Timeout:       p.Timeout,
		Transport:     c.transport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c
}

func (c *Client) transport() *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            c.dial,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           4,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  c.p.Timeout,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

// HTTPClient returns a net/http client with the same address vetting and a
// same-origin-only redirect rule, for a caller that drives its own requests.
// Each redirect hop reserves the budget. Size caps are the caller's job.
func (c *Client) HTTPClient() *http.Client {
	return &http.Client{
		Timeout:   c.p.Timeout,
		Transport: c.transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > c.p.MaxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrNotAllowed)
			}
			if _, err := c.Vet(req.URL); err != nil {
				return err
			}
			if !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: redirect to another origin", ErrNotAllowed)
			}
			if c.p.Budget != nil {
				if err := c.p.Budget.Reserve(req.Context()); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// Vet checks a URL against the policy and returns a cleaned copy.
func (c *Client) Vet(u *url.URL) (*url.URL, error) {
	if u == nil || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%w: malformed url", ErrNotAllowed)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: credentials in url", ErrNotAllowed)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("%w: empty host", ErrNotAllowed)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !c.p.AllowLoopback || !loopbackName(host) {
			return nil, fmt.Errorf("%w: https is required", ErrNotAllowed)
		}
	default:
		return nil, fmt.Errorf("%w: scheme", ErrNotAllowed)
	}
	if !c.hostAllowed(u) {
		return nil, fmt.Errorf("%w: host is not allowlisted", ErrNotAllowed)
	}
	if strings.Contains(strings.ToLower(u.EscapedPath()), "%2e%2e") || hasDotDot(u.Path) {
		return nil, fmt.Errorf("%w: path traversal", ErrNotAllowed)
	}
	if !(akfsource.Allowlist{PathPrefixes: c.p.PathPrefixes}).AllowsPath(u.Path) {
		return nil, fmt.Errorf("%w: path is outside the source scope", ErrNotAllowed)
	}
	clean := *u
	clean.Fragment = ""
	return &clean, nil
}

func (c *Client) hostAllowed(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return akfsource.Allowlist{Hosts: c.p.Hosts}.AllowsHost(host, port, u.Scheme)
}

// Do performs a GET and returns the full capped body. Redirects are followed
// only within the origin of the first URL, and every hop is vetted and
// reserved against the budget.
func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	u, err := c.Vet(req.URL)
	if err != nil {
		return nil, err
	}
	first := *u
	hops, retries := 0, 0
	for {
		target := u
		resp, err := c.exchange(ctx, &retries, func() (*http.Request, error) {
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
			if err != nil {
				return nil, err
			}
			setHeaders(httpReq, req, sameOrigin(&first, target))
			return httpReq, nil
		})
		if err != nil {
			return nil, err
		}
		switch resp.Status {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			if hops >= c.p.MaxRedirects {
				return nil, fmt.Errorf("%w: redirects are not followed", ErrNotAllowed)
			}
			next, err := u.Parse(resp.Header.Get("Location"))
			if err != nil {
				return nil, fmt.Errorf("%w: bad redirect", ErrNotAllowed)
			}
			if next, err = c.Vet(next); err != nil {
				return nil, err
			}
			if !sameOrigin(&first, next) {
				return nil, fmt.Errorf("%w: redirect to another origin", ErrNotAllowed)
			}
			hops++
			u = next
			continue
		}
		return resp, nil
	}
}

// Post sends one body to an allowlisted URL. Redirects are not followed, so a
// token request cannot be steered onto another host. The body is never copied
// into an error. Retries are limited to the same bounded backoff as GET.
// Header and Bearer are sent under the same rules as Do.
func (c *Client) Post(ctx context.Context, req Request, payload []byte, contentType string) (*Response, error) {
	if len(payload) > 32<<10 {
		return nil, fmt.Errorf("%w: request body", ErrNotAllowed)
	}
	u, err := c.Vet(req.URL)
	if err != nil {
		return nil, err
	}
	retries := 0
	return c.exchange(ctx, &retries, func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		setHeaders(httpReq, req, true)
		if contentType != "" {
			httpReq.Header.Set("Content-Type", contentType)
		}
		return httpReq, nil
	})
}

// setHeaders copies the caller's headers, except Authorization and Cookie,
// sets the bearer token when withBearer, and refuses compressed bodies.
func setHeaders(httpReq *http.Request, req Request, withBearer bool) {
	for k, vs := range req.Header {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
			continue
		}
		httpReq.Header[k] = append([]string(nil), vs...)
	}
	if req.Bearer != "" && withBearer {
		httpReq.Header.Set("Authorization", "Bearer "+req.Bearer)
	}
	httpReq.Header.Set("Accept-Encoding", "identity")
}

// exchange sends one request built by build, retrying in place. Every
// attempt reserves the budget first. A transient transport failure and a
// 429 or 503 are retried with bounded backoff while *retries is below
// MaxRetries; *retries is shared by the hops of one Do so a redirect does not
// reset the bound. A 429 that outlasts the retries is a RateLimitError; a 503
// is returned as the response. Any other status is returned with its capped
// body, redirects included: following them is the caller's decision.
func (c *Client) exchange(ctx context.Context, retries *int, build func() (*http.Request, error)) (*Response, error) {
	for {
		if c.p.Budget != nil {
			if err := c.p.Budget.Reserve(ctx); err != nil {
				return nil, err
			}
		}
		httpReq, err := build()
		if err != nil {
			return nil, &TransportError{Reason: "invalid request"}
		}
		resp, err := c.http.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrNotAllowed) {
				return nil, fmt.Errorf("%w: address", ErrNotAllowed)
			}
			if Transient(err) && *retries < c.p.MaxRetries {
				*retries++
				if err := c.p.Sleep(ctx, akfsource.BackoffDelay(*retries, c.p.MaxBackoff)); err != nil {
					return nil, err
				}
				continue
			}
			return nil, &TransportError{Reason: reason(err)}
		}
		body, readErr := c.readCapped(resp)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			wait := akfsource.CapWait(RetryAfter(resp.Header), c.p.MaxBackoff)
			if *retries >= c.p.MaxRetries {
				if resp.StatusCode == http.StatusTooManyRequests {
					return nil, &RateLimitError{RetryAfter: wait}
				}
				return &Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: body}, nil
			}
			*retries++
			if err := c.p.Sleep(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}
		return &Response{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: body}, nil
	}
}

func (c *Client) readCapped(resp *http.Response) ([]byte, error) {
	return ReadCapped(resp, c.p.MaxBytes)
}

// ReadCapped reads a response body of at most limit bytes. A larger body,
// declared or actual, is ErrTooLarge. A read failure is a TransportError, so
// it carries no URL. It does not close the body. It is for a caller that
// drives its own requests through HTTPClient.
func ReadCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, ErrTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &TransportError{Reason: "read failed"}
	}
	if int64(len(body)) > limit {
		return nil, ErrTooLarge
	}
	return body, nil
}

// dial connects only to vetted addresses and dials the vetted address itself.
func (c *Client) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: address", ErrNotAllowed)
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip.Unmap()}
	} else {
		found, err := c.p.Resolver.LookupIPAddr(ctx, host)
		if err != nil || len(found) == 0 {
			return nil, &TransportError{Reason: "name resolution failed"}
		}
		for _, f := range found {
			ip, ok := netip.AddrFromSlice(f.IP)
			if !ok {
				return nil, fmt.Errorf("%w: address", ErrNotAllowed)
			}
			ips = append(ips, ip.Unmap())
		}
	}
	for _, ip := range ips {
		if blocked(ip, c.p.AllowLoopback) {
			return nil, fmt.Errorf("%w: address", ErrNotAllowed)
		}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var last error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("0.0.0.0/8"), // "this network", not only 0.0.0.0
	netip.MustParsePrefix("2002::/16"), // 6to4 embeds an arbitrary IPv4
	netip.MustParsePrefix("2001::/32"), // Teredo embeds an arbitrary IPv4
	netip.MustParsePrefix("fec0::/10"), // deprecated site-local
}

// blocked reports whether an address is never a legitimate source endpoint.
func blocked(ip netip.Addr, allowLoopback bool) bool {
	if ip.IsLoopback() {
		return !allowLoopback
	}
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Blocked is the address policy, exported for tests and for callers that
// vet a literal address.
func Blocked(ip netip.Addr, allowLoopback bool) bool { return blocked(ip.Unmap(), allowLoopback) }

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host)
}

func loopbackName(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func hasDotDot(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}

// Transient reports whether a transport error is worth one more attempt: a
// timeout, a connection reset by the peer, or a connection closed before the
// response was complete. It inspects the error chain, never its text.
func Transient(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func reason(err error) string {
	var (
		ne         net.Error
		verify     *tls.CertificateVerificationError
		unknownCA  x509.UnknownAuthorityError
		hostname   x509.HostnameError
		invalid    x509.CertificateInvalidError
		record     tls.RecordHeaderError
		alert      tls.AlertError
		echRejects *tls.ECHRejectionError
	)
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.As(err, &verify), errors.As(err, &unknownCA), errors.As(err, &hostname), errors.As(err, &invalid),
		errors.As(err, &record), errors.As(err, &alert), errors.As(err, &echRejects):
		return "tls"
	}
	return "network"
}

// maxRetryAfter bounds a parsed Retry-After before it becomes a Duration, so
// a huge value cannot overflow into a negative wait. Callers cap the wait
// far below this.
const maxRetryAfter = 24 * time.Hour

// RetryAfter parses a Retry-After header given as delta-seconds or an HTTP
// date. A missing or malformed header is one second. The result is never
// negative and never above a day; callers cap it further.
func RetryAfter(h http.Header) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return time.Second
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Duration(min(max(n, 0), int64(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return time.Second
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
