// Package slack reads allowlisted Slack messages. It never writes.
package slack

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// Message is a pinned snapshot. Text is the sanitised message body.
type Message struct {
	Channel  string
	TS       string
	Text     string
	Revision string
}

// Options configure a pinned single-message read.
type Options struct {
	BaseURL       string
	Token         string `json:"-"`
	Hosts         []string
	MaxBytes      int
	Budget        ingestion.Budget
	AllowLoopback bool
}

// String implements fmt.Stringer without the token.
func (c Options) String() string { return ingestion.Redacted("slack.Options", "", c.Token) }

// GoString implements fmt.GoStringer without the token.
func (c Options) GoString() string { return c.String() }

// FetchWith reads one message through the hardened transport.
func FetchWith(ctx context.Context, opts Options, channel, ts string) (Message, error) {
	c, err := NewConnector(ConnectorConfig{BaseURL: opts.BaseURL, Token: opts.Token, Hosts: opts.Hosts, Channel: channel,
		MaxBytes: opts.MaxBytes, Budget: opts.Budget, AllowLoopback: opts.AllowLoopback})
	if err != nil {
		return Message{}, err
	}
	m, err := c.readMessage(ctx, ts)
	if err != nil {
		return Message{}, err
	}
	// Same bytes and version as the sync path, so the unique key
	// (location, revision) never maps to two digests. The prompt wraps the
	// text as untrusted when it is shown to a model.
	clean, _, _, err := ingestion.Sanitize([]byte(m.Text), opts.MaxBytes)
	if err != nil {
		return Message{}, err
	}
	return Message{Channel: channel, TS: m.TS, Revision: m.Version(), Text: string(clean)}, nil
}
