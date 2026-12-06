package publish

import (
	"context"
	"maps"
	"strings"
	"sync"
)

type treeCacheKey struct{}

// treeCache holds verified trees for one unit of work, keyed by repository
// and Git tree ID. A tree ID names its exact contents, so a hit can never
// return different bytes than a fresh read would.
type treeCache struct {
	mu    sync.Mutex
	trees map[string]map[string]string
}

// WithTreeCache returns a context in which GitHub.Tree reads each Git tree at
// most once. Use it for one bounded unit of work, such as one publication
// run, so the head, base and PR base are not downloaded again. The cache dies
// with the context; it is never shared between runs.
func WithTreeCache(ctx context.Context) context.Context {
	if treeCacheFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, treeCacheKey{}, &treeCache{trees: map[string]map[string]string{}})
}

func treeCacheFrom(ctx context.Context) *treeCache {
	cache, _ := ctx.Value(treeCacheKey{}).(*treeCache)
	return cache
}

func (g *GitHub) cacheKey(tree string) string {
	return strings.ToLower(strings.TrimRight(g.BaseURL, "/") + "/" + g.Owner + "/" + g.Repo + "@" + tree)
}

// get returns a copy, so a caller that edits its map cannot change the cache.
func (c *treeCache) get(key string) (map[string]string, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	files, ok := c.trees[key]
	if !ok {
		return nil, false
	}
	return maps.Clone(files), true
}

func (c *treeCache) put(key string, files map[string]string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.trees[key] = files
}
