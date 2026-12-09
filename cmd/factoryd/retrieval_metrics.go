package main

import (
	"context"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// The list routes find their capability by type assertion, so a wrapper that
// dropped List (or a gap service without ListForAgent) would still compile and
// answer "not configured" at run time. These assertions make it a build error.
var (
	_ api.Retrieval       = (*timedRetrieval)(nil)
	_ api.Lister          = (*timedRetrieval)(nil)
	_ mcpserver.Retrieval = (*timedRetrieval)(nil)
	_ mcpserver.Lister    = (*timedRetrieval)(nil)
	_ mcpserver.Reporter  = (*gaps.Service)(nil)
	_ mcpserver.GapLister = (*gaps.Service)(nil)
)

// timedRetrieval records the duration of knowledge.search and
// knowledge.context by the configured ranking mode. The labels are the mode,
// the operation and the result: the query, the workspace and the caller are
// never recorded.
type timedRetrieval struct {
	inner *retrieval.Public
	mode  string
}

func instrumentRetrieval(p *retrieval.Public) *timedRetrieval {
	if p == nil {
		return nil
	}
	mode, _ := p.Mode()
	return &timedRetrieval{inner: p, mode: string(mode)}
}

func (t *timedRetrieval) observe(op string, start time.Time, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	telemetry.RetrievalSeconds.Observe(time.Since(start).Seconds(), t.mode, op, result)
}

func (t *timedRetrieval) Search(ctx context.Context, workspace string, req retrieval.SearchRequest) (retrieval.SearchResponse, error) {
	start := time.Now()
	resp, err := t.inner.Search(ctx, workspace, req)
	t.observe("search", start, err)
	return resp, err
}

func (t *timedRetrieval) Context(ctx context.Context, workspace string, req retrieval.ContextRequest) (retrieval.ContextBundle, error) {
	start := time.Now()
	bundle, err := t.inner.Context(ctx, workspace, req)
	t.observe("context", start, err)
	return bundle, err
}

// List is knowledge.list. It reads metadata only and is not timed by mode:
// ranking does not apply to it.
func (t *timedRetrieval) List(ctx context.Context, workspace string, req retrieval.ListRequest) (retrieval.ListResponse, error) {
	return t.inner.List(ctx, workspace, req)
}
