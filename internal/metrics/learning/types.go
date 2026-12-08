package learning

import (
	"errors"
	"time"
)

// SchemaVersion versions the report document (schemas/learning-metrics.schema.json).
const SchemaVersion = 1

// RegistryVersion versions the metric definitions. A change to a formula, a
// cohort or a source is a new version, so two reports are comparable only when
// their registry versions match.
const RegistryVersion = 1

// MaxRange is the longest window a report may cover.
const MaxRange = 90 * 24 * time.Hour

// DefaultRange is the window used when a report is asked for no range.
const DefaultRange = 30 * 24 * time.Hour

// Status says how a metric row may be read.
type Status string

// Statuses. OK means the value may be read as measured. InsufficientData means
// the denominator is zero (the value is null) or the cohort is smaller than the
// configured minimum (the value is shown for inspection and is not a trend).
// Unavailable means the measure cannot be computed for this request, for
// example because the filter does not apply to its source or no price exists.
const (
	StatusOK               Status = "ok"
	StatusInsufficientData Status = "insufficient-data"
	StatusUnavailable      Status = "unavailable"
)

// Reason codes. They are stable and safe to show: they never carry input text.
const (
	ReasonZeroDenominator   = "zero_denominator"
	ReasonBelowMinimum      = "below_minimum_sample"
	ReasonFilterNotApplied  = "filter_not_applicable"
	ReasonNoTariff          = "no_tariff_configured"
	ReasonUsageIncomplete   = "usage_incomplete"
	ReasonNoReceipts        = "no_receipts_in_window"
	ReasonNoCohorts         = "no_comparable_cohort"
	ReasonSourceUnavailable = "source_unavailable"
)

// Evidence classes. They keep observed production behaviour, controlled replay
// and operational records apart in every consumer.
const (
	EvidenceObservational     = "observational"
	EvidenceReplayDeterm      = "controlled-replay-deterministic"
	EvidenceReplayLive        = "controlled-replay-live"
	EvidenceOperationalRecord = "operational-record"
)

// Breakdown dimensions.
const (
	ByTaskKind = "task_kind"
	ByRelease  = "release"
)

// Report is the learning effectiveness report.
type Report struct {
	SchemaVersion   int    `json:"schema_version"`
	RegistryVersion int    `json:"registry_version"`
	Workspace       string `json:"workspace"`
	Range           Range  `json:"range"`
	// AsOf is the received-time cutoff and the time the report was read. Late
	// events (received after AsOf) are excluded and counted, and may revise a
	// later recomputation of the same window.
	AsOf         time.Time    `json:"as_of"`
	Filters      Filters      `json:"filters"`
	Versions     Versions     `json:"versions"`
	Completeness Completeness `json:"data_completeness"`
	Metrics      []Metric     `json:"metrics"`
	Definitions  []Definition `json:"definitions"`
	Budget       Budget       `json:"query_budget"`
	// Notes are the fixed reading rules every consumer must carry.
	Notes []string `json:"notes"`
}

// Range is the half-open window [From, To), in UTC.
type Range struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Interval string    `json:"interval"`
	Days     float64   `json:"days"`
}

// Filters echoes the request. A nil filter was not applied.
type Filters struct {
	TaskKind  *string `json:"task_kind"`
	Release   *string `json:"release"`
	Breakdown *string `json:"breakdown"`
}

// Versions names what the numbers were computed from.
type Versions struct {
	ReducerVersion  int    `json:"run_reducer_version"`
	DetectorVersion int    `json:"detector_version"`
	ConfigDigest    string `json:"config_digest"`
	// ActiveRevision and ActiveReleaseID are the release the workspace serves at
	// as_of, or null when it serves none. Run figures are attributed to the
	// revision each run recorded, never to this pointer.
	ActiveRevision  *string `json:"active_revision"`
	ActiveReleaseID *string `json:"active_release_id"`
	Generation      int64   `json:"publication_generation"`
	// ReplayDatasets lists the dataset digests the replay cohorts used. The
	// per-cohort digests are in each replay row.
	ReplayDatasets []string `json:"replay_dataset_digests"`
	TariffVersion  *string  `json:"tariff_version"`
	TariffCurrency *string  `json:"tariff_currency"`
}

// Completeness says how much of the world the report could see.
type Completeness struct {
	Runs      RunCompleteness       `json:"runs"`
	Retrieval RetrievalCompleteness `json:"retrieval"`
	Retention Retention             `json:"retention"`
	Replay    ReplayCompleteness    `json:"replay"`
}

// RunCompleteness counts the completed runs in the window and how many of them
// could be used. Coverage values are null when their denominator is zero.
type RunCompleteness struct {
	Completed            int64    `json:"completed_runs"`
	KnownOutcome         int64    `json:"known_outcome_runs"`
	IndependentOutcome   int64    `json:"independent_outcome_runs"`
	WithRevision         int64    `json:"runs_with_revision"`
	WithTaskKind         int64    `json:"runs_with_task_kind"`
	ExcludedConflict     int64    `json:"excluded_completion_conflict_runs"`
	LateArrivalsExcluded int64    `json:"late_arrivals_excluded"`
	KnownOutcomeCoverage *float64 `json:"known_outcome_coverage"`
	IndependentCoverage  *float64 `json:"independent_outcome_coverage"`
	RevisionCoverage     *float64 `json:"revision_coverage"`
}

// RetrievalCompleteness describes the server-observed retrieval telemetry.
type RetrievalCompleteness struct {
	ObservedEvents int64 `json:"observed_events"`
	// WindowRetained is false when the window starts before the retention floor,
	// so older telemetry may have been removed.
	WindowRetained bool `json:"window_retained"`
}

// Retention is the workspace retention policy the data is subject to.
type Retention struct {
	Days  int       `json:"days"`
	Floor time.Time `json:"floor"`
	// WindowStartsBeforeFloor is true when part of the window predates the floor,
	// so event-level data for it may have expired.
	WindowStartsBeforeFloor bool `json:"window_starts_before_floor"`
}

// ReplayCompleteness counts finished comparisons and the pairs they hold.
type ReplayCompleteness struct {
	Comparisons   int64  `json:"finished_comparisons"`
	PairsObserved int64  `json:"pairs_observed"`
	PairsMissing  *int64 `json:"pairs_missing"`
	// CohortsTruncated is true when more cohorts exist than the report lists.
	CohortsTruncated bool `json:"cohorts_truncated"`
}

// Metric is one row. Replay metrics have one row per comparable cohort.
type Metric struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Evidence string `json:"evidence"`
	Unit     string `json:"unit"`
	// Value is null when the denominator is zero or the measure is unavailable.
	Value       *float64 `json:"value"`
	Numerator   *int64   `json:"numerator"`
	Denominator *int64   `json:"denominator"`
	SampleSize  int64    `json:"sample_size"`
	Status      Status   `json:"status"`
	// Reason is a stable code when Status is not ok.
	Reason string `json:"reason,omitempty"`
	// Cohort identifies the comparable group of a replay row.
	Cohort    map[string]string `json:"cohort,omitempty"`
	Details   []Detail          `json:"details,omitempty"`
	Breakdown *Breakdown        `json:"breakdown,omitempty"`
	Caveats   []string          `json:"caveats,omitempty"`
}

// Detail is a named sub-measurement of a metric: an excluded count, a coverage
// ratio, a percentile or a separately reported component.
type Detail struct {
	Name        string   `json:"name"`
	Unit        string   `json:"unit"`
	Value       *float64 `json:"value"`
	Numerator   *int64   `json:"numerator,omitempty"`
	Denominator *int64   `json:"denominator,omitempty"`
	Note        string   `json:"note,omitempty"`
}

// Breakdown splits a run-based metric by task kind or release. Groups with a
// denominator below the configured threshold are suppressed and only counted.
type Breakdown struct {
	By               string  `json:"by"`
	MinGroup         int     `json:"min_group_size"`
	Groups           []Group `json:"groups"`
	SuppressedGroups int     `json:"suppressed_groups"`
}

// Group is one breakdown group.
type Group struct {
	Key         string   `json:"key"`
	Value       *float64 `json:"value"`
	Numerator   int64    `json:"numerator"`
	Denominator int64    `json:"denominator"`
	Status      Status   `json:"status"`
}

// Definition is the source definition of a metric: its formula, its cohort and
// time semantics, the tables and events it reads, its owner and its caveats.
type Definition struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Unit     string   `json:"unit"`
	Evidence string   `json:"evidence"`
	Formula  string   `json:"formula"`
	Cohort   string   `json:"cohort"`
	Sources  []string `json:"sources"`
	Filters  []string `json:"filters"`
	Owner    string   `json:"owner"`
	Version  int      `json:"version"`
	Caveats  []string `json:"caveats"`
}

// Budget is the query budget the report ran within.
type Budget struct {
	MaxQueries         int   `json:"max_queries"`
	Queries            int   `json:"queries"`
	StatementTimeoutMS int64 `json:"statement_timeout_ms"`
}

// Errors.
var (
	// ErrInvalid is a request the service refuses. Use errors.As with *InvalidError.
	ErrInvalid = errors.New("invalid learning metrics request")
	// ErrUnavailable means the store could not produce a report. No partial
	// report and no zero is returned in its place.
	ErrUnavailable = errors.New("learning metrics are unavailable")
	// ErrBudget means the report would exceed its query budget.
	ErrBudget = errors.New("learning metrics query budget exceeded")
)

// InvalidError carries a stable code and a fixed, safe message. It never echoes
// the input.
type InvalidError struct {
	Code    string
	Message string
}

// Error returns the fixed, safe message.
func (e *InvalidError) Error() string { return e.Message }

// Is reports ErrInvalid.
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }
