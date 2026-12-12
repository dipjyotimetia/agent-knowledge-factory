// Package slack reads allowlisted Slack messages. It never writes.
package slack

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// PinnedRequests is the one history read of the pinned message.
func (c *Connector) PinnedRequests() int { return 1 }

// FetchPinned reads the source's first configured message through the
// hardened transport, for an investigation of a pinned source. The evidence
// id is the source id, the location slack://<channel>/<ts> and the version
// the same edited-or-posted timestamp sync stores, so the unique key
// (location, revision) never maps to two digests. The prompt wraps the text
// as untrusted when it is shown to a model.
func (c *Connector) FetchPinned(ctx context.Context) ([]akfsource.Pinned, error) {
	if len(c.cfg.Messages) == 0 {
		return nil, fmt.Errorf("%w: no message timestamp", ingestion.ErrNotAllowlisted)
	}
	m, err := c.readMessage(ctx, c.cfg.Messages[0])
	if err != nil {
		return nil, err
	}
	clean, _, _, err := ingestion.Sanitize([]byte(m.Text), c.cfg.MaxBytes)
	if err != nil {
		return nil, err
	}
	return []akfsource.Pinned{{
		ID: c.cfg.SourceID, Location: c.location(m.TS), Version: m.Version(),
		Digest: ingestion.DigestOf(clean), Classification: c.cfg.Classification, Content: clean,
	}}, nil
}

var _ akfsource.PinnedFetcher = (*Connector)(nil)
