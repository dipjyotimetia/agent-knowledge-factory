// Package ratelimit holds the per-actor quota and in-flight bound shared by
// the remote MCP endpoint and the HTTP control API. Both refuse, never queue.
package ratelimit

import (
	"sync"
	"time"
)

// maxIdleBuckets bounds the bucket map. Past it, buckets that have refilled
// completely are dropped: a full bucket and an absent one behave the same.
const maxIdleBuckets = 4096

// sweepInterval is the least time between two sweeps. It is the time an empty
// bucket takes to refill completely, so a sweep drops every bucket that was
// not used since the previous one. Without it, a map of maxIdleBuckets active
// buckets would be scanned on every call.
const sweepInterval = time.Minute

// Limiter is a per-key token bucket of n tokens per minute. The clock is
// injected so tests need no sleeping.
type Limiter struct {
	perMinute int
	now       func() time.Time
	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// NewLimiter builds a limiter. A nil clock means time.Now.
func NewLimiter(perMinute int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{perMinute: perMinute, now: now, buckets: map[string]*bucket{}}
}

// Allow takes one token. When there is none it reports how long until one.
func (l *Limiter) Allow(key string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	rate := float64(l.perMinute) / 60.0
	if len(l.buckets) >= maxIdleBuckets && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= sweepInterval) {
		l.sweep(now, rate)
		l.lastSweep = now
	}
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(l.perMinute), at: now}
		l.buckets[key] = b
	}
	b.tokens = min(float64(l.perMinute), b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) / rate * float64(time.Second)), false
	}
	b.tokens--
	return 0, true
}

// sweep drops the buckets that have refilled completely by now. l.mu is held.
func (l *Limiter) sweep(now time.Time, rate float64) {
	for key, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*rate >= float64(l.perMinute) {
			delete(l.buckets, key)
		}
	}
}

// RetryAfterSeconds turns a wait into a whole Retry-After value of at least 1.
func RetryAfterSeconds(wait time.Duration) int {
	return int(wait.Seconds()) + 1
}

// Gate bounds in-flight calls per key. A call that would exceed the bound is
// refused, never queued.
type Gate struct {
	limit int
	mu    sync.Mutex
	n     map[string]int
}

// NewGate builds a gate of limit in-flight calls per key.
func NewGate(limit int) *Gate { return &Gate{limit: limit, n: map[string]int{}} }

// Total is the number of calls in flight across every key.
func (g *Gate) Total() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, v := range g.n {
		n += v
	}
	return n
}

// Acquire takes a slot for key. The returned release is safe to call twice.
func (g *Gate) Acquire(key string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n[key] >= g.limit {
		return nil, false
	}
	g.n[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.n[key]--; g.n[key] <= 0 {
				delete(g.n, key)
			}
		})
	}, true
}
