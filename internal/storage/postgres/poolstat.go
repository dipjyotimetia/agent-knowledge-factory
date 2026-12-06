package postgres

import "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"

// PoolSnapshot reads the connection counts of the pool for telemetry. It
// holds no connection and runs no query.
func (db *DB) PoolSnapshot() telemetry.PoolSnapshot {
	if db == nil || db.pool == nil {
		return telemetry.PoolSnapshot{}
	}
	s := db.pool.Stat()
	return telemetry.PoolSnapshot{
		Acquired:         s.AcquiredConns(),
		Idle:             s.IdleConns(),
		Constructing:     s.ConstructingConns(),
		Total:            s.TotalConns(),
		Max:              s.MaxConns(),
		WaitedAcquires:   s.EmptyAcquireCount(),
		CanceledAcquires: s.CanceledAcquireCount(),
	}
}
