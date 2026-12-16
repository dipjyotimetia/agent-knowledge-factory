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
	// ConflictWindow is the rolling window of a claim conflict candidate.
	ConflictWindow = 365 * 24 * time.Hour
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
	// KindWindows overrides the rolling window of a kind (procedure mining: procedure
	// mining uses 14 days by default).
	KindWindows map[learning.Kind]time.Duration
	// KindPerDay is a daily gap quota of one kind. It lowers, never raises, the
	// shared MaxNewGaps ceiling for that kind.
	KindPerDay map[learning.Kind]int
	// ActorsOptional lists kinds that do not need MinActors distinct actors.
	ActorsOptional map[learning.Kind]bool
	// ActorFloor is a per-kind minimum of distinct actors that applies even
	// when MinActors is lower (ADR 0025: human-flag needs two).
	ActorFloor map[learning.Kind]int
	// DriftRelevance checks a source change against each item that cites the
	// object before it makes that item a drift candidate (relevance.go).
	DriftRelevance bool
}

// SettingsFrom applies configuration over the documented defaults. Quotas can
// be lowered and never raised past the ceilings.
func SettingsFrom(cfg config.Learning, kinds map[learning.Kind]learning.KindSpec) Settings {
	interval, window, grace := cfg.Intervals()
	st := Settings{
		Enabled: cfg.DiscoveryEnabled, Interval: interval, Window: window, Grace: grace,
		Thresholds: map[learning.Kind]int{}, MinActors: max(cfg.MinDistinctActors, 1),
		MaxCandidates: config.LearningMaxCandidatesPerScan, MaxNewGaps: config.LearningMaxNewGapsPerDay,
		DriftRelevance: cfg.DriftRelevance,
	}
	st.KindWindows, st.KindPerDay, st.ActorsOptional = map[learning.Kind]time.Duration{}, map[learning.Kind]int{}, map[learning.Kind]bool{}
	st.ActorFloor = map[learning.Kind]int{}
	for kind, spec := range kinds {
		st.Thresholds[kind] = spec.Threshold
		if spec.ActorsOptional {
			st.ActorsOptional[kind] = true
		}
		if spec.MinActors > 0 {
			st.ActorFloor[kind] = spec.MinActors
		}
	}
	// An open conflict stays a candidate until it is resolved or linked, so its
	// window is long. The gap outbox, not the window, bounds the work.
	st.KindWindows[learning.KindConflict] = ConflictWindow
	if proc := cfg.Procedure(); proc.Enabled {
		st.Thresholds[learning.KindProcedureOpportunity] = proc.MinRuns
		st.KindWindows[learning.KindProcedureOpportunity] = proc.Window
		st.KindPerDay[learning.KindProcedureOpportunity] = proc.PerDay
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
	if kind == learning.KindDrift || kind == learning.KindConflict {
		return 1
	}
	if n, ok := s.Thresholds[kind]; ok && n >= 2 {
		return n
	}
	return config.LearningDefaultThreshold
}

// WindowFor returns the rolling window of a kind.
func (s Settings) WindowFor(kind learning.Kind) time.Duration {
	if d, ok := s.KindWindows[kind]; ok && d > 0 {
		return d
	}
	return s.Window
}

// MinActorsFor returns the distinct-actor requirement of a kind.
func (s Settings) MinActorsFor(kind learning.Kind) int {
	if s.ActorsOptional[kind] {
		return 1
	}
	return max(s.MinActors, s.ActorFloor[kind])
}

// PerDayFor returns the daily gap quota of a kind, never above MaxNewGaps.
func (s Settings) PerDayFor(kind learning.Kind) int {
	if n, ok := s.KindPerDay[kind]; ok && n > 0 && n < s.MaxNewGaps {
		return n
	}
	return s.MaxNewGaps
}
