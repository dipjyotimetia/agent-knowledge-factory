package retrieval

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// Source is what the engine reads. The two implementations differ only in what
// they may see: PublishedSource sees the active release, EvaluationSource sees
// the one candidate or release it was bound to. Neither accepts a workspace,
// candidate or revision from a request.
type Source interface {
	// Items is the whole-item full-text search used by the lexical mode.
	Items(ctx context.Context, query string, f index.Filter, limit int, session string) ([]index.Hit, index.ReleaseInfo, error)
	Sections(ctx context.Context, q index.SectionQuery, session string) (index.SectionPool, error)
	Vectors(ctx context.Context, q index.SectionQuery, spec index.EmbeddingSpec, scanCap int, session string) (index.VectorPool, error)
	Pending(ctx context.Context, spec index.EmbeddingSpec, after string, limit int) ([]index.PendingSection, error)
	Store(ctx context.Context, spec index.EmbeddingSpec, rows []index.EmbeddingRow) error
	PolicyVersion() string
	// Record notes a read (operation, query, count and returned URIs) in the
	// workspace query log. Evaluation sources record nothing.
	Record(ctx context.Context, rl index.ReadLog) error
}

// ErrSessionNotAllowed is returned when an evaluation source is given a
// release session. Sessions are a public-reader concept: they pin an agent to
// the active release and nothing else.
var ErrSessionNotAllowed = errors.New("release sessions apply to published reads only")

type publishedSource struct {
	reader    index.PublishedReader
	workspace string
	policy    string
}

// PublishedSource reads the active release of one workspace. It is the only
// Source an agent-facing surface can build: the published reader has no
// candidate or historical capability to hand over.
func PublishedSource(svc *index.Service, workspace string) Source {
	return publishedSource{reader: svc.Published(), workspace: workspace, policy: svc.PolicyVersion()}
}

func (p publishedSource) Items(ctx context.Context, query string, f index.Filter, limit int, session string) ([]index.Hit, index.ReleaseInfo, error) {
	return p.reader.SearchFiltered(ctx, p.workspace, query, f, limit, session)
}

func (p publishedSource) Sections(ctx context.Context, q index.SectionQuery, session string) (index.SectionPool, error) {
	return p.reader.SectionPool(ctx, p.workspace, session, q)
}

func (p publishedSource) Vectors(ctx context.Context, q index.SectionQuery, spec index.EmbeddingSpec, scanCap int, session string) (index.VectorPool, error) {
	return p.reader.VectorPool(ctx, p.workspace, session, q, spec, scanCap)
}

func (p publishedSource) Pending(ctx context.Context, spec index.EmbeddingSpec, after string, limit int) ([]index.PendingSection, error) {
	return p.reader.PendingEmbeddings(ctx, p.workspace, spec, after, limit)
}

func (p publishedSource) Store(ctx context.Context, spec index.EmbeddingSpec, rows []index.EmbeddingRow) error {
	return p.reader.StoreEmbeddings(ctx, p.workspace, spec, rows)
}

func (p publishedSource) PolicyVersion() string { return p.policy }

func (p publishedSource) Record(ctx context.Context, rl index.ReadLog) error {
	return p.reader.LogQuery(ctx, p.workspace, rl)
}

type evaluationSource struct {
	reader index.EvaluationReader
}

// EvaluationSource reads the private candidate or pinned release the reader
// was bound to. Only code that staged a candidate or pinned a baseline holds
// an index.EvaluationReader; an HTTP or MCP surface never does.
func EvaluationSource(r index.EvaluationReader) Source { return evaluationSource{reader: r} }

func (e evaluationSource) Items(ctx context.Context, query string, f index.Filter, limit int, session string) ([]index.Hit, index.ReleaseInfo, error) {
	if session != "" {
		return nil, index.ReleaseInfo{}, ErrSessionNotAllowed
	}
	return e.reader.SearchFiltered(ctx, query, f, limit)
}

func (e evaluationSource) Sections(ctx context.Context, q index.SectionQuery, session string) (index.SectionPool, error) {
	if session != "" {
		return index.SectionPool{}, ErrSessionNotAllowed
	}
	return e.reader.SectionPool(ctx, q)
}

func (e evaluationSource) Vectors(ctx context.Context, q index.SectionQuery, spec index.EmbeddingSpec, scanCap int, session string) (index.VectorPool, error) {
	if session != "" {
		return index.VectorPool{}, ErrSessionNotAllowed
	}
	return e.reader.VectorPool(ctx, q, spec, scanCap)
}

func (e evaluationSource) Pending(ctx context.Context, spec index.EmbeddingSpec, after string, limit int) ([]index.PendingSection, error) {
	return e.reader.PendingEmbeddings(ctx, spec, after, limit)
}

func (e evaluationSource) Store(ctx context.Context, spec index.EmbeddingSpec, rows []index.EmbeddingRow) error {
	return e.reader.StoreEmbeddings(ctx, spec, rows)
}

func (e evaluationSource) PolicyVersion() string { return e.reader.PolicyVersion() }

func (e evaluationSource) Record(context.Context, index.ReadLog) error { return nil }
