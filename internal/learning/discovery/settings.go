package discovery

import (
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
)

// Errors returned by the service.
var (
	// ErrNotConfigured means the store or the experience source is missing. A
	// scan that returns it has not advanced the checkpoint.
	ErrNotConfigured = errors.New("learning discovery is not configured")
	// ErrDisabled means discovery is configured off.
	ErrDisabled = errors.New("learning discovery is not enabled")
	// ErrStaleCheckpoint means another scanner moved the checkpoint first. The
	// caller retries; nothing was written.
	ErrStaleCheckpoint = errors.New("detector checkpoint moved; retry")
	// ErrNotFound means no candidate with that ID exists in the workspace.
	ErrNotFound = errors.New("learning candidate not found")
	// ErrNotDismissable means the candidate is linked, dismissed or expired.
	ErrNotDismissable = errors.New("learning candidate cannot be dismissed in its current status")
	// ErrOperatorRequired means the database connection lacks the operator role.
	ErrOperatorRequired = errors.New("dismissal requires the operator role")
	// ErrInvalidInput is a bad dismissal reason, note or filter.
	ErrInvalidInput = errors.New("invalid learning input")
)

// Hard bounds that no configuration can raise.
const (
	// MaxPagesPerScan bounds one Scan call: 10 pages of at most 100 events.
	MaxPagesPerScan = 10
	// MaxRunEvents is the most events read for one run. A larger run is skipped
	// and counted rather than loaded without bound.
	MaxRunEvents = 2000
	// MaxSignalsPerCandidate bounds the evidence rows kept per candidate.
	MaxSignalsPerCandidate = 200
	// MaxLinkAttempts is how many times the outbox retries a link before it is
	// parked as failed for an operator.
	MaxLinkAttempts = 5
	// ClaimBatch is the most links one dispatch claims.
	ClaimBatch = config.LearningMaxNewGapsPerDay
	// DetectorName is the checkpoint name of the shared discovery detector.
	DetectorName = "discovery"
	// GapActor is the synthetic identity that files gaps.
	GapActor = "detector"
)

// Settings are the resolved, validated parameters of one workspace.
type Settings struct {
	Enabled       bool
	Interval      time.Duration
	Window        time.Duration
	Grace         time.Duration
	Thresholds    map[learning.Kind]int
	MinActors     int
	MaxCandidates int
	MaxNewGaps    int
}

// SettingsFrom applies configuration over the documented defaults. Quotas can
// be lowered and never raised past the ceilings.
func SettingsFrom(cfg config.Learning, kinds map[learning.Kind]learning.KindSpec) Settings {
	interval, window, grace := cfg.Intervals()
	st := Settings{
		Enabled: cfg.DiscoveryEnabled, Interval: interval, Window: window, Grace: grace,
		Thresholds: map[learning.Kind]int{}, MinActors: max(cfg.MinDistinctActors, 1),
		MaxCandidates: config.LearningMaxCandidatesPerScan, MaxNewGaps: config.LearningMaxNewGapsPerDay,
	}
	for kind, spec := range kinds {
		st.Thresholds[kind] = spec.Threshold
	}
	if cfg.Threshold > 0 {
		for _, kind := range []learning.Kind{learning.KindRetrievalMiss, learning.KindRecurringFailure} {
			st.Thresholds[kind] = cfg.Threshold
		}
	}
	if cfg.CorrectionThreshold > 0 {
		st.Thresholds[learning.KindHumanCorrection] = cfg.CorrectionThreshold
	}
	if cfg.MaxCandidatesPerScan > 0 && cfg.MaxCandidatesPerScan < st.MaxCandidates {
		st.MaxCandidates = cfg.MaxCandidatesPerScan
	}
	if cfg.MaxNewGapsPerDay > 0 && cfg.MaxNewGapsPerDay < st.MaxNewGaps {
		st.MaxNewGaps = cfg.MaxNewGapsPerDay
	}
	return st
}

// Threshold returns the distinct-run threshold of a kind.
func (s Settings) Threshold(kind learning.Kind) int {
	if kind == learning.KindDrift {
		return 1
	}
	if n, ok := s.Thresholds[kind]; ok && n >= 2 {
		return n
	}
	return config.LearningDefaultThreshold
}
