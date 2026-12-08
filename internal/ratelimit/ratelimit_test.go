package ratelimit

import (
	"fmt"
	"testing"
	"time"
)

func TestLimiterRefillsAndReportsWait(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(2, func() time.Time { return now })
	for i := 0; i < 2; i++ {
		if _, ok := l.Allow("a"); !ok {
			t.Fatalf("call %d refused", i)
		}
	}
	wait, ok := l.Allow("a")
	if ok || wait <= 0 || wait > 30*time.Second {
		t.Fatalf("third call ok=%v wait=%v", ok, wait)
	}
	if RetryAfterSeconds(wait) < 1 {
		t.Fatal("retry-after must be at least 1")
	}
	if _, ok := l.Allow("b"); !ok {
		t.Fatal("another key shares the bucket")
	}
	now = now.Add(31 * time.Second)
	if _, ok := l.Allow("a"); !ok {
		t.Fatal("bucket did not refill")
	}
}

func TestLimiterSweepKeepsActiveBuckets(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(1, func() time.Time { return now })
	if _, ok := l.Allow("busy"); !ok {
		t.Fatal("first call refused")
	}
	for i := 0; i < maxIdleBuckets; i++ {
		l.buckets[fmt.Sprintf("idle-%d", i)] = &bucket{tokens: 1, at: now}
	}
	if _, ok := l.Allow("new"); !ok {
		t.Fatal("new key refused")
	}
	if len(l.buckets) > 3 {
		t.Fatalf("idle buckets kept: %d", len(l.buckets))
	}
	if _, ok := l.Allow("busy"); ok {
		t.Fatal("an exhausted bucket was swept and refilled")
	}
}

// Once the map is past maxIdleBuckets and holds only active buckets, a sweep
// runs at most once per sweepInterval instead of on every call.
func TestLimiterSweepIsThrottled(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(1, func() time.Time { return now })
	for i := 0; i < maxIdleBuckets; i++ {
		l.buckets[fmt.Sprintf("active-%d", i)] = &bucket{tokens: 0, at: now}
	}
	if _, ok := l.Allow("first"); !ok {
		t.Fatal("first call refused")
	}
	if !l.lastSweep.Equal(now) || len(l.buckets) != maxIdleBuckets+1 {
		t.Fatalf("first sweep: last=%v buckets=%d", l.lastSweep, len(l.buckets))
	}
	// Full buckets added now are not dropped before the interval passes.
	for i := 0; i < 10; i++ {
		l.buckets[fmt.Sprintf("full-%d", i)] = &bucket{tokens: 1, at: now}
	}
	now = now.Add(sweepInterval / 2)
	if _, ok := l.Allow("second"); !ok {
		t.Fatal("second call refused")
	}
	if want := maxIdleBuckets + 12; len(l.buckets) != want {
		t.Fatalf("swept inside the interval: buckets=%d want %d", len(l.buckets), want)
	}
	// After the interval every bucket untouched since the last sweep is full.
	now = now.Add(sweepInterval)
	if _, ok := l.Allow("third"); !ok {
		t.Fatal("third call refused")
	}
	if len(l.buckets) != 1 || !l.lastSweep.Equal(now) {
		t.Fatalf("sweep after the interval: buckets=%d last=%v", len(l.buckets), l.lastSweep)
	}
}

func TestGateBoundsPerKey(t *testing.T) {
	g := NewGate(1)
	release, ok := g.Acquire("a")
	if !ok {
		t.Fatal("first acquire refused")
	}
	if _, ok := g.Acquire("a"); ok {
		t.Fatal("second acquire allowed")
	}
	if _, ok := g.Acquire("b"); !ok {
		t.Fatal("other key refused")
	}
	if g.Total() != 2 {
		t.Fatalf("total = %d", g.Total())
	}
	release()
	release()
	if g.Total() != 1 {
		t.Fatalf("total after release = %d", g.Total())
	}
	if _, ok := g.Acquire("a"); !ok {
		t.Fatal("slot not returned")
	}
}
