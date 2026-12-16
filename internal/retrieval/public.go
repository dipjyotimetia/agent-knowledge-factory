package retrieval

import (
	"context"
	"errors"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// Public is the retrieval capability of an agent-facing surface: the HTTP API
// and the MCP server hold a *Public and nothing else. It can read only the
// active release of the workspace its caller was authenticated for. It has no
// method that accepts a candidate, a release or a revision to read, and no
// way to obtain an EvaluationSource, so a public surface cannot hold the
// candidate-reader capability (the capability split).
type Public struct {
	svc    *index.Service
	engine Engine
}

// NewPublic binds the engine to the index service it reads.
func NewPublic(svc *index.Service, engine Engine) *Public {
	return &Public{svc: svc, engine: engine}
}

// WarningNoRelease is the warning of a read from a workspace that has no
// active release: nothing has been published yet, so an empty answer says
// nothing about whether the knowledge exists.
const WarningNoRelease = "no-active-release"

// Search is knowledge_search.
func (p *Public) Search(ctx context.Context, workspace string, req SearchRequest) (SearchResponse, error) {
	resp, err := p.engine.Search(ctx, PublishedSource(p.svc, workspace), req)
	if err == nil && resp.ReleaseSHA == "" {
		resp.Warnings = append(resp.Warnings, WarningNoRelease)
	}
	return resp, err
}

// Context is knowledge_context.
func (p *Public) Context(ctx context.Context, workspace string, req ContextRequest) (ContextBundle, error) {
	bundle, err := p.engine.Context(ctx, PublishedSource(p.svc, workspace), req)
	if err == nil && bundle.ReleaseSHA == "" {
		bundle.Warnings = append(bundle.Warnings, WarningNoRelease)
	}
	return bundle, err
}

// Mode reports the configured ranking mode and its identity.
func (p *Public) Mode() (Mode, string) { return p.engine.config().Mode, p.engine.config().ID() }

// Failure is the stable, safe description of a retrieval error.
type Failure struct {
	Status  int
	Code    string
	Message string
}

// Classify maps a retrieval error to an HTTP status, a stable machine code and
// a message that holds no query text, path or provider output. ok is false for
// an error that is not a retrieval failure.
func Classify(err error) (Failure, bool) {
	var invalid *InvalidError
	switch {
	case errors.Is(err, index.ErrInvalidQuery):
		return Failure{http.StatusBadRequest, "invalid_request", "query is required and at most 200 characters"}, true
	case errors.As(err, &invalid):
		return Failure{http.StatusBadRequest, "invalid_request", "invalid " + invalid.Field}, true
	case errors.Is(err, index.ErrRevisionChanged):
		return Failure{http.StatusConflict, "revision_changed", "the active release changed: restart the session"}, true
	case errors.Is(err, index.ErrNotFound):
		return Failure{http.StatusNotFound, "not_found", "knowledge item not found"}, true
	case errors.Is(err, index.ErrUnavailable):
		return Failure{http.StatusServiceUnavailable, "retrieval_unavailable", "retrieval is unavailable"}, true
	case errors.Is(err, ErrVectorUnavailable):
		return Failure{http.StatusServiceUnavailable, "vector_unavailable", "vector retrieval is unavailable"}, true
	}
	return Failure{}, false
}
