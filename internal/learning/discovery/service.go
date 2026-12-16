package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// GapReporter files a gap through the existing intake service. It is
// *gaps.Service in production.
type GapReporter interface {
	ReportRecurrence(ctx context.Context, report domain.GapReport, principal auth.Principal, recurrenceOf string) (domain.Gap, error)
}

// Starter queues an investigation through the canonical start path. It is
// workflows.AttemptStarter in production.
type Starter interface {
	StartInvestigation(ctx context.Context, gapID string) error
}

// EffectChecker reports whether a verified gap's proof is still effective. It
// is *publication.Service in production. It is optional and only annotates a
// recurrence link.
type EffectChecker interface {
	GapEffective(ctx context.Context, gapID string) (bool, string, error)
}

// Service runs discovery for one workspace. Construct it with New.
type Service struct {
	DB          *postgres.DB
	WorkspaceID string
	Experience  experience.Store
	Gaps        GapReporter
	Starter     Starter
	Effects     EffectChecker
	Settings    Settings
	Detectors   []learning.Detector
	Kinds       map[learning.Kind]learning.KindSpec
	// Clock supplies the evaluation time. Nil means time.Now.
	Clock func() time.Time
	// Paused stops dispatch (not scanning) while intake is paused.
	Paused bool
	// Feedback is the feedback classification source of classified human feedback. Nil keeps the
	// learning discovery behaviour: every human correction counts and no feedback is scanned.
	Feedback FeedbackSource

	// Hooks attach kind-specific observation, persistence and eligibility
	// gating to the shared scanner (procedure mining). A kind with no hook behaves as in
	// learning discovery.
	Hooks map[learning.Kind]Hook
	// Reports builds the gap report of a kind whose candidates need more than
	// the generic hypothesis text. Nil uses BuildReport.
	Reports map[learning.Kind]ReportBuilder

	// AfterScan runs once after a scan has committed its experience page,
	// even when a later step (feedback or the conflict scan) fails; that
	// step's error then wins. A kind that derives records from stored state
	// (procedure mining synthesis receipts) uses it, so it must be idempotent. An error
	// is returned by Scan after the checkpoint has already committed.
	AfterScan func(context.Context) error

	// BeforeCommit is a test seam called inside the scan transaction after
	// every write and before the checkpoint commits. An error rolls it back.
	BeforeCommit func() error
}

// Hook is the plug-in point of one candidate kind that needs its own durable
// observations and eligibility rules. Observe is pure. Persist and Gate run
// inside the scan transaction, so observations, candidates and the checkpoint
// commit together and a repeated page changes nothing. A Hook never opens a gap
// and never calls a source.
type Hook interface {
	// Observe derives the hook's record of one run. Nil means nothing to store.
	Observe(run learning.Run) any
	// Persist stores an observation. It returns low-cardinality counters and the
	// signatures of candidates its observation may have changed. Those are
	// re-evaluated in the same transaction, so evidence that carries no signal
	// of its own (a counterexample) still takes eligibility back.
	Persist(ctx context.Context, tx pgx.Tx, workspace string, obs any, now time.Time) (HookResult, error)
	// Gate may tighten the shared evaluation of a candidate of its kind. It
	// records the hook's own view of the candidate and returns the result.
	Gate(ctx context.Context, tx pgx.Tx, in GateInput) (learning.Evaluation, error)
	// Detail returns kind-specific metadata for one candidate, or nil.
	Detail(ctx context.Context, tx pgx.Tx, workspace, candidateID string) (any, error)
	// Maintain removes expired hook rows. It is called by Expire.
	Maintain(ctx context.Context, tx pgx.Tx, workspace string, now time.Time) error
}

// HookResult is what a hook reports after storing an observation.
type HookResult struct {
	Counters   map[string]int64
	Signatures []string
}

// GateInput is what a hook sees when a candidate is re-evaluated.
type GateInput struct {
	Workspace   string
	CandidateID string
	Group       learning.Group
	Eval        learning.Evaluation
	// WasEligible is true when the candidate already became eligible.
	WasEligible bool
	Now         time.Time
	Window      time.Duration
	Threshold   int
}

// ReportBuilder builds the gap report of a candidate.
type ReportBuilder func(ctx context.Context, workspace string, c learning.Candidate, st Settings) (domain.GapReport, error)

// FeedbackSource is the feedback classification view of classified feedback. feedback.Discovery
// implements it. Only enumerated classes and typed facts cross this boundary,
// never feedback text.
type FeedbackSource interface {
	// CorrectionClasses stores feedback for the correction events of a page and
	// reports each event's class. An event without stored text has no entry.
	CorrectionClasses(ctx context.Context, events []experience.StoredEvent) (map[string]learning.CorrectionClass, error)
	// NextFacts lists learnable feedback classified after the cursor.
	NextFacts(ctx context.Context, after experience.Cursor, limit int) ([]learning.FeedbackFact, experience.Cursor, error)
}

// New builds a service over the application database connection with the
// default detectors and kinds.
func New(db *postgres.DB, workspace string, cfg config.Learning) *Service {
	kinds := learning.DefaultKinds()
	if cfg.DriftCreatesGap {
		spec := kinds[learning.KindDrift]
		spec.CreatesGap, spec.Handoff = true, ""
		kinds[learning.KindDrift] = spec
	}
	svc := &Service{
		DB: db, WorkspaceID: workspace, Experience: experience.Store{DB: db},
		Settings: SettingsFrom(cfg, kinds), Detectors: learning.DefaultDetectors(), Kinds: kinds,
	}
	svc.Reports = map[learning.Kind]ReportBuilder{learning.KindConflict: svc.conflictReport}
	return svc
}

// Enabled reports whether discovery is configured on and backed by a store.
func (s *Service) Enabled() bool {
	return s != nil && s.Settings.Enabled && s.DB != nil
}

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) ready() error {
	if s == nil || s.DB == nil || s.Experience.DB == nil || s.WorkspaceID == "" {
		return ErrNotConfigured
	}
	return nil
}

// Checkpoint is the persisted position of the detector.
type Checkpoint struct {
	Cursor        experience.Cursor
	Scans         int64
	EventsScanned int64
	LastScanAt    *time.Time
	Counters      map[string]int64
}

func (s *Service) loadCheckpoint(ctx context.Context, tx pgx.Tx, forUpdate bool) (Checkpoint, error) {
	return s.loadNamedCheckpoint(ctx, tx, DetectorName, forUpdate)
}

func (s *Service) loadNamedCheckpoint(ctx context.Context, tx pgx.Tx, name string, forUpdate bool) (Checkpoint, error) {
	query := `SELECT cursor_received_at, coalesce(cursor_event_id::text,''), scans, events_scanned, counters, last_scan_at
		FROM detector_checkpoints WHERE workspace_id=$1 AND detector=$2 AND detector_version=$3`
	if forUpdate {
		query += " FOR UPDATE"
	}
	var cp Checkpoint
	var raw []byte
	var at *time.Time
	var id string
	err := tx.QueryRow(ctx, query, s.WorkspaceID, name, learning.DetectorVersion).
		Scan(&at, &id, &cp.Scans, &cp.EventsScanned, &raw, &cp.LastScanAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		cp.Counters = map[string]int64{}
		return cp, nil
	case err != nil:
		return Checkpoint{}, fmt.Errorf("read checkpoint: %w", err)
	}
	if at != nil {
		cp.Cursor = experience.Cursor{At: at.UTC(), ID: id}
	}
	cp.Counters = map[string]int64{}
	if err := json.Unmarshal(raw, &cp.Counters); err != nil {
		return Checkpoint{}, fmt.Errorf("decode checkpoint counters: %w", err)
	}
	return cp, nil
}

// Checkpoint reads the current detector position.
func (s *Service) Checkpoint(ctx context.Context) (Checkpoint, error) {
	if err := s.ready(); err != nil {
		return Checkpoint{}, err
	}
	var cp Checkpoint
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		cp, err = s.loadCheckpoint(ctx, tx, false)
		return err
	})
	if err != nil {
		return cp, fmt.Errorf("load checkpoint: %w", err)
	}
	return cp, nil
}

func sameCursor(a, b experience.Cursor) bool {
	return a.ID == b.ID && a.At.Equal(b.At)
}

func (s *Service) saveCheckpoint(ctx context.Context, tx pgx.Tx, cp Checkpoint, now time.Time) error {
	return s.saveNamedCheckpoint(ctx, tx, DetectorName, cp, now)
}

func (s *Service) saveNamedCheckpoint(ctx context.Context, tx pgx.Tx, name string, cp Checkpoint, now time.Time) error {
	counters, err := json.Marshal(cp.Counters)
	if err != nil {
		return fmt.Errorf("encode checkpoint counters: %w", err)
	}
	var at *time.Time
	var id *string
	if !cp.Cursor.IsZero() {
		t, i := cp.Cursor.At.UTC(), cp.Cursor.ID
		at, id = &t, &i
	}
	_, err = tx.Exec(ctx, `INSERT INTO detector_checkpoints(workspace_id,detector,detector_version,cursor_received_at,cursor_event_id,scans,events_scanned,counters,last_scan_at,updated_at)
		VALUES($1,$2,$3,$4,$5::uuid,$6,$7,$8,$9,$9)
		ON CONFLICT (workspace_id,detector,detector_version) DO UPDATE SET cursor_received_at=$4,cursor_event_id=$5::uuid,
		scans=$6,events_scanned=$7,counters=$8,last_scan_at=$9,updated_at=$9`,
		s.WorkspaceID, name, learning.DetectorVersion, at, id, cp.Scans, cp.EventsScanned, counters, now)
	if err != nil {
		return fmt.Errorf("save checkpoint: %w", err)
	}
	return nil
}
