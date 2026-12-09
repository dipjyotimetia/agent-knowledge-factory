// Package notion reads allowlisted Notion pages. It never writes.
package notion

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// Page is a pinned snapshot. Body is the sanitised page text, byte for byte what sync stores.
type Page struct {
	ID       string
	Title    string
	Revision string
	Body     string
}

// Options configure a pinned single-page read.
type Options struct {
	BaseURL       string
	Token         string `json:"-"`
	Hosts         []string
	MaxBytes      int
	Budget        ingestion.Budget
	AllowLoopback bool
}

// String implements fmt.Stringer without the token.
func (c Options) String() string { return ingestion.Redacted("notion.Options", "", c.Token) }

// GoString implements fmt.GoStringer without the token.
func (c Options) GoString() string { return c.String() }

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
	// Same bytes as the sync path. The prompt wraps the body as untrusted.
	clean, _, _, err := ingestion.Sanitize([]byte(body), opts.MaxBytes)
	if err != nil {
		return Page{}, err
	}
	return Page{ID: id, Title: title, Revision: p.Edited, Body: string(clean)}, nil
}
