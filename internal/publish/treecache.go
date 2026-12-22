package publish

import (
	"context"
	"maps"
	"slices"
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
// with the context, so it has no size limit of its own; recentTrees is the
// bounded one that outlives a run.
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

// recentTreeBytes bounds the trees one forge keeps between runs.
const recentTreeBytes = 64 << 20

// recentTrees keeps the last trees a forge read, up to recentTreeBytes, so a
// scheduled pass over an unchanged release does not download it again. It is
// keyed like treeCache, and Tree still asks GitHub for the commit first, so a
// lost installation or a deleted repository is noticed. A tree larger than
// the limit is never kept.
type recentTrees struct {
	mu    sync.Mutex
	trees []recentTree // least recently used first
	bytes int
}

type recentTree struct {
	key   string
	files map[string]string
	bytes int
}

func (r *recentTrees) get(key string) (map[string]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := slices.IndexFunc(r.trees, func(t recentTree) bool { return t.key == key })
	if i < 0 {
		return nil, false
	}
	tree := r.trees[i]
	r.trees = append(slices.Delete(r.trees, i, i+1), tree)
	return maps.Clone(tree.files), true
}

func (r *recentTrees) put(key string, files map[string]string) {
	size := 0
	for name, body := range files {
		size += len(name) + len(body)
	}
	if size > recentTreeBytes {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.trees, func(t recentTree) bool { return t.key == key }) {
		return
	}
	r.trees = append(r.trees, recentTree{key: key, files: files, bytes: size})
	r.bytes += size
	drop := 0
	for ; r.bytes > recentTreeBytes; drop++ {
		r.bytes -= r.trees[drop].bytes
	}
	r.trees = slices.Delete(r.trees, 0, drop)
}
