// Package slack reads allowlisted Slack messages. It never writes.
package slack

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// Message is a pinned snapshot. Text is wrapped as untrusted evidence.
type Message struct {
	Channel  string
	TS       string
	Text     string
	Revision string
}

// Options configure a pinned single-message read.
type Options struct {
	BaseURL       string
	Token         string
	Hosts         []string
	MaxBytes      int
	Budget        ingestion.Budget
	AllowLoopback bool
}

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
	return Message{Channel: channel, TS: m.TS, Revision: m.TS, Text: curator.Untrusted(m.Text)}, nil
}

// Fetch reads one message timestamp from an allowlisted Slack host. The
// httpClient argument is ignored: every request uses the vetted transport.
func Fetch(ctx context.Context, baseURL, token, channel, ts string, allowHosts []string, _ *http.Client) (Message, error) {
	return FetchWith(ctx, Options{BaseURL: baseURL, Token: token, Hosts: allowHosts, AllowLoopback: loopbackBase(baseURL)}, channel, ts)
}

func loopbackBase(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}
