package index

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// vectorCountTTL bounds how long the visible and embedded section counts of a
// vector read are reused. The counts only decide the vector-index-incomplete
// and vector-scan-capped warnings: no row is served or withheld because of
// them, and every row a vector read returns still passes the visibility
// statement in the read's own transaction.
const vectorCountTTL = time.Minute

type vectorCounts struct {
	visible, embedded int
	at                time.Time
}

// countCache keeps the counts per release, spec, filter and caller tags. It
// is dropped for a workspace whenever this process stores embeddings for it,
// so the incomplete warning clears at once after a local re-embed.
type countCache struct {
	mu      sync.Mutex
	entries map[string]vectorCounts
}

func newCountCache() *countCache { return &countCache{entries: map[string]vectorCounts{}} }

func (c *countCache) get(key string, now time.Time) (vectorCounts, bool) {
	if c == nil {
		return vectorCounts{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.entries[key]
	if !ok || now.Sub(v.at) > vectorCountTTL || now.Before(v.at) {
		return vectorCounts{}, false
	}
	return v, true
}

func (c *countCache) put(key string, v vectorCounts) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) > 4096 {
		c.entries = map[string]vectorCounts{}
	}
	c.entries[key] = v
}

func (c *countCache) dropWorkspace(workspace string) {
	if c == nil {
		return
	}
	prefix := workspace + "\x00"
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
}

// sectionCounts returns how many sections are visible to this read and how
// many of them have a vector for spec, in one pass of the visibility
// statement, reusing a recent answer for the same release, spec, filters and
// caller tags. args is the section argument list with the spec at $17..$19.
func (s *Service) sectionCounts(ctx context.Context, tx pgx.Tx, scope readScope, info ReleaseInfo, q SectionQuery, spec EmbeddingSpec, args []any) (visible, embedded int, err error) {
	var tags string
	if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('akf.authz_tags', true), '')`).Scan(&tags); err != nil {
		return 0, 0, err
	}
	key := strings.Join([]string{scope.workspace, scope.kind, scope.id, scope.operation, info.SHA, info.ID,
		spec.Model, spec.Version, strconv.Itoa(spec.Dim), strings.Join(q.Types, ","), q.Domain, strings.Join(q.URIs, ","), tags}, "\x00")
	now := time.Now()
	if v, ok := s.counts.get(key, now); ok {
		return v.visible, v.embedded, nil
	}
	if err := tx.QueryRow(ctx, readScopeSQL+`SELECT count(*), count(*) FILTER (WHERE EXISTS (SELECT 1 FROM knowledge_embeddings e
	      WHERE e.workspace_id = ki.workspace_id AND e.content_digest = sec.body_digest
	        AND e.model = $17::text AND e.model_version = $18::text AND e.dimension = $19::int)) `+sectionFromSQL+paramTouch, args[:19]...).Scan(&visible, &embedded); err != nil {
		return 0, 0, err
	}
	s.counts.put(key, vectorCounts{visible: visible, embedded: embedded, at: now})
	return visible, embedded, nil
}
