// Package notion reads allowlisted Notion pages. It never writes.
package notion

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// Page is a pinned snapshot. Body is wrapped as untrusted evidence.
type Page struct {
	ID       string
	Title    string
	Revision string
	Body     string
}

// Options configure a pinned single-page read.
type Options struct {
	BaseURL       string
	Token         string
	Hosts         []string
	MaxBytes      int
	Budget        ingestion.Budget
	AllowLoopback bool
}

// FetchWith reads one configured page through the hardened transport. Every
// request reserves the budget first.
func FetchWith(ctx context.Context, opts Options, pageID string) (Page, error) {
	c, err := NewConnector(ConnectorConfig{BaseURL: opts.BaseURL, Token: opts.Token, Hosts: opts.Hosts, Roots: []string{pageID},
		MaxBytes: opts.MaxBytes, Budget: opts.Budget, AllowLoopback: opts.AllowLoopback})
	if err != nil {
		return Page{}, err
	}
	if !pageIDPattern.MatchString(pageID) {
		return Page{}, ingestion.ErrNotAllowlisted
	}
	p, err := c.readPage(ctx, pageID)
	if err != nil {
		return Page{}, err
	}
	body, err := c.pageBody(ctx, pageID)
	if err != nil {
		return Page{}, err
	}
	title := p.title
	if title == "" {
		title = pageID
	}
	id := p.ID
	if id == "" {
		id = pageID
	}
	return Page{ID: id, Title: title, Revision: p.Edited, Body: curator.Untrusted(body)}, nil
}

// Fetch reads pageID from an allowlisted Notion host. The httpClient argument
// is ignored: every request uses the vetted transport. Loopback is accepted
// only when the base URL itself is loopback, which only a local fixture uses.
func Fetch(ctx context.Context, baseURL, token, pageID string, allowHosts []string, _ *http.Client) (Page, error) {
	return FetchWith(ctx, Options{BaseURL: baseURL, Token: token, Hosts: allowHosts, AllowLoopback: loopbackBase(baseURL)}, pageID)
}

func loopbackBase(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}
