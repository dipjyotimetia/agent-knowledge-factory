// Command factory-worker runs the curator workflow.
// Its activities need the database, pinned source
// evidence, and a GitHub App installation token.
package main

import (
	"context"
	"errors"
	"flag"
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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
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
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

func main() {
	// run logs its own error; main only sets the exit status.
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stderr); err != nil {
		os.Exit(1)
	}
}

// run runs the worker until ctx ends or the process is signalled. The only
// flags are -check, which logs the version, and -version; the configuration
// file comes from AKF_CONFIG. getenv is the only way run and what it calls read
// the environment, and stderr receives the log. run reports its own error on
// stderr before it returns it. It returns instead of exiting so its deferred
// closes (signal handler, telemetry flush, Temporal client, database pool) run
// first.
func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	flags := flag.NewFlagSet("factory-worker", flag.ContinueOnError)
	flags.SetOutput(stderr)
	check := flags.Bool("check", false, "log the version and exit without dialing Temporal or the database")
	version := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		// The flag set has printed the error and the usage.
		return err
	}
	if flags.NArg() > 0 {
		err := fmt.Errorf("unexpected argument %q", flags.Arg(0))
		fmt.Fprintln(stderr, "factory-worker:", err)
		return err
	}
	if *version {
		fmt.Println("factory-worker", buildinfo.Version)
		return nil
	}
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
	if *check {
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
	if cfg.Workspace.Local() {
		// Local mode has no review host: the curator cannot open a pull
		// request and no branch ruleset protects the folder (ADR 0027).
		return fail("config", errors.New("local mode (workspace.knowledge_dir) runs no worker; publish with kfactory index --bootstrap --run"))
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
	background := &cliutil.Supervisor{Log: log, Loops: loops}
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
	background.Go(workerCtx, telemetry.LoopPool, func(ctx context.Context) { telemetry.WatchPool(ctx, 15*time.Second, db.PoolSnapshot) })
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
	if err := startNotifications(workerCtx, log, cfg, db, background, getenv); err != nil {
		return fail("notifications", err)
	}
	background.Go(workerCtx, telemetry.LoopPublication, func(ctx context.Context) { pollPublications(ctx, log, releases) })
	background.Go(workerCtx, telemetry.LoopPublicationQueue, func(ctx context.Context) {
		samplePublicationQueue(ctx, log, db, cfg.Workspace.ID, 30*time.Second)
	})
	background.Go(workerCtx, telemetry.LoopReconcile, func(ctx context.Context) { enqueueReconciliation(ctx, log, releases, rulesetPolicyOf(cfg)) })
	pauseIntake := cfg.Switches.PauseIntake
	// Batch work runs from the lease-fenced scheduled_jobs table (ADR 0027),
	// not from Temporal schedules. Only the investigation, with its review
	// wait, is a Temporal workflow. The jobs that do not start one run from
	// here on: a permission change at a source has to withdraw knowledge, and
	// retention has to delete, whether or not Temporal is reachable.
	standalone := &jobs.Runner{Store: jobs.Store{DB: db, Workspace: cfg.Workspace.ID}, Log: log}
	if cfg.Embeddings.Provider != "" {
		standalone.Jobs = append(standalone.Jobs, jobs.Job{Kind: jobs.KindReembed, Every: cfg.Embeddings.Interval,
			Run: jobs.Reembed{Index: knowledge, Engine: engine, Workspace: cfg.Workspace.ID, Batch: cfg.Embeddings.BatchSize}.Run})
	}
	standalone.Jobs = append(standalone.Jobs, jobs.Job{Kind: jobs.KindRetention, Every: 24 * time.Hour,
		Run: jobs.Retention{DB: db, Workspace: cfg.Workspace.ID, Batch: cfg.Process.RetentionBatch}.Run})
	if every, ok := sourcesInterval(cfg, syncer); ok {
		// The drift scan only records candidates, so it needs none of the
		// parts of discovery that start investigations.
		var drift *discovery.Service
		if cfg.Learning.DiscoveryEnabled {
			drift = discovery.New(db, cfg.Workspace.ID, cfg.Learning)
		}
		standalone.Jobs = append(standalone.Jobs, jobs.Job{Kind: jobs.KindSources, Every: every, Paused: pauseIntake,
			Run: jobs.Sources{Syncer: syncer, Drift: drift}.Run})
	}
	background.Go(workerCtx, telemetry.LoopJobs, standalone.Run)
	publicationGate.setCheck(func(ctx context.Context) error {
		if err := background.Ready(ctx); err != nil {
			return err
		}
		return db.Ping(ctx)
	})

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
	queue := workflows.AttemptQueue(cfg.Temporal.TaskQueue, cfg.Workspace.ID)
	w := buildWorker(temporalClient, queue, cfg.Process.WorkerStopTimeout)
	// These jobs start investigations, so they wait for Temporal.
	batch := &jobs.Runner{Store: jobs.Store{DB: db, Workspace: cfg.Workspace.ID}, Log: log}
	attempts, err := runtime.InvestigationStore(cfg, db)
	if err != nil {
		return fail("investigation store", err)
	}
	starter := workflows.AttemptStarter{Client: temporalClient, Queue: queue, Store: attempts}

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
		FetchEvidence: func(ctx context.Context, in investigation.Input, check investigation.SourceCheck) ([]curator.Evidence, []investigation.Skip, error) {
			return workflows.InvestigationEvidence(ctx, cfg, getenv, syncer.Store, in, check)
		},
		Feedback: &feedback.Store{DB: db},
	}
	agentic, err := agenticFromConfig(cfg, attempts, log, getenv)
	if err != nil {
		return fail("curator", err)
	}
	if opts := cfg.Learning.Procedure(); opts.Enabled {
		// Procedure mining. The synthesis is deterministic and reads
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
		batch.Jobs = append(batch.Jobs, jobs.Job{Kind: jobs.KindDiscovery, Every: discoverer.Settings.Interval, Paused: pauseIntake,
			Run: jobs.Discovery{Service: discoverer}.Run})
	}
	// The curation drain pages open gaps into the investigation queue.
	// AKF_PAUSE_INTAKE pauses it with the other intake jobs.
	batch.Jobs = append(batch.Jobs, jobs.Job{Kind: jobs.KindCuration, Every: cfg.Switches.CurationInterval, Paused: pauseIntake,
		Run: jobs.Drain{Store: attempts, Starter: starter, Scan: steps.RaiseContradictions,
			Base: func(ctx context.Context) error { _, _, err := releases.ProposalBase(ctx); return err }}.Run})
	if err := reconcile("scheduled jobs", batch.Register); err != nil {
		return err
	}
	background.Go(workerCtx, telemetry.LoopCurationJobs, batch.Run)
	w.RegisterActivity(&workflows.InvestigationActivities{Store: attempts, Steps: steps, Starter: starter, Reminder: reminder, ParkAfter: park, PauseIntake: pauseIntake, Agentic: agentic, BoundWorkspace: cfg.Workspace.ID, Escalation: reviewEscalation(cfg)})
	if !pauseIntake {
		background.Go(workerCtx, telemetry.LoopInvestigations, func(ctx context.Context) { pollInvestigations(ctx, log, starter) })
	}
	log.Info("polling", "queue", queue, "rules", len(rules))

	// From here /readyz checks the loops, the database and Temporal and
	// returns no detail.
	gate.set(workerReady(background.Ready, db, temporalClient))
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

// sourcesInterval is how often the source sync job runs: the shortest poll
// interval of the workspace's shareable sources. ok is false when no source
// is configured.
func sourcesInterval(cfg config.Config, syncer *sources.Syncer) (time.Duration, bool) {
	if len(syncer.SourceIDs()) == 0 {
		return 0, false
	}
	every := config.SourceDefaultPoll
	for _, src := range cfg.Sources {
		if src.WorkspaceShareable && src.Poll() < every {
			every = src.Poll()
		}
	}
	return every, true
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
	return w
}

type pinger interface {
	Ping(context.Context) error
}

func workerReady(loops func(context.Context) error, db pinger, temporal client.Client) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := loops(ctx); err != nil {
			return err
		}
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
