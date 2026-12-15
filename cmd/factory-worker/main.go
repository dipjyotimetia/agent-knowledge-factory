// Command factory-worker runs the curator workflow.
// Its activities need the database, pinned source
// evidence, and a GitHub App installation token.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/jackc/pgx/v5/pgxpool"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/proto"
)

func main() {
	// run logs its own error; main only sets the exit status.
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stderr); err != nil {
		os.Exit(1)
	}
}

// run runs the worker until ctx ends or the process is signalled. args is
// empty or "--check", which only logs the version. getenv is the only way run
// and what it calls read the environment, and stderr receives the log. run
// reports its own error on stderr before it returns it. It returns instead of
// exiting so its deferred closes (signal handler, telemetry flush, Temporal
// client, database pool) run first.
func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	logH, levelOK := logHandler(stderr, getenv("AKF_LOG_FORMAT"), getenv("AKF_LOG_LEVEL"))
	log := slog.New(logH)
	// Code that has no handler logger in scope (source sync, discovery
	// dispatch, the model client) logs through the default; make it the
	// configured one so AKF_LOG_FORMAT and AKF_LOG_LEVEL apply to it too.
	slog.SetDefault(log)
	if !levelOK {
		log.Warn("AKF_LOG_LEVEL is not debug, info, warn or error; logging at info")
	}
	log.Info("factory-worker", "version", buildinfo.Version)
	if len(args) > 0 && args[0] == "--check" {
		return nil
	}
	if err := work(ctx, log, getenv); err != nil {
		logStartError(log, err)
		return err
	}
	return nil
}

// startError carries the log message of the step that failed, so run logs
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

// loopStopTimeout bounds how long a stopping worker waits for its background
// loops after cancelling them. A loop stops at its next context check; one
// that does not is abandoned so the process still exits.
const loopStopTimeout = 15 * time.Second

// otelFlushTimeout bounds the telemetry flush at exit, which runs after the
// process context has been cancelled.
const otelFlushTimeout = 5 * time.Second

// work wires the worker and polls until parent ends or the process is
// signalled. Every return runs the deferred cleanup.
func work(parent context.Context, log *slog.Logger, getenv func(string) string) error {
	return workWithPublication(parent, log, getenv, runtime.NewPublication)
}

// The builder lets the startup integration test use a synthetic forge while
// exercising the real process, database, HTTP ingress and publication loop.
func workWithPublication(parent context.Context, log *slog.Logger, getenv func(string) string,
	buildPublication func(config.Config, *postgres.DB, *index.Service, func(string) string) (*publication.Service, error),
) error {
	// Load validates every setting, AKF_WORKER_STOP_TIMEOUT,
	// AKF_STARTUP_RETRY_TIMEOUT, the listeners and TEMPORAL_* included, so
	// even an idle worker refuses a malformed value.
	cfg, err := runtime.LoadConfig(getenv("AKF_CONFIG"), getenv)
	if err != nil {
		return fail("config", err)
	}
	if cfg.RetrievalOnly() {
		// Nothing in a retrieval-only deployment is queued for a worker; a
		// worker here would only hold credentials the profile refuses.
		return fail("config", errors.New("the retrieval profile runs no worker; unset AKF_PROFILE or use the factory profile"))
	}
	// Before the idle branch: the factory profile needs Temporal, so its
	// worker must not idle without it.
	if err := cfg.ValidateProfile(getenv); err != nil {
		return fail("config", err)
	}
	if cfg.Temporal.Address == "" {
		log.Info("TEMPORAL_ADDRESS is unset; worker is idle")
		proc := cliutil.Start(parent)
		defer proc.Stop()
		<-proc.Context().Done()
		return nil
	}
	cfg.ApplyWorkerDatabaseDefaults()
	if cfg.Dev {
		logDevMode(log)
	}
	for _, warning := range cfg.Warnings {
		log.Warn(warning)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), getenv); err != nil {
		return fail("audit key", err)
	}
	if cfg.DatabaseURL == "" {
		return fail("AKF_DATABASE_URL is required to run activities", nil)
	}
	// proc's context ends on SIGINT, SIGTERM or a listener that fails after
	// startup. Goroutines that use the database or the Temporal client run on
	// loops; join stops them and waits, at most loopStopTimeout, and is
	// deferred after each of those closes so it runs before them.
	proc := cliutil.Start(parent)
	defer proc.Stop()
	workerCtx := proc.Context()
	loops := &proc.Loops
	join := func() { proc.Join(log, loopStopTimeout) }
	defer join()
	stopOTEL, err := otelx.Start(workerCtx, "factory-worker", getenv)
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
	retry := newStartupRetry(cfg.Process.StartupRetryTimeout)
	if _, err := pgxpool.ParseConfig(cfg.DatabaseURL); err != nil {
		return fail("AKF_DATABASE_URL is not a valid Postgres URL", nil)
	}
	temporalOptions, err := workflows.TemporalFromConfig(cfg.Temporal).Options()
	if err != nil {
		return fail("temporal", err)
	}
	gate := &readiness{}
	telemetry.ProcessReady.Set(0)
	publicationGate := &readiness{}
	health := telemetry.Health{Ready: gate.Ready, PublicationReady: publicationGate.Ready}
	// AKF_HEALTH_ADDR serves /healthz and /readyz only, for probes. The scrape
	// endpoint also answers both and keeps its token rule.
	if err := telemetry.ServeHealth(workerCtx, loops, proc.Fail, log, cfg.Process.HealthAddr, health); err != nil {
		return fail("health endpoint", err)
	}
	if err := telemetry.Serve(workerCtx, loops, proc.Fail, log, cfg.Process.MetricsAddr, cfg.Process.MetricsToken.Reveal(), health); err != nil {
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
	// join runs before db.Close, so no loop or listener still uses the
	// database when it closes.
	defer join()
	db.Retention = runtime.RetentionPolicy(cfg.Retention)
	loops.Go(func() { telemetry.WatchPool(workerCtx, 15*time.Second, db.PoolSnapshot) })
	if err := db.CheckUnprivileged(ctx); err != nil && !cfg.Dev {
		return fail("database role", err)
	}
	if cfg.Database.Preflight {
		// A failed check is configuration, not a slow dependency: the worker
		// stops instead of retrying.
		if err := runtime.RequireDatabasePreflight(ctx, db, getenv, nil); err != nil {
			return fail("database preflight", err)
		}
	}
	knowledge, ranking, err := rankedIndex(cfg, db, getenv)
	if err != nil {
		return fail("search configuration", err)
	}
	engine, err := embeddings.Build(cfg.Embeddings, ranking, getenv)
	if err != nil {
		return fail("embeddings", err)
	}
	releases, err := buildPublication(cfg, db, knowledge, getenv)
	if err != nil {
		return fail("github app", err)
	}
	// The ruleset check is retried, not skipped: the worker does no work and
	// stays not ready until a ruleset the App cannot bypass is seen.
	telemetry.BranchRulesetProtected.Set(0)
	if err := retry.do(ctx, log, "forge", func(ctx context.Context) error {
		check, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return verifyForge(check, log, releases.Forge, rulesetPolicyOf(cfg))
	}, func(err error) bool { return errors.Is(err, errForgeConfig) }); err != nil {
		return fail("branch ruleset", err)
	}
	telemetry.BranchRulesetProtected.Set(1)
	// Apply source registration changes before any candidate can be promoted.
	// Registry reconciliation uses PostgreSQL only; Temporal is needed to sync
	// source contents, not to withdraw the authority of a retired source.
	syncer := runtime.NewSyncer(cfg, db, getenv)
	reg, err := syncer.Reconcile(ctx, cfg.Sources)
	if err != nil {
		return fail("reconcile sources", err)
	}
	log.Info("sources", "registered", reg.Registered, "updated", reg.Updated, "retired", reg.Retired, "revoked", reg.Revoked)
	if err := startNotifications(workerCtx, log, cfg, db, loops, getenv); err != nil {
		return fail("notifications", err)
	}
	loops.Go(func() { pollPublications(workerCtx, log, releases) })
	loops.Go(func() { samplePublicationQueue(workerCtx, log, db, cfg.Workspace.ID, 30*time.Second) })
	loops.Go(func() { enqueueReconciliation(workerCtx, log, releases, rulesetPolicyOf(cfg)) })
	publicationGate.setCheck(db.Ping)

	// Publication is already running. Retry Temporal until shutdown, even
	// when the database/forge startup retry budget is finite. Otherwise a
	// curation outage could repeatedly kill a healthy publication processor.
	temporalRetry := newStartupRetry(0)
	var temporalClient client.Client
	if err := temporalRetry.do(ctx, log, "temporal", func(ctx context.Context) error {
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var err error
		temporalClient, err = client.DialContext(dialCtx, temporalOptions)
		return err
	}, nil); err != nil {
		if stopped := proc.Err(); stopped != nil {
			return fail("worker stopped", stopped)
		}
		if ctx.Err() != nil {
			return nil
		}
		return fail("temporal", err)
	}
	defer temporalClient.Close()
	defer join()
	// A missing schedule holds back curation readiness, not publication.
	reconcile := func(what string, fn func(context.Context) error) error {
		if err := temporalRetry.do(ctx, log, "temporal", func(ctx context.Context) error {
			attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return fn(attempt)
		}, nil); err != nil {
			return fail(what, err)
		}
		return nil
	}
	pauseIntake := cfg.Switches.PauseIntake
	queue := workflows.AttemptQueue(cfg.Temporal.TaskQueue, cfg.Workspace.ID)
	w := buildWorker(temporalClient, queue, cfg.Process.WorkerStopTimeout)
	if cfg.Embeddings.Provider != "" {
		w.RegisterWorkflow(workflows.ReembedWorkspaceWorkflow)
		w.RegisterActivity(&workflows.ReembedActivities{Index: knowledge, Engine: engine, BoundWorkspace: cfg.Workspace.ID, Batch: cfg.Embeddings.BatchSize})
		if err := reconcile("reembed schedule", func(ctx context.Context) error {
			return ensureSchedule(ctx, temporalClient, queue, "akf-reembed-"+cfg.Workspace.ID, workflows.ReembedWorkspaceWorkflow, cfg.Embeddings.Interval,
				workflows.ReembedInput{WorkspaceID: cfg.Workspace.ID, BatchSize: cfg.Embeddings.BatchSize}, false)
		}); err != nil {
			return err
		}
	}
	attempts, err := runtime.InvestigationStore(cfg, db)
	if err != nil {
		return fail("investigation store", err)
	}
	starter := workflows.AttemptStarter{Client: temporalClient, Queue: queue, Store: attempts}
	if err := reconcile("curation schedule", func(ctx context.Context) error {
		return ensureCurationSchedule(ctx, temporalClient, queue, cfg.Workspace.ID, cfg.Switches.CurationInterval, pauseIntake)
	}); err != nil {
		return err
	}

	_, fetches, _ := cfg.Curation.Limits()
	contractPolicy, err := runtime.DataAccessPolicy(cfg.DataAccess)
	if err != nil {
		return fail("data access policy", err)
	}
	steps := workflows.Steps{
		AutoMerge: publish.AutoMergePolicy{
			Enabled:  cfg.Publication.AutoMergeNonSkill,
			Killed:   cfg.Switches.AutoMergeKill,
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
			return workflows.PinnedEvidence(ctx, cfg, getenv, check)
		},
		Feedback: &feedback.Store{DB: db},
	}
	agentic, err := agenticFromConfig(cfg, attempts, log, getenv)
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
		discoverer := discovery.New(db, cfg.Workspace.ID, cfg.Learning)
		driftScanner = discoverer
		discoverer.Gaps, discoverer.Starter, discoverer.Effects, discoverer.Paused = gaps.NewService(db), starter, releases, pauseIntake
		discoverer.Feedback = feedbackDiscovery(db, cfg, agentic)
		procedure.Enable(discoverer, cfg.Learning)
		w.RegisterWorkflow(workflows.DiscoverLearningWorkflow)
		w.RegisterActivity(&workflows.DiscoveryActivities{Service: discoverer})
		if !pauseIntake {
			if err := reconcile("discovery schedule", func(ctx context.Context) error {
				return reconcileSchedule(ctx, temporalClient.ScheduleClient(), workflows.DiscoverySchedule(cfg.Workspace.ID, queue, discoverer.Settings.Interval), false)
			}); err != nil {
				return err
			}
		}
	}
	sourcesSchedule := registerSources(w, queue, cfg, syncer, driftScanner)
	if sourcesSchedule != nil && !pauseIntake {
		if err := reconcile("sources schedule", func(ctx context.Context) error {
			return reconcileSchedule(ctx, temporalClient.ScheduleClient(), *sourcesSchedule, false)
		}); err != nil {
			return err
		}
	}
	w.RegisterActivity(&workflows.InvestigationActivities{Store: attempts, Steps: steps, Starter: starter, Reminder: reminder, ParkAfter: park, PauseIntake: pauseIntake, Agentic: agentic, BoundWorkspace: cfg.Workspace.ID, Escalation: reviewEscalation(cfg), RetentionBatch: cfg.Process.RetentionBatch})
	if !pauseIntake {
		loops.Go(func() { pollInvestigations(workerCtx, log, starter) })
	}
	log.Info("polling", "queue", queue, "rules", len(rules))

	// From here /readyz pings the database and Temporal and returns no detail.
	gate.set(workerReady(db, temporalClient))
	// The worker stops when the process context ends, whatever ended it: a
	// signal, or a listener that failed. worker.InterruptCh would install a
	// second signal handler that nothing else could trigger.
	stopWorker := make(chan any)
	context.AfterFunc(workerCtx, func() { close(stopWorker) })
	if err := w.Run(stopWorker); err != nil {
		return fail("worker", err)
	}
	if err := proc.Err(); err != nil {
		return fail("worker stopped", err)
	}
	return nil
}

// registerSources registers Temporal work for the reconciled source registry.
func registerSources(w worker.Worker, queue string, cfg config.Config, syncer *sources.Syncer, drift *discovery.Service) *client.ScheduleOptions {
	if len(syncer.SourceIDs()) == 0 {
		return nil
	}
	w.RegisterWorkflow(workflows.SyncSourcesWorkflow)
	w.RegisterActivity(&workflows.SourceActivities{Syncer: syncer, Drift: drift})
	every := config.SourceDefaultPoll
	for _, src := range cfg.Sources {
		if src.ID != "" && src.WorkspaceShareable && src.Poll() < every {
			every = src.Poll()
		}
	}
	opts := workflows.SourcesSchedule(cfg.Workspace.ID, queue, every)
	return &opts
}

// agenticFromConfig builds the bounded curator settings. A model provider is
// created only when curation.model.enabled is set. An API key in the
// environment does not enable anything by itself.
func agenticFromConfig(cfg config.Config, attempts investigation.Store, log *slog.Logger, getenv func(string) string) (*workflows.Agentic, error) {
	budget, err := workflows.BudgetFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("curation budget: %w", err)
	}
	agentic := &workflows.Agentic{Store: attempts, Budget: budget, Paths: curator.PathPolicy{AllowedPrefixes: cfg.Curation.AllowedPaths}}
	mc := cfg.Curation.Model
	key, keyErr := mc.ModelAPIKey(getenv)
	if mc == nil || !mc.Enabled {
		if keyErr == nil {
			log.Warn("a model API key is set but curation.model.enabled is not, so no model is used", "credential_ref", mc.ModelCredentialRef())
		}
		return agentic, nil
	}
	if keyErr != nil {
		return nil, fmt.Errorf("curation.model.enabled needs an API key: %w", keyErr)
	}
	agentic.Provider = runtime.ModelProvider(mc, key.Reveal(), getenv)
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

func workerOptions(stop time.Duration) worker.Options {
	return worker.Options{WorkerStopTimeout: stop}
}

func buildWorker(c client.Client, queue string, stop time.Duration) worker.Worker {
	w := worker.New(c, queue, workerOptions(stop))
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

// rankedIndex builds the index with the ranking configuration of the
// environment and the workspace policies, the same as factoryd and the
// release gate use.
func rankedIndex(cfg config.Config, db *postgres.DB, getenv func(string) string) (*index.Service, retrieval.Config, error) {
	return runtime.NewIndex(cfg, db, getenv)
}

// ensureCurationSchedule reconciles the curation drain (every, from
// CURATION_INTERVAL) and the retention schedule. paused is AKF_PAUSE_INTAKE:
// it pauses the curation schedule, so an existing one stops draining
// investigations. Retention and re-embedding are not intake: they keep
// running, and a pause the intake flag left on them is lifted. Both schedules
// are attempted even when the first fails, so a curation failure never skips
// retention.
func ensureCurationSchedule(ctx context.Context, c client.Client, queue, workspace string, every time.Duration, paused bool) error {
	curation := ensureSchedule(ctx, c, queue, "akf-curation-"+workspace, workflows.DrainInvestigationsWorkflow, every,
		workflows.DrainInvestigationsInput{WorkspaceID: workspace}, paused)
	if curation != nil {
		curation = fmt.Errorf("curation schedule: %w", curation)
	}
	retention := ensureSchedule(ctx, c, queue, "akf-retention-"+workspace, workflows.RetainWorkspaceWorkflow, 24*time.Hour, workspace, false)
	if retention != nil {
		retention = fmt.Errorf("retention schedule: %w", retention)
	}
	return errors.Join(curation, retention)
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
		if err := handle.Update(ctx, client.ScheduleUpdateOptions{DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			return &client.ScheduleUpdate{Schedule: updatedSchedule(in.Description.Schedule, opts)}, nil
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

// updatedSchedule edits the described schedule to the wanted action, spec and
// overlap policy. It keeps everything else, in particular State: the SDK
// dereferences State when it sends the update, and an operator's pause and
// note must survive a change of interval or task queue.
func updatedSchedule(current client.Schedule, opts client.ScheduleOptions) *client.Schedule {
	s := current
	s.Action = opts.Action
	spec := opts.Spec
	s.Spec = &spec
	policy := client.SchedulePolicies{}
	if current.Policy != nil {
		policy = *current.Policy
	}
	policy.Overlap = opts.Overlap
	s.Policy = &policy
	if s.State == nil {
		s.State = &client.ScheduleState{}
	}
	return &s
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
	if opts.Overlap != enums.SCHEDULE_OVERLAP_POLICY_UNSPECIFIED &&
		(desc.Schedule.Policy == nil || desc.Schedule.Policy.Overlap != opts.Overlap) {
		return true
	}
	if argsChanged(got.Args, want.Args) {
		return true
	}
	// Workflow is a function on the client and a name after Describe. Compare
	// only when both sides are strings so a function value is never compared.
	named, namedOK := got.Workflow.(string)
	wantName, wantOK := want.Workflow.(string)
	return namedOK && wantOK && named != wantName
}

// argsChanged reports whether the arguments a described schedule starts its
// workflow with differ from the wanted ones. After Describe the arguments are
// the encoded payloads, so the wanted values are encoded with the same
// default data converter the client uses and compared as payloads. Without
// this, a configuration value carried in the arguments (such as the re-embed
// batch size) would stay at the value of the first worker that created the
// schedule.
func argsChanged(got, want []any) bool {
	if len(got) != len(want) {
		return true
	}
	dc := converter.GetDefaultDataConverter()
	for i := range want {
		have, ok := got[i].(*commonpb.Payload)
		if !ok {
			return true
		}
		encoded, err := dc.ToPayload(want[i])
		if err != nil || !proto.Equal(have, encoded) {
			return true
		}
	}
	return false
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

func enqueueReconciliation(ctx context.Context, log *slog.Logger, service *publication.Service, policy rulesetPolicy) {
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
				if !errors.Is(err, context.Canceled) {
					log.Warn("publication reconciliation enqueue incomplete", "err", err)
				}
			}
			if time.Now().Before(nextRules) {
				continue
			}
			nextRules = time.Now().Add(6 * time.Hour)
			check, cancelCheck := context.WithTimeout(ctx, 30*time.Second)
			err = verifyForge(check, log, service.Forge, policy)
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

// rulesetPolicy is what the branch ruleset check reads from the loaded
// configuration.
type rulesetPolicy struct {
	// Skip is AKF_REQUIRE_BRANCH_RULESET=0, honoured only with Dev (AKF_DEV).
	Skip, Dev bool
	// AutoMerge is publication.auto_merge_non_skill; Killed is
	// AKF_AUTO_MERGE_KILL.
	AutoMerge, Killed bool
}

func rulesetPolicyOf(cfg config.Config) rulesetPolicy {
	return rulesetPolicy{
		Skip:      cfg.Process.SkipBranchRuleset,
		Dev:       cfg.Dev,
		AutoMerge: cfg.Publication.AutoMergeNonSkill,
		Killed:    cfg.Switches.AutoMergeKill,
	}
}

// verifyForge refuses to run unless a ruleset on the default branch blocks the
// App. AKF_REQUIRE_BRANCH_RULESET defaults to 1. 0 is accepted only with AKF_DEV;
// config.Load refuses it otherwise, and this check stays for a hand-built
// configuration. When non-skill auto-merge is configured, the same check also
// requires code owners on skills and scripts, required status checks, and zero
// blanket approvals. The App must still be unable to bypass. The kill switch
// does not relax the check.
func verifyForge(ctx context.Context, log *slog.Logger, forge publish.Forge, policy rulesetPolicy) error {
	if policy.Skip {
		if !policy.Dev {
			return fmt.Errorf("%w: AKF_REQUIRE_BRANCH_RULESET=0 is allowed only when AKF_DEV is on", errForgeConfig)
		}
		log.Warn("branch ruleset check disabled")
		return nil
	}
	gh, ok := forge.(*publish.GitHub)
	if !ok || gh == nil {
		return fmt.Errorf("%w: branch ruleset check requires the GitHub App forge", errForgeConfig)
	}
	if policy.AutoMerge && policy.Killed {
		log.Warn("non-skill auto-merge kill switch is on")
	}
	return gh.VerifyPublicationRules(ctx, publish.RulesPolicy{AutoMergeNonSkill: policy.AutoMerge})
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

// logHandler returns a handler that writes to w: JSON when format is "json"
// and text otherwise.
// level is AKF_LOG_LEVEL: debug, info, warn or error, empty meaning info.
// Any other value logs at info and returns false so the caller can warn.
func logHandler(w io.Writer, format, level string) (slog.Handler, bool) {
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
		return slog.NewJSONHandler(w, opts), ok
	}
	return slog.NewTextHandler(w, opts), ok
}

// logDevMode reports that AKF_DEV is on. It logs at error level, the highest,
// so AKF_LOG_LEVEL=error cannot hide it: it is a warning about the process's
// own configuration, not a failed request.
func logDevMode(log *slog.Logger) {
	log.Error("WARNING: AKF_DEV is enabled; the database role check, the branch ruleset opt-out and loopback source hosts are relaxed and must not be used in production")
}
