package learning

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// MaxQueries is the query budget of one report. A report issues a fixed number
// of aggregate queries whatever the amount of data, and fails closed if code
// ever asks for more.
const MaxQueries = 40

// maxGroups bounds the rows of any grouped query.
const maxGroups = 200

// Service computes reports for one workspace. Every statement runs under that
// workspace's row-level security as the application role.
type Service struct {
	DB        *postgres.DB
	Workspace string
	Config    config.Metrics
	// Now is the clock. Tests inject one.
	Now func() time.Time
	// QueryBudget lowers the number of statements a report may issue. Zero means
	// MaxQueries. It can never raise the limit past MaxQueries.
	QueryBudget int
}

func (s *Service) budget() int {
	if s.QueryBudget > 0 && s.QueryBudget < MaxQueries {
		return s.QueryBudget
	}
	return MaxQueries
}

// New returns a service. The configuration is resolved with its defaults.
func New(db *postgres.DB, workspace string, cfg config.Metrics) *Service {
	return &Service{DB: db, Workspace: workspace, Config: cfg.Resolved(), Now: time.Now}
}

// window is a validated request bound to a workspace and a report time.
type window struct {
	ws         string
	from, to   time.Time
	asOf       time.Time
	task       string
	release    string
	cfg        config.Metrics
	retention  int
	floor      time.Time
	breakdown  string
	followDays int
}

// conn counts every statement against the query budget.
type conn struct {
	tx   pgx.Tx
	used int
	max  int
}

type failedRow struct{ err error }

// Scan returns the stored error.
func (r failedRow) Scan(...any) error { return r.err }

func (c *conn) row(ctx context.Context, sql string, args ...any) pgx.Row {
	if c.used >= c.max {
		return failedRow{ErrBudget}
	}
	c.used++
	return c.tx.QueryRow(ctx, sql, args...)
}

func (c *conn) rows(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if c.used >= c.max {
		return nil, ErrBudget
	}
	c.used++
	return c.tx.Query(ctx, sql, args...)
}

// Compute builds the report for the request. The result is a pure function of
// the stored rows visible to one snapshot, the request, the as_of time and the
// configuration. If the store cannot answer it returns ErrUnavailable and no
// report: a missing measurement is never replaced by a zero.
func (s *Service) Compute(ctx context.Context, p Params) (Report, error) {
	now := s.Now
	if now == nil {
		now = time.Now
	}
	asOf := p.AsOf
	if asOf.IsZero() {
		asOf = now()
	}
	asOf = asOf.UTC()
	if err := validateFilters(p.TaskKind, p.Release, p.Breakdown); err != nil {
		return Report{}, err
	}
	if p.From.IsZero() || p.To.IsZero() || !p.To.After(p.From) || p.To.Sub(p.From) > MaxRange {
		return Report{}, invalid("invalid_range", "the range must be positive and at most 90 days")
	}
	cfg := s.Config.Resolved()
	w := &window{ws: s.Workspace, from: p.From.UTC(), to: p.To.UTC(), asOf: asOf, task: p.TaskKind, release: p.Release,
		cfg: cfg, breakdown: p.Breakdown, followDays: cfg.FollowUpDays}
	report := Report{SchemaVersion: SchemaVersion, RegistryVersion: RegistryVersion, Workspace: s.Workspace, AsOf: asOf,
		Range:   Range{From: w.from, To: w.to, Interval: "[from,to)", Days: w.to.Sub(w.from).Hours() / 24},
		Filters: Filters{TaskKind: strPtr(p.TaskKind), Release: strPtr(p.Release), Breakdown: strPtr(p.Breakdown)},
		Metrics: []Metric{}, Definitions: Registry(), Notes: readingNotes(cfg)}
	err := s.DB.WithWorkspaceSnapshot(ctx, s.Workspace, cfg.Timeout(), func(ctx context.Context, tx pgx.Tx) error {
		q := &conn{tx: tx, max: s.budget()}
		if err := s.loadWorkspace(ctx, q, w, &report); err != nil {
			return err
		}
		metrics, comp, err := s.measure(ctx, q, w)
		if err != nil {
			return err
		}
		report.Metrics = metrics
		report.Completeness = comp
		report.Completeness.Retention = Retention{Days: w.retention, Floor: w.floor, WindowStartsBeforeFloor: w.from.Before(w.floor)}
		report.Completeness.Retrieval.WindowRetained = !w.from.Before(w.floor)
		report.Budget = Budget{MaxQueries: s.budget(), Queries: q.used, StatementTimeoutMS: cfg.Timeout().Milliseconds()}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrBudget) {
			return Report{}, err
		}
		return Report{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	finalise(&report, w)
	return report, nil
}

// loadWorkspace reads the retention policy and the active release the numbers
// are reported against. It runs in the same snapshot as every other query.
func (s *Service) loadWorkspace(ctx context.Context, q *conn, w *window, r *Report) error {
	var published, release string
	var generation int64
	var days int
	err := q.row(ctx, `SELECT published_sha, coalesce(active_release_id::text,''), publication_generation, retention_days
		FROM workspaces WHERE id=$1`, w.ws).Scan(&published, &release, &generation, &days)
	if err != nil {
		return fmt.Errorf("load workspace: %w", err)
	}
	w.retention = days
	w.floor = w.asOf.AddDate(0, 0, -days)
	digest, err := configDigest(w.cfg)
	if err != nil {
		return fmt.Errorf("config digest: %w", err)
	}
	r.Versions = Versions{ReducerVersion: experience.ReducerVersion, DetectorVersion: learning.DetectorVersion, ConfigDigest: digest,
		ActiveRevision: strPtr(published), ActiveReleaseID: strPtr(release), Generation: generation, ReplayDatasets: []string{}}
	if t := w.cfg.Tariff; t != nil {
		r.Versions.TariffVersion, r.Versions.TariffCurrency = strPtr(t.Version), strPtr(t.Currency)
	}
	return nil
}

func configDigest(cfg config.Metrics) (string, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// measure runs every metric in registry order. Replay produces several rows.
func (s *Service) measure(ctx context.Context, q *conn, w *window) ([]Metric, Completeness, error) {
	var comp Completeness
	var out []Metric
	runs, err := s.runMetrics(ctx, q, w, &comp)
	if err != nil {
		return nil, comp, err
	}
	out = append(out, runs.taskSuccess)
	replayRows, err := s.replayMetrics(ctx, q, w, &comp)
	if err != nil {
		return nil, comp, err
	}
	out = append(out, replayRows.success...)
	out = append(out, replayRows.delta...)
	out = append(out, runs.recurring, runs.correction)
	steps := []func(context.Context, *conn, *window, *Completeness) (Metric, error){
		s.retrievalNoHit, s.proposalAcceptance, s.gapLatency, s.verifiedGaps, s.knowledgeRecurrence,
	}
	for _, step := range steps {
		m, err := step(ctx, q, w, &comp)
		if err != nil {
			return nil, comp, err
		}
		out = append(out, m)
	}
	crit, err := s.criticalRegressions(ctx, q, w, replayRows.criticalPairs)
	if err != nil {
		return nil, comp, err
	}
	exposure, err := s.unsafeExposure(ctx, q, w, replayRows.safetyFindings)
	if err != nil {
		return nil, comp, err
	}
	cost, err := s.curatorCost(ctx, q, w)
	if err != nil {
		return nil, comp, err
	}
	out = append(out, crit, exposure, cost)
	order := map[string]int{}
	for i, d := range registry {
		order[d.ID] = i
	}
	slices.SortStableFunc(out, func(a, b Metric) int {
		if c := cmp.Compare(order[a.ID], order[b.ID]); c != 0 {
			return c
		}
		return cmp.Compare(cohortKey(a), cohortKey(b))
	})
	return out, comp, nil
}

// finalise applies the rules every row shares: stable empty slices, retention
// caveats and the list of replay datasets.
func finalise(r *Report, w *window) {
	datasets := map[string]bool{}
	for i := range r.Metrics {
		m := &r.Metrics[i]
		if d := m.Cohort["dataset_digest"]; d != "" {
			datasets[d] = true
		}
		if w.from.Before(w.floor) && retentionBound(m.ID) {
			m.Caveats = append(m.Caveats, "The window starts before the retention floor, so event-level data for its earlier part may have expired and the figure may be incomplete.")
		}
	}
	for d := range datasets {
		r.Versions.ReplayDatasets = append(r.Versions.ReplayDatasets, d)
	}
	slices.Sort(r.Versions.ReplayDatasets)
}

func retentionBound(id string) bool {
	switch id {
	case TaskSuccessRate, RecurringKnowledgeFailure, HumanCorrectionRate, RetrievalNoHitRate:
		return true
	}
	return false
}

func cohortKey(m Metric) string {
	keys := slices.Sorted(maps.Keys(m.Cohort))
	out := ""
	for _, k := range keys {
		out += k + "=" + m.Cohort[k] + ";"
	}
	return out
}

func readingNotes(cfg config.Metrics) []string {
	return []string{
		"Metrics are observations and controlled replay results. They are not proof of causality: a change in a figure does not show why it changed.",
		fmt.Sprintf("A rate over fewer than %d runs, gaps, proposals or events (%d pairs for replay) is shown for inspection and has the status insufficient-data. It is not a trend.", cfg.MinSample, cfg.MinReplayPairs),
		"A null value means the denominator is zero or the measure is unavailable. It is never zero.",
		"Counts are of distinct canonical runs, gaps, proposals and comparisons. Duplicates and retries are not counted.",
		"Windows are half-open, [from, to), in UTC, by event time. Runs received after as_of are excluded and counted as late arrivals, so recomputing later can revise a report.",
		"Controlled replay results describe the cases they ran, with the cohort's runner and configuration. Cohorts are never pooled, and deterministic fixture results are separate from live model results.",
		"Retention removes older event-level data. A window that starts before the retention floor may be incomplete.",
	}
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func i64(v int64) *int64 { return &v }

func f64(v float64) *float64 { return &v }

// ratio is numerator/denominator, or nil for a zero denominator.
func ratio(n, d int64) *float64 {
	if d <= 0 {
		return nil
	}
	return f64(float64(n) / float64(d))
}

// count is a detail holding a whole number.
func count(name string, n int64) Detail {
	return Detail{Name: name, Unit: unitCount, Value: f64(float64(n))}
}

// coverage is a detail holding a ratio with its parts.
func coverage(name string, n, d int64) Detail {
	return Detail{Name: name, Unit: unitRatio, Value: ratio(n, d), Numerator: i64(n), Denominator: i64(d)}
}

func (w *window) statusFor(den int64, minDen int) (Status, string) {
	switch {
	case den == 0:
		return StatusInsufficientData, ReasonZeroDenominator
	case den < int64(minDen):
		return StatusInsufficientData, ReasonBelowMinimum
	}
	return StatusOK, ""
}

// rate builds a ratio row from a numerator and a denominator.
func (w *window) rate(id string, num, den int64, minDen int) Metric {
	def := definition(id)
	m := Metric{ID: id, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, Value: ratio(num, den), Numerator: i64(num), Denominator: i64(den), SampleSize: den}
	m.Status, m.Reason = w.statusFor(den, minDen)
	return m
}

// unavailable builds a row for a measure that cannot be computed for this
// request. Its value is null, never zero.
func unavailable(id, reason string) Metric {
	def := definition(id)
	return Metric{ID: id, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, Status: StatusUnavailable, Reason: reason}
}

// filtersApply reports whether the metric's source can honour the request's
// filters. When it cannot, the metric is unavailable rather than silently
// unfiltered.
func (w *window) filtersApply(id string) bool {
	def := definition(id)
	return (w.task == "" || def.supports(filterTaskKind)) && (w.release == "" || def.supports(filterRelease))
}

// Clock returns the service time.
func (s *Service) Clock() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// RecordAccess appends an audit record that a report was read or exported. It
// holds the window, the filters and the count of rows by status. It holds no
// metric value, no identifier of a run, a gap or a proposal, and no text. A
// caller that cannot record the access must not release the report.
func (s *Service) RecordAccess(ctx context.Context, actor, surface, format string, r Report) error {
	statuses := map[string]int{}
	for _, m := range r.Metrics {
		statuses[string(m.Status)]++
	}
	action := "learning-metrics-read"
	if surface == "cli" {
		action = "learning-metrics-exported"
	}
	details := map[string]any{
		"surface": surface, "format": format, "from": r.Range.From.Format(time.RFC3339), "to": r.Range.To.Format(time.RFC3339),
		"as_of": r.AsOf.Format(time.RFC3339), "task_kind": derefOr(r.Filters.TaskKind, ""), "release": derefOr(r.Filters.Release, ""),
		"breakdown": derefOr(r.Filters.Breakdown, ""), "rows": len(r.Metrics), "rows_by_status": statuses, "registry_version": r.RegistryVersion,
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: actor, Action: action, ObjectType: "learning_metrics", ObjectID: s.Workspace, Details: details})
		return err
	})
	if err != nil {
		return fmt.Errorf("%w: audit: %w", ErrUnavailable, err)
	}
	return nil
}

func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}
