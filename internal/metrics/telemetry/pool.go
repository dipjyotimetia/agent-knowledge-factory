package telemetry

import (
	"context"
	"sync"
	"time"
)

// PoolSnapshot is one reading of a connection pool. The cumulative counts
// only grow while the pool lives.
type PoolSnapshot struct {
	Acquired, Idle, Constructing, Total, Max int32
	// WaitedAcquires and CanceledAcquires are cumulative.
	WaitedAcquires, CanceledAcquires int64
}

// PoolObserver turns pool snapshots into the DBPool instruments. It keeps the
// previous cumulative counts so the counters grow by the difference.
type PoolObserver struct {
	mu                   sync.Mutex
	lastWaited, lastCanc int64
}

// Observe records one snapshot.
func (o *PoolObserver) Observe(s PoolSnapshot) {
	DBPoolConnections.Set(float64(s.Acquired), "acquired")
	DBPoolConnections.Set(float64(s.Idle), "idle")
	DBPoolConnections.Set(float64(s.Constructing), "constructing")
	DBPoolConnections.Set(float64(s.Total), "total")
	DBPoolConnections.Set(float64(s.Max), "max")
	o.mu.Lock()
	defer o.mu.Unlock()
	if d := s.WaitedAcquires - o.lastWaited; d > 0 {
		DBPoolWaitedAcquires.Add(uint64(d))
	}
	if d := s.CanceledAcquires - o.lastCanc; d > 0 {
		DBPoolCanceledAcquires.Add(uint64(d))
	}
	o.lastWaited, o.lastCanc = s.WaitedAcquires, s.CanceledAcquires
}

// Sample calls fn now and then every interval until ctx ends. It is the loop
// behind the sampled gauges; fn must not block for long.
func Sample(ctx context.Context, every time.Duration, fn func(context.Context)) {
	if every <= 0 {
		every = 15 * time.Second
	}
	fn(ctx)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

// WatchPool samples a pool every interval until ctx ends.
func WatchPool(ctx context.Context, every time.Duration, read func() PoolSnapshot) {
	if read == nil {
		return
	}
	var o PoolObserver
	Sample(ctx, every, func(context.Context) { o.Observe(read()) })
}
