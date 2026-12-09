// Command factory-worker runs the curator workflow.
// Its activities need the database, pinned source
// evidence, and a GitHub App installation token.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	gov "github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
)

func main() {
	logH, levelOK := logHandler(os.Getenv("AKF_LOG_FORMAT"), os.Getenv("AKF_LOG_LEVEL"))
	log := slog.New(logH)
	if !levelOK {
		log.Warn("AKF_LOG_LEVEL is not debug, info, warn or error; logging at info")
	}
	log.Info("factory-worker", "version", buildinfo.Version)
	if len(os.Args) > 1 && os.Args[1] == "--check" {
		return
	}
	// run returns instead of exiting so its deferred closes (signal handler,
	// telemetry flush, Temporal client, database pool) run before the exit.
	if err := run(log); err != nil {
		logStartError(log, err)
		os.Exit(1)
	}
}

// startError carries the log message of the step that failed, so main logs
// the same line the step logged before it exited the process itself.
type startError struct {
	msg string
	err error
}

func (e *startError) Error() string {
	if e.err == nil {
		return e.msg
	}
	return e.msg + ": " + e.err.Error()
}

func (e *startError) Unwrap() error { return e.err }

// fail tags err with the log message of its step.
func fail(msg string, err error) error { return &startError{msg: msg, err: err} }

// logStartError logs err under its step's message, or under
// "factory-worker" when it carries none.
func logStartError(log *slog.Logger, err error) {
	var se *startError
	switch {
	case !errors.As(err, &se):
		log.Error("factory-worker", "err", err)
	case se.err == nil:
		log.Error(se.msg)
	default:
		log.Error(se.msg, "err", se.err)
	}
}

// otelFlushTimeout bounds the telemetry flush at exit, which runs after the
// process context has been cancelled.
const otelFlushTimeout = 5 * time.Second

// run wires the worker and polls until the process is signalled. Every return
// runs the deferred cleanup; a non-nil error makes main exit with status 1.
func run(log *slog.Logger) error {
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		log.Info("TEMPORAL_ADDRESS is unset; worker is idle")
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		<-ctx.Done()
		return nil
	}
	cfg, err := config.Load(os.Getenv("AKF_CONFIG"), os.Getenv)
	if err == nil {
		cfg.ApplyWorkerDatabaseDefaults()
	}
	if err != nil {
		return fail("config", err)
	}
	if cfg.Dev {
		logDevMode(log)
	}
	for _, warning := range cfg.Warnings {
		log.Warn(warning)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
		return fail("audit key", err)
	}
	if cfg.DatabaseURL == "" {
		return fail("AKF_DATABASE_URL is required to run activities", nil)
	}
	workerCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopOTEL, err := otelx.Start(workerCtx, "factory-worker")
	if err != nil {
		return fail("opentelemetry", err)
	}
	defer func() {
		// workerCtx is cancelled by now; the flush needs its own bounded deadline.
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(workerCtx), otelFlushTimeout)
		defer cancel()
		if err := stopOTEL(flushCtx); err != nil {
			log.Warn("opentelemetry shutdown", "err", err)
		}
	}()
	ctx := workerCtx
	rules, err := workflows.RulesFromConfig(cfg)
	if err != nil {
		return fail("rules", err)
	}
	reminder, park, err := cfg.Curation.ReviewWindows()
	if err != nil {
		return fail("review windows", err)
	}

	// Invalid configuration stops the process. An unreachable dependency does
	// not: the worker retries it with bounded backoff while /readyz reports
	// not ready, so a slow Postgres, GitHub or Temporal does not crashloop it.
	retry, err := startupRetryFromEnv(os.Getenv)
	if err != nil {
		return fail("startup retry", err)
	}
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return fail("AKF_DATABASE_URL is not a valid Postgres URL", nil)
	}
	temporalOptions, err := workflows.TemporalFromLookup(os.Getenv).Options()
	if err != nil {
		return fail("temporal", err)
	}
	gate := &readiness{}
	telemetry.ProcessReady.Set(0)
	health := telemetry.Health{Ready: gate.Ready}
	// AKF_HEALTH_ADDR serves /healthz and /readyz only, for probes. The scrape
	// endpoint also answers both and keeps its token rule.
	if err := telemetry.ServeHealth(workerCtx, log, os.Getenv("AKF_HEALTH_ADDR"), health); err != nil {
		return fail("health endpoint", err)
	}
	if err := telemetry.Serve(workerCtx, log, os.Getenv("AKF_METRICS_ADDR"), os.Getenv("AKF_METRICS_TOKEN"), health); err != nil {
		return fail("metrics endpoint", err)
	}

	var db *postgres.DB
	if err := retry.do(ctx, log, "database", func(ctx context.Context) error {
		var err error
		db, err = postgres.OpenWith(ctx, cfg.DatabaseURL, postgres.Options{MaxConns: cfg.Database.MaxConns, StatementTimeout: cfg.Database.StatementTimeout})
		return err
	}, nil); err != nil {
		return fail("database", err)
	}
	defer db.Close()
	// Deferred after db.Close so it runs first: the pollers on workerCtx stop
	// before the pool waits for their connections. stop is idempotent.
	defer stop()
	db.Retention = cfg.Retention.Policy()
	go telemetry.WatchPool(workerCtx, 15*time.Second, db.PoolSnapshot)
	if err := db.CheckUnprivileged(ctx); err != nil && !cfg.Dev {
		return fail("database role", err)
	}
	knowledge, ranking, err := rankedIndex(db)
	if err != nil {
		return fail("search configuration", err)
	}
	engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
	if err != nil {
		return fail("embeddings", err)
	}
	releases, err := runtime.NewPublication(cfg, db, knowledge, os.Getenv)
	if err != nil {
		return fail("github app", err)
	}
	// The ruleset check is retried, not skipped: the worker does no work and
	// stays not ready until a ruleset the App cannot bypass is seen.
	telemetry.BranchRulesetProtected.Set(0)
	if err := retry.do(ctx, log, "forge", func(ctx context.Context) error {
		check, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return verifyForge(check, log, releases.Forge, os.Getenv, cfg.Publication.AutoMergeNonSkill)
	}, func(err error) bool { return errors.Is(err, errForgeConfig) }); err != nil {
		return fail("branch ruleset", err)
	}
	telemetry.BranchRulesetProtected.Set(1)
	var temporalClient client.Client
	if err := retry.do(ctx, log, "temporal", func(context.Context) error {
		var err error
		temporalClient, err = client.Dial(temporalOptions)
		return err
	}, nil); err != nil {
		return fail("temporal", err)
	}
	defer temporalClient.Close()
	queue := workflows.AttemptQueue(os.Getenv("TEMPORAL_TASK_QUEUE"), cfg.Workspace.ID)
	w := buildWorker(temporalClient, queue)
	if cfg.Embeddings.Provider != "" {
		w.RegisterWorkflow(workflows.ReembedWorkspaceWorkflow)
		w.RegisterActivity(&workflows.ReembedActivities{Index: knowledge, Engine: engine, BoundWorkspace: cfg.Workspace.ID, Batch: cfg.Embeddings.BatchSize})
		if err := ensureSchedule(ctx, temporalClient, queue, "akf-reembed-"+cfg.Workspace.ID, workflows.ReembedWorkspaceWorkflow, cfg.Embeddings.Interval,
			workflows.ReembedInput{WorkspaceID: cfg.Workspace.ID, BatchSize: cfg.Embeddings.BatchSize}, false); err != nil {
			log.Error("reembed schedule", "err", err)
		}
	}
	attempts := runtime.NewInvestigationStore(cfg, db)
	starter := workflows.AttemptStarter{Client: temporalClient, Queue: queue, Store: attempts}
	if err := ensureCurationSchedule(ctx, temporalClient, queue, cfg.Workspace.ID); err != nil {
		log.Error("curation schedule", "err", err)
	}

	_, fetches, _ := cfg.Curation.Limits()
	contractPolicy, err := cfg.DataAccess.Policy()
	if err != nil {
		return fail("data access policy", err)
	}
	steps := workflows.Steps{
		AutoMerge: publish.AutoMergePolicy{
			Enabled:  cfg.Publication.AutoMergeNonSkill,
			Killed:   envOn(os.Getenv("AKF_AUTO_MERGE_KILL")),
			MaxFiles: cfg.Publication.AutoMergeMaxFiles,
			MaxBytes: cfg.Publication.AutoMergeMaxBytes,
		},
		DataAccess:       contractPolicy,
		Workspace:        cfg.Workspace.ID,
		Gaps:             gaps.NewService(db),
		DB:               db,
		Publication:      releases,
		Publisher:        releases.Forge,
		Rules:            rules,
		MaxSourceFetches: fetches,
		FetchEvidence: func(ctx context.Context, check investigation.SourceCheck) ([]curator.Evidence, []investigation.Skip, error) {
			return workflows.PinnedEvidence(ctx, cfg, os.Getenv, check)
		},
		Feedback: &feedback.Store{DB: db},
	}
	agentic, err := agenticFromConfig(cfg, attempts, log)
	if err != nil {
		return fail("curator", err)
	}
	if opts := cfg.Learning.Procedure(); opts.Enabled {
		// Procedure mining (KF-30). The synthesis is deterministic and reads
		// only the pinned tree and the allowed sources.
		store := &procedure.Store{DB: db, Workspace: cfg.Workspace.ID}
		agentic.Procedures = procedure.Synth{Policy: procedure.NewPolicy(opts.Tools), Owner: cfg.Workspace.KnowledgeOwner}
		agentic.ProcedureSource = store
		steps.Procedures = store
	}
	var driftScanner *discovery.Service
	governance, err := runtime.NewGovernance(cfg, db)
	if err != nil {
		return fail("lifecycle policy", err)
	}
	steps.KnowledgeScan = func(ctx context.Context) error {
		if _, err := governance.Scan(ctx); err != nil && !errors.Is(err, gov.ErrNoRelease) && !errors.Is(err, gov.ErrStale) {
			return err
		}
		if _, err := governance.Schedule(ctx); err != nil && !errors.Is(err, gov.ErrNoRelease) {
			return err
		}
		if driftScanner != nil {
			if _, err := driftScanner.ScanConflicts(ctx); err != nil && !errors.Is(err, discovery.ErrDisabled) {
				return err
			}
		}
		return nil
	}
	if cfg.Learning.DiscoveryEnabled {
		paused := os.Getenv("AKF_PAUSE_INTAKE") == "1"
		discoverer := discovery.New(db, cfg.Workspace.ID, cfg.Learning)
		driftScanner = discoverer
		discoverer.Gaps, discoverer.Starter, discoverer.Effects, discoverer.Paused = gaps.NewService(db), starter, releases, paused
		discoverer.Feedback = feedbackDiscovery(db, cfg, agentic)
		procedure.Enable(discoverer, cfg.Learning)
		w.RegisterWorkflow(workflows.DiscoverLearningWorkflow)
		w.RegisterActivity(&workflows.DiscoveryActivities{Service: discoverer})
		if !paused {
			if err := createSchedule(ctx, temporalClient, workflows.DiscoverySchedule(cfg.Workspace.ID, queue, discoverer.Settings.Interval)); err != nil {
				log.Error("discovery schedule", "err", err)
			}
		}
	}
	if err := registerSources(ctx, log, w, temporalClient, queue, cfg, db, driftScanner); err != nil {
		return fail("sources", err)
	}
	w.RegisterActivity(&workflows.InvestigationActivities{Store: attempts, Steps: steps, Starter: starter, Reminder: reminder, ParkAfter: park, PauseIntake: os.Getenv("AKF_PAUSE_INTAKE") == "1", Agentic: agentic, BoundWorkspace: cfg.Workspace.ID, Escalation: reviewEscalation(cfg)})
	go pollPublications(workerCtx, log, releases)
	go samplePublicationQueue(workerCtx, log, db, cfg.Workspace.ID, 30*time.Second)
	if err := startNotifications(workerCtx, log, cfg, db); err != nil {
		return fail("notifications", err)
	}
	if os.Getenv("AKF_PAUSE_INTAKE") != "1" {
		go pollInvestigations(workerCtx, log, starter)
	}
	log.Info("polling", "queue", queue, "rules", len(rules))
	go enqueueReconciliation(workerCtx, log, releases, cfg.Publication.AutoMergeNonSkill)

	// From here /readyz pings the database and Temporal and returns no detail.
	gate.set(workerReady(db, temporalClient))
	if err := w.Run(worker.InterruptCh()); err != nil {
		return fail("worker", err)
	}
	return nil
}

// registerSources reconciles the source registry with the configuration and
// schedules the incremental sync. Nothing is scheduled when no source has an
// id: such a source cannot be registered and is never authority.
func registerSources(ctx context.Context, log *slog.Logger, w worker.Worker, c client.Client, queue string, cfg config.Config, db *postgres.DB, drift *discovery.Service) error {
	syncer := runtime.NewSyncer(cfg, db, os.Getenv)
	ids := syncer.SourceIDs()
	if len(ids) == 0 {
		return nil
	}
	reg, err := syncer.Reconcile(ctx, cfg.Sources)
	if err != nil {
		return fmt.Errorf("reconcile sources: %w", err)
	}
	log.Info("sources", "registered", reg.Registered, "updated", reg.Updated, "retired", reg.Retired, "revoked", reg.Revoked)
	w.RegisterWorkflow(workflows.SyncSourcesWorkflow)
	w.RegisterActivity(&workflows.SourceActivities{Syncer: syncer, Drift: drift})
	every := config.SourceDefaultPoll
	for _, src := range cfg.Sources {
		if src.ID != "" && src.WorkspaceShareable && src.Poll() < every {
			every = src.Poll()
		}
	}
	if os.Getenv("AKF_PAUSE_INTAKE") == "1" {
		return nil
	}
	return createSchedule(ctx, c, workflows.SourcesSchedule(cfg.Workspace.ID, queue, every))
}

// agenticFromConfig builds the bounded curator settings. A model provider is
// created only when curation.model.enabled is set. An API key in the
// environment does not enable anything by itself.
func agenticFromConfig(cfg config.Config, attempts investigation.Store, log *slog.Logger) (*workflows.Agentic, error) {
	budget, err := workflows.BudgetFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("curation budget: %w", err)
	}
	agentic := &workflows.Agentic{Store: attempts, Budget: budget, Paths: curator.PathPolicy{AllowedPrefixes: cfg.Curation.AllowedPaths}}
	mc := cfg.Curation.Model
	key, keyErr := mc.ModelAPIKey(os.Getenv)
	if mc == nil || !mc.Enabled {
		if keyErr == nil {
			log.Warn("a model API key is set but curation.model.enabled is not, so no model is used", "credential_ref", mc.ModelCredentialRef())
		}
		return agentic, nil
	}
	if keyErr != nil {
		return nil, fmt.Errorf("curation.model.enabled needs an API key: %w", keyErr)
	}
	agentic.Provider = &model.OpenAI{BaseURL: firstNonEmpty(os.Getenv("AKF_MODEL_BASE_URL"), mc.BaseURL, "https://api.openai.com/v1"), APIKey: key.Reveal(),
		Model: firstNonEmpty(os.Getenv("AKF_MODEL_NAME"), mc.Name), AllowPersonalData: mc.AllowPersonalData, AllowedHosts: mc.AllowedHosts}
	agentic.Policy = curator.ModelPolicy{Enabled: true, AllowDataTransfer: mc.AllowDataTransfer, AllowPersonalData: mc.AllowPersonalData}
	if !mc.AllowDataTransfer {
		log.Warn("curation.model.allow_data_transfer is false, so the model will not receive content and attempts will abstain")
	}
	return agentic, nil
}

// feedbackDiscovery connects classified feedback to discovery. The model
// classifier exists only when feedback.model_classifier is set and the curator
// model is enabled with data transfer allowed. Otherwise the deterministic
// rules decide alone and no text leaves the process.
func feedbackDiscovery(db *postgres.DB, cfg config.Config, agentic *workflows.Agentic) feedback.Discovery {
	d := feedback.Discovery{Store: feedback.Store{DB: db}, Workspace: cfg.Workspace.ID}
	if cfg.Feedback.ModelClassifier && agentic != nil && agentic.Provider != nil {
		provider := agentic.Provider
		d.Model = feedback.CompleterClassifier{Complete: func(ctx context.Context, system, user string, maxTokens int) (string, error) {
			resp, err := provider.Complete(ctx, curator.CompletionRequest{System: system, User: user, MaxTokens: maxTokens})
			return resp.Text, err
		}}
		d.ModelPolicy = feedback.ModelPolicy{Enabled: agentic.Policy.Enabled, AllowDataTransfer: agentic.Policy.AllowDataTransfer, MaxCalls: cfg.Feedback.ModelMaxCalls,
			AllowPersonalData: agentic.Policy.AllowPersonalData}
	}
	return d
}

// workerStopTimeout is how long a stopping worker lets in-flight activities
// finish. It stays below the Helm chart's 120s termination grace period, so
// SIGTERM drains activities instead of abandoning them to a timeout.
const workerStopTimeout = 100 * time.Second

func workerOptions() worker.Options {
	return worker.Options{WorkerStopTimeout: workerStopTimeout}
}

func buildWorker(c client.Client, queue string) worker.Worker {
	w := worker.New(c, queue, workerOptions())
	w.RegisterWorkflow(workflows.InvestigateGapWorkflow)
	w.RegisterWorkflow(workflows.DrainInvestigationsWorkflow)
	w.RegisterWorkflow(workflows.RetainWorkspaceWorkflow)
	return w
}

type pinger interface {
	Ping(context.Context) error
}

func workerReady(db pinger, temporal client.Client) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			return err
		}
		_, err := temporal.CheckHealth(ctx, &client.CheckHealthRequest{})
		return err
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// rankedIndex builds the index with the ranking configuration of the
// environment, the same one factoryd and the release gate use.
func rankedIndex(db *postgres.DB) (*index.Service, retrieval.Config, error) {
	return retrieval.NewIndex(db, os.Getenv)
}

func ensureCurationSchedule(ctx context.Context, c client.Client, queue, workspace string) error {
	every := 24 * time.Hour
	if raw := os.Getenv("CURATION_INTERVAL"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return err
		}
		every = parsed
	}
	// AKF_PAUSE_INTAKE pauses the curation schedule, so an existing one stops
	// draining investigations. Retention and re-embedding are not intake: they
	// keep running, and a pause the intake flag left on them is lifted.
	paused := os.Getenv("AKF_PAUSE_INTAKE") == "1"
	if err := ensureSchedule(ctx, c, queue, "akf-curation-"+workspace, workflows.DrainInvestigationsWorkflow, every,
		workflows.DrainInvestigationsInput{WorkspaceID: workspace}, paused); err != nil {
		return err
	}
	return ensureSchedule(ctx, c, queue, "akf-retention-"+workspace, workflows.RetainWorkspaceWorkflow, 24*time.Hour, workspace, false)
}

// ensureSchedule reconciles a schedule with the current spec. paused pauses
// it with the intake note. An operator pause with a different note is left
// paused.
func ensureSchedule(ctx context.Context, c client.Client, queue, id string, fn any, every time.Duration, arg any, paused bool) error {
	return reconcileSchedule(ctx, c.ScheduleClient(), client.ScheduleOptions{
		ID: id, Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP,
		Spec:   client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: every}}},
		Action: &client.ScheduleWorkflowAction{ID: id, Workflow: fn, TaskQueue: queue, Args: []any{arg}},
	}, paused)
}

// createSchedule reconciles an intake schedule with the current spec.
// AKF_PAUSE_INTAKE pauses it.
func createSchedule(ctx context.Context, c client.Client, opts client.ScheduleOptions) error {
	return reconcileSchedule(ctx, c.ScheduleClient(), opts, os.Getenv("AKF_PAUSE_INTAKE") == "1")
}

const pauseNote = "AKF_PAUSE_INTAKE"

func reconcileSchedule(ctx context.Context, sc client.ScheduleClient, opts client.ScheduleOptions, paused bool) error {
	_, err := sc.Create(ctx, opts)
	var existing *serviceerror.AlreadyExists
	if err != nil && !errors.As(err, &existing) && !errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
		return fmt.Errorf("create schedule: %w", err)
	}
	handle := sc.GetHandle(ctx, opts.ID)
	if err == nil {
		if paused {
			return handle.Pause(ctx, client.SchedulePauseOptions{Note: pauseNote})
		}
		return nil
	}
	desc, err := handle.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe schedule: %w", err)
	}
	if scheduleChanged(desc, opts) {
		if err := handle.Update(ctx, client.ScheduleUpdateOptions{DoUpdate: func(client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			return &client.ScheduleUpdate{Schedule: &client.Schedule{Action: opts.Action, Spec: &opts.Spec, Policy: &client.SchedulePolicies{Overlap: opts.Overlap}}}, nil
		}}); err != nil {
			return fmt.Errorf("update schedule: %w", err)
		}
	}
	state := desc.Schedule.State
	if paused {
		return handle.Pause(ctx, client.SchedulePauseOptions{Note: pauseNote})
	}
	if state != nil && state.Paused && state.Note == pauseNote {
		return handle.Unpause(ctx, client.ScheduleUnpauseOptions{Note: pauseNote})
	}
	return nil
}

func scheduleChanged(desc *client.ScheduleDescription, opts client.ScheduleOptions) bool {
	if desc == nil || desc.Schedule.Spec == nil || len(desc.Schedule.Spec.Intervals) == 0 || len(opts.Spec.Intervals) == 0 {
		return true
	}
	if desc.Schedule.Spec.Intervals[0].Every != opts.Spec.Intervals[0].Every {
		return true
	}
	got, ok := desc.Schedule.Action.(*client.ScheduleWorkflowAction)
	want, okWant := opts.Action.(*client.ScheduleWorkflowAction)
	if !ok || !okWant {
		return true
	}
	if got.TaskQueue != want.TaskQueue {
		return true
	}
	// Workflow is a function on the client and a name after Describe. Compare
	// only when both sides are strings so a function value is never compared.
	named, namedOK := got.Workflow.(string)
	wantName, wantOK := want.Workflow.(string)
	return namedOK && wantOK && named != wantName
}

// reconcileEvery is how often the worker looks for attempts whose workflow
// closed without ending them.
const reconcileEvery = 5 * time.Minute

// reconcileBackoff is the wait after reconciliation failed to list the live
// attempts.
const reconcileBackoff = 30 * time.Second

func pollInvestigations(ctx context.Context, log *slog.Logger, starter workflows.AttemptStarter) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	nextReconcile := time.Now().Add(time.Minute)
	// cursor rotates reconciliation through every live attempt across ticks:
	// one page per tick, resuming where the last tick stopped.
	cursor := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := starter.Dispatch(run)
			cancel()
			if err != nil {
				log.Warn("attempt dispatch incomplete", "err", err)
			}
			if time.Now().Before(nextReconcile) {
				continue
			}
			run, cancel = context.WithTimeout(ctx, time.Minute)
			cursor, err = starter.Reconcile(run, cursor)
			cancel()
			// More pages are visited on the next ticks; a full pass waits
			// reconcileEvery before it starts again.
			if cursor == "" {
				nextReconcile = time.Now().Add(reconcileEvery)
			}
			// A failed listing is retried after reconcileBackoff, not on
			// the next tick, so an unreachable database is not hammered.
			if errors.Is(err, workflows.ErrReconcileList) {
				nextReconcile = time.Now().Add(reconcileBackoff)
			}
			if err != nil {
				log.Warn("attempt reconciliation incomplete", "err", err)
			}
		}
	}
}

func enqueueReconciliation(ctx context.Context, log *slog.Logger, service *publication.Service, autoMerge bool) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	nextRules := time.Now().Add(6 * time.Hour)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := service.RequestRelease(run, publication.Request{Trigger: "reconcile"})
			cancel()
			if err != nil {
				log.Warn("publication reconciliation enqueue incomplete")
			}
			if time.Now().Before(nextRules) {
				continue
			}
			nextRules = time.Now().Add(6 * time.Hour)
			check, cancelCheck := context.WithTimeout(ctx, 30*time.Second)
			err = verifyForge(check, log, service.Forge, os.Getenv, autoMerge)
			cancelCheck()
			if err != nil {
				log.Error("branch ruleset", "err", err)
				telemetry.BranchRulesetProtected.Set(0)
				continue
			}
			telemetry.BranchRulesetProtected.Set(1)
		}
	}
}

// verifyForge refuses to run unless a ruleset on the default branch blocks the
// App. AKF_REQUIRE_BRANCH_RULESET defaults to 1. 0 is accepted only with AKF_DEV.
// When non-skill auto-merge is configured, the same check also requires code
// owners on skills and scripts, required status checks, and zero blanket
// approvals. The App must still be unable to bypass. The kill switch does not
// relax the check.
func verifyForge(ctx context.Context, log *slog.Logger, forge publish.Forge, getenv func(string) string, autoMerge bool) error {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	require := getenv("AKF_REQUIRE_BRANCH_RULESET")
	if require == "" {
		require = "1"
	}
	if require == "0" {
		if !envOn(getenv("AKF_DEV")) {
			return fmt.Errorf("%w: AKF_REQUIRE_BRANCH_RULESET=0 is allowed only when AKF_DEV is on", errForgeConfig)
		}
		log.Warn("branch ruleset check disabled")
		return nil
	}
	gh, ok := forge.(*publish.GitHub)
	if !ok || gh == nil {
		return fmt.Errorf("%w: branch ruleset check requires the GitHub App forge", errForgeConfig)
	}
	if autoMerge && envOn(getenv("AKF_AUTO_MERGE_KILL")) {
		log.Warn("non-skill auto-merge kill switch is on")
	}
	return gh.VerifyPublicationRules(ctx, publish.RulesPolicy{AutoMergeNonSkill: autoMerge})
}

func envOn(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func notePublication(log *slog.Logger, err error) {
	if err != nil && !errors.Is(err, publication.ErrHeld) && !errors.Is(err, context.Canceled) {
		log.Warn("publication operation incomplete", "err", err)
	}
}

func pollPublications(ctx context.Context, log *slog.Logger, service *publication.Service) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run, cancel := context.WithTimeout(ctx, 4*time.Minute)
			_, err := service.Process(run)
			cancel()
			notePublication(log, err)
		}
	}
}

// logHandler returns a JSON handler when format is "json" and text otherwise.
// level is AKF_LOG_LEVEL: debug, info, warn or error, empty meaning info.
// Any other value logs at info and returns false so the caller can warn.
func logHandler(format, level string) (slog.Handler, bool) {
	var lvl slog.Level
	ok := true
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "", "info":
		lvl = slog.LevelInfo
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl, ok = slog.LevelInfo, false
	}
	opts := &slog.HandlerOptions{Level: lvl}
	if format == "json" {
		return slog.NewJSONHandler(os.Stderr, opts), ok
	}
	return slog.NewTextHandler(os.Stderr, opts), ok
}

// logDevMode reports that AKF_DEV is on. It logs at error level, the highest,
// so AKF_LOG_LEVEL=error cannot hide it: it is a warning about the process's
// own configuration, not a failed request.
func logDevMode(log *slog.Logger) {
	log.Error("WARNING: AKF_DEV is enabled; the database role check, the branch ruleset opt-out and loopback source hosts are relaxed and must not be used in production")
}
