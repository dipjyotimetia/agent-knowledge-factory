// Package notion reads allowlisted Notion pages. It never writes.
package notion

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// PinnedRequests is the page object plus the first block-children page.
// Further pages and nested blocks reserve the same budget when requested.
func (c *Connector) PinnedRequests() int { return 2 }

// FetchPinned reads the source's first root page through the hardened
// transport, for an investigation of a pinned source. Every request reserves
// the budget first. The evidence id is the source id, the location
// notion://<page id> and the version the page's last-edited time. The body is
// byte for byte what sync stores; the prompt wraps it as untrusted.
func (c *Connector) FetchPinned(ctx context.Context) ([]akfsource.Pinned, error) {
	pageID := c.cfg.Roots[0]
	if !pageIDPattern.MatchString(pageID) {
		return nil, ingestion.ErrNotAllowlisted
	}
	p, err := c.readPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	body, err := c.pageBody(ctx, pageID)
	if err != nil {
		return nil, err
	}
	id := p.ID
	if id == "" {
		id = pageID
	}
	clean, _, _, err := ingestion.Sanitize([]byte(body), c.cfg.MaxBytes)
	if err != nil {
		return nil, err
	}
	return []akfsource.Pinned{{
		ID: c.cfg.SourceID, Location: "notion://" + id, Version: p.Edited,
		Digest: ingestion.DigestOf(clean), Classification: c.cfg.Classification, Content: clean,
	}}, nil
}

var _ akfsource.PinnedFetcher = (*Connector)(nil)
