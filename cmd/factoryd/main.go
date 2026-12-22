// Command factoryd serves the control API.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.temporal.io/sdk/client"
)

// wirePublication builds the release service. GitHub credentials that fail to
// wire stop the process. Without them, publication stays disabled.
func wirePublication(cfg config.Config, db *postgres.DB, knowledge *index.Service, lookup func(string) string) (*publication.Service, bool, error) {
	configured := lookup("GITHUB_APP_ID") != "" || lookup("GITHUB_APP_TOKEN") != ""
	if !configured {
		return nil, true, nil
	}
	svc, err := runtime.NewPublication(cfg, db, knowledge, lookup)
	if err != nil {
		return nil, false, err
	}
	return svc, false, nil
}

// openDatabases returns the API pool. The installer pool is closed before
// this function returns. AKF_MIGRATE_ON_START=0 (cfg.Switches.MigrateOnStart
// off) leaves migration to kfactory init.
func openDatabases(ctx context.Context, cfg config.Config, log *slog.Logger, getenv func(string) string) (*postgres.DB, error) {
	if cfg.DatabaseURL == "" {
		return nil, nil
	}
	migrate := cfg.Switches.MigrateOnStart
	if migrate {
		if cfg.InstallerDatabaseURL == "" {
			if !cfg.Dev {
				return nil, errors.New("set AKF_INSTALLER_DATABASE_URL; the API role must not own migrations")
			}
			log.Warn("serving with the same database role used for migrations; set AKF_INSTALLER_DATABASE_URL so the API role is not a superuser")
		} else {
			installer, err := postgres.OpenInstaller(ctx, cfg.InstallerDatabaseURL)
			if err != nil {
				return nil, fmt.Errorf("open installer database: %w", err)
			}
			var migrateErr error
			if cfg.Database.Preflight {
				// The baseline is checked before any migration runs.
				migrateErr = runtime.RequireDatabasePreflight(ctx, installer, getenv, nil)
			}
			if migrateErr == nil {
				migrateErr = installer.Migrate(ctx, migrations.Files)
			}
			if migrateErr == nil {
				migrateErr = installer.GrantAppRole(ctx, "akf_app")
			}
			installer.Close()
			if migrateErr != nil {
				return nil, fmt.Errorf("migrate: %w", migrateErr)
			}
		}
	}
	app, err := postgres.OpenWith(ctx, cfg.DatabaseURL, postgres.Options{MaxConns: cfg.Database.MaxConns, StatementTimeout: cfg.Database.StatementTimeout})
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := app.CheckUnprivileged(ctx); err != nil && !cfg.Dev {
		app.Close()
		return nil, fmt.Errorf("check api role: %w", err)
	}
	if !migrate {
		// Nothing installed the schema in this process: say what to run
		// instead of failing later on the first query.
		if err := app.RequireSchema(ctx); err != nil {
			app.Close()
			return nil, err
		}
	}
	if cfg.Database.Preflight {
		// AKF_DEV does not relax an explicit preflight. With the dev-only
		// same-URL migration below the schema is not there yet, so that
		// combination is refused rather than checked half-way.
		if migrate && cfg.InstallerDatabaseURL == "" {
			app.Close()
			return nil, errors.New("AKF_DB_PREFLIGHT needs AKF_INSTALLER_DATABASE_URL or AKF_MIGRATE_ON_START=0")
		}
		if err := runtime.RequireDatabasePreflight(ctx, app, getenv, nil); err != nil {
			app.Close()
			return nil, err
		}
	}
	if migrate && cfg.InstallerDatabaseURL == "" && cfg.Dev {
		// Dev only: migrate through a short-lived installer pool on the same
		// URL, so the serving pool is never the installer.
		installer, err := postgres.OpenInstaller(ctx, cfg.DatabaseURL)
		if err != nil {
			app.Close()
			return nil, fmt.Errorf("open installer database: %w", err)
		}
		err = installer.Migrate(ctx, migrations.Files)
		installer.Close()
		if err != nil {
			app.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	return app, nil
}

func main() {
	// run logs its own error; main only sets the exit status.
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stderr); err != nil {
		os.Exit(1)
	}
}

// run parses args and runs factoryd: the -healthcheck probe, or the server
// until ctx ends or the process is signalled. getenv is the only way run and
// what it calls read the environment, and stderr receives the log. run
// reports its own error on stderr before it returns it. It returns instead of
// exiting so its deferred closes (signal handler, telemetry flush, database
// pool) run first.
func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	flags := flag.NewFlagSet("factoryd", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", getenv("AKF_CONFIG"), "path to a YAML config file")
	mcpMode := flags.Bool("mcp", false, "serve the knowledge MCP server on stdio; the HTTP API is not served unless -http is also set")
	httpMode := flags.Bool("http", false, "with -mcp, also serve the HTTP API on AKF_HTTP_ADDR")
	healthcheck := flags.Bool("healthcheck", false, "probe /healthz of the local server and exit 0 if it answers 200 (for container health checks in images without a shell)")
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
		fmt.Fprintln(stderr, "factoryd:", err)
		return err
	}
	if *version {
		fmt.Println("factoryd", buildinfo.Version)
		return nil
	}
	if *healthcheck {
		if err := probeHealth(*configPath, getenv); err != nil {
			fmt.Fprintln(stderr, "healthcheck:", err)
			return err
		}
		return nil
	}
	logH, levelOK := logHandler(stderr, getenv("AKF_LOG_FORMAT"), getenv("AKF_LOG_LEVEL"))
	log := slog.New(logH)
	// Code that has no handler logger in scope logs through the default; make
	// it the configured one.
	slog.SetDefault(log)
	if !levelOK {
		log.Warn("AKF_LOG_LEVEL is not debug, info, warn or error; logging at info")
	}
	if err := serve(ctx, log, getenv, *configPath, *mcpMode, *httpMode); err != nil {
		logStartError(log, err)
		return err
	}
	return nil
}

// healthcheckTimeout bounds one -healthcheck probe.
const healthcheckTimeout = 3 * time.Second

// probeHealth asks the factoryd on this host for /healthz, on the port the
// serving process would listen on (AKF_HTTP_ADDR, PORT or http_addr).
func probeHealth(configPath string, getenv func(string) string) error {
	cfg, err := runtime.LoadConfig(configPath, getenv)
	if err != nil {
		return err
	}
	return probeHealthAt(cfg.HTTPAddr, healthcheckTimeout)
}

func probeHealthAt(addr string, timeout time.Duration) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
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

// logStartError logs err under its step's message, or under "factoryd" when
// it carries none.
func logStartError(log *slog.Logger, err error) {
	var se *startError
	switch {
	case !errors.As(err, &se):
		log.Error("factoryd", "err", err)
	case se.err == nil:
		log.Error(se.msg)
	default:
		log.Error(se.msg, "err", se.err)
	}
}

// loopStopTimeout bounds how long a stopping factoryd waits for its
// background goroutines (pool sampling, the metrics listener) after the HTTP
// drain. One that does not stop is abandoned so the process still exits.
const loopStopTimeout = 15 * time.Second

// otelFlushTimeout bounds the telemetry flush at exit, which runs after the
// process context has been cancelled.
const otelFlushTimeout = 5 * time.Second

// serve wires and serves factoryd until parent ends or the process is
// signalled. Every return runs the deferred cleanup.
func serve(parent context.Context, log *slog.Logger, getenv func(string) string, configPath string, mcpMode, httpMode bool) error {
	cfg, err := runtime.LoadConfig(configPath, getenv)
	if err != nil {
		return fail("config", err)
	}
	if mcpMode && cfg.InstallerDatabaseURL == "" {
		// An agent client launches the stdio process with the app role only.
		// It must not try to migrate as that role: kfactory init owns the
		// schema, and a missing schema is reported as such.
		cfg.Switches.MigrateOnStart = false
	}
	if mcpMode && !httpMode && cfg.MCP.HTTP.Enabled {
		return fail("config", errors.New("mcp.http.enabled needs the HTTP server: start with -mcp -http, or without -mcp"))
	}
	if cfg.Dev {
		logDevMode(log)
	}
	if err := checkProduction(cfg); err != nil {
		return fail("config", err)
	}
	if err := cfg.ValidateProfile(getenv); err != nil {
		return fail("config", err)
	}
	for _, warning := range cfg.Warnings {
		log.Warn(warning)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), getenv); err != nil {
		return fail("audit key", err)
	}
	// proc's context ends on SIGINT, SIGTERM or a listener that fails after
	// startup. Goroutines that use the database run on proc.Loops; join stops
	// them and waits, and is deferred after the database close so it runs
	// first. This is the same lifecycle factory-worker uses.
	proc := cliutil.Start(parent)
	defer proc.Stop()
	ctx := proc.Context()
	cleanupWait, flushWait := shutdownCleanup(cfg)
	join := sync.OnceFunc(func() { proc.Join(log, cleanupWait) })
	defer join()
	stopOTEL, err := otelx.Start(ctx, "factoryd", getenv)
	if err != nil {
		return fail("opentelemetry", err)
	}
	defer func() {
		// ctx is cancelled by now; the flush needs its own bounded deadline.
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushWait)
		defer cancel()
		if err := stopOTEL(flushCtx); err != nil {
			log.Warn("opentelemetry shutdown", "err", err)
		}
	}()

	appDB, err := openDatabases(ctx, cfg, log, getenv)
	if err != nil {
		return fail("database", err)
	}
	if appDB != nil {
		defer appDB.Close()
	}
	defer join()

	// Optional process counters for a scraper. Off unless AKF_METRICS_ADDR is
	// set; Load refused a non-loopback address without AKF_METRICS_TOKEN.
	var metricsHealth telemetry.Health
	if appDB != nil {
		metricsHealth.Ready = appDB.Ping
		background := &cliutil.Supervisor{Log: log, Loops: &proc.Loops}
		background.Go(ctx, telemetry.LoopPool, func(ctx context.Context) { telemetry.WatchPool(ctx, 15*time.Second, appDB.PoolSnapshot) })
	}
	if err := telemetry.Serve(ctx, &proc.Loops, proc.Fail, log, cfg.Process.MetricsAddr, cfg.Process.MetricsToken.Reveal(), metricsHealth); err != nil {
		return fail("metrics endpoint", err)
	}

	authn, err := auth.New(cfg.Tokens)
	if err != nil {
		return fail("auth", err)
	}
	var reader api.WorkspaceReader
	var ready api.ReadyCheck
	if appDB != nil {
		reader = appDB
		ready = appDB
	}
	var knowledge *index.Service
	var timed *timedRetrieval
	if appDB != nil {
		var ranking retrieval.Config
		knowledge, ranking, err = runtime.NewIndex(cfg, appDB, getenv)
		if err != nil {
			return fail("search configuration", err)
		}
		// Lexical search stays the default. A configured provider is attached
		// here and is not called unless the mode fuses vectors and a data
		// policy is set.
		engine, err := embeddings.Build(cfg.Embeddings, ranking, getenv)
		if err != nil {
			return fail("embeddings", err)
		}
		timed = instrumentRetrieval(retrieval.NewPublic(knowledge, engine))
	}
	deps := api.Deps{
		Logger:         log,
		Ready:          ready,
		Workspaces:     reader,
		Authn:          authn,
		BoundWorkspace: cfg.Workspace.ID,
		RequestTimeout: cfg.HTTP.RequestTimeout,
		Profile:        cfg.Profile,
	}
	// Webhook senders are keyed by the forwarded client address only when the
	// connection comes from a proxy listed in mcp.http.tls.trusted_proxies.
	proxies, err := cfg.MCP.HTTP.TLS.TrustedProxyPrefixes()
	if err != nil {
		return fail("trusted proxies", err)
	}
	deps.TrustedProxies = proxies
	if deps.Bearer, deps.ActorLimits, err = configureIdentity(ctx, log, cfg); err != nil {
		return fail("identity", err)
	}
	if knowledge != nil {
		deps.Knowledge = knowledge.Published()
		deps.Retrieval = timed
		deps.Release = knowledge.Published()
	}
	deps.WebhookSecret = cfg.Process.WebhookSecret.Reveal()
	deps.ReviewWorkspace = cfg.Workspace.ID
	if appDB != nil && !cfg.RetrievalOnly() {
		deps.SourceEvents = &sources.WebhookIngest{DB: appDB, Lookup: getenv}
	}
	if appDB != nil && cfg.Profile == config.ProfileFactory {
		deps.Backlog = appDB
	}
	if appDB != nil && cfg.Workspace.ID != "" {
		// The retrieval profile was refused a GitHub credential at load, so
		// publication is disabled there.
		pub, disabled, err := wirePublication(cfg, appDB, knowledge, getenv)
		if err != nil {
			return fail("publication wiring failed", err)
		}
		if disabled {
			log.Warn("publication disabled: webhook answers 503")
			deps.PublicationDisabled = true
		} else {
			deps.Publication = pub
			log.Info("publication wired; factory-worker checks the default-branch ruleset")
		}
		deps.GapIntake = gaps.NewService(appDB)
		deps.Gaps = deps.GapIntake
		deps.DB = appDB
		deps.Experience = experience.NewService(appDB, cfg.Experience)
		deps.Feedback = &feedback.Store{DB: appDB}
		// Read-only: factoryd lists candidates. The worker owns scanning and gap creation.
		deps.Learning = discovery.New(appDB, cfg.Workspace.ID, cfg.Learning)
		procedure.Enable(deps.Learning, cfg.Learning)
		// Metadata only: receipts and summaries of execution replay.
		deps.Replay = &replay.Store{DB: appDB, Workspace: cfg.Workspace.ID}
		// Read-only learning effectiveness report, computed from stored rows.
		deps.Metrics = learningmetrics.New(appDB, cfg.Workspace.ID, cfg.Metrics)
	}
	var startFn func(context.Context, string) error
	var attempts investigation.Store
	if appDB != nil {
		if attempts, err = runtime.InvestigationStore(cfg, appDB); err != nil {
			return fail("investigation store", err)
		}
	}
	// The retrieval profile starts no investigation: intake is refused.
	// Local mode has no curator (ADR 0027): factory-worker refuses a local
	// workspace, so a queued investigation would never run. Gaps are still
	// recorded, and the report says so.
	if appDB != nil && !cfg.Switches.PauseIntake && !cfg.RetrievalOnly() && !cfg.Workspace.Local() {
		starter := workflows.AttemptStarter{Store: attempts}
		startFn = starter.StartInvestigation
	}
	deps.StartGap = startFn
	deps.NoCurator = cfg.Workspace.Local()
	temporalCfg := workflows.TemporalFromConfig(cfg.Temporal)
	if temporalCfg.Address != "" && appDB != nil {
		// Lazy: only reviewer actions need Temporal, so an outage must not stop
		// factoryd from starting (a restart, scale-up or serverless cold start
		// would otherwise take down search and intake too). The connection is
		// made on first use, and a reviewer call fails until Temporal answers.
		temporalOpts, err := temporalCfg.Options()
		if err != nil {
			return fail("temporal", err)
		}
		temporalClient, err := client.NewLazyClient(temporalOpts)
		if err != nil {
			return fail("temporal", err)
		}
		defer temporalClient.Close()
		deps.Reviews = runtime.NewReviews(temporalClient, attempts)
	}

	var remote *remoteMCP
	if cfg.MCP.HTTP.Enabled {
		in := remoteInputs{Start: startFn, Authn: authn}
		in.SharedLimit, in.SharedInflight = deps.ActorLimits.Quota, deps.ActorLimits.InFlight
		if knowledge != nil {
			in.Reader, in.Retrieval = knowledge.Published(), timed
		}
		if appDB != nil {
			in.Gaps = gaps.NewService(appDB)
		}
		if deps.Experience.Enabled() && !cfg.RetrievalOnly() {
			in.Experience = deps.Experience
		}
		var buildErr error
		if remote, buildErr = buildRemoteMCP(ctx, log, cfg, in); buildErr != nil {
			return fail("remote mcp", buildErr)
		}
	}
	deps.MCPStatus = remote.Status
	apiServer := api.New(deps)
	handler := otelx.Middleware(api.Observe(log, remote.Mount(apiServer.Handler())))
	tlsCert, tlsKey := "", ""
	if remote != nil {
		tlsCert, tlsKey = remote.TLSCert, remote.TLSKey
	}

	if mcpMode {
		if cfg.Workspace.ID == "" {
			return fail("mcp requires workspace.workspace_id in config", nil)
		}
		if knowledge == nil || appDB == nil {
			// Search and context read the published index: without the
			// database there is nothing to serve.
			return fail("mcp requires the database: set AKF_DATABASE_URL", nil)
		}
		mcpServer := mcpserver.New(mcpserver.Deps{
			WorkspaceID:   cfg.Workspace.ID,
			AgentID:       "stdio",
			ActorID:       cfg.Stdio.ActorID,
			Reader:        knowledge.Published(),
			Retrieval:     timed,
			Gaps:          gaps.NewService(appDB),
			Start:         startFn,
			RetrievalOnly: cfg.RetrievalOnly(),
			NoCurator:     cfg.Workspace.Local(),
			Logger:        log,
		})
		// With -http, the HTTP server stops when stdio ends or the process is
		// signalled, and run waits for its graceful shutdown before the
		// deferred closes run. A listener that fails stops stdio too.
		httpCtx, stopHTTP := context.WithCancel(ctx)
		mcpCtx, stopMCP := context.WithCancel(ctx)
		defer stopMCP()
		served := make(chan struct{})
		var httpErr error
		if httpMode {
			go func() {
				defer close(served)
				if httpErr = serveHTTP(httpCtx, log, cfg.HTTPAddr, handler, tlsCert, tlsKey, timeoutsFor(cfg)); httpErr != nil {
					stopMCP()
				}
			}()
		} else {
			// Each agent client starts its own stdio process. Without -http none
			// of them binds a port, so two clients (or one beside make dev-up)
			// do not collide, and the HTTP API is not exposed while an editor
			// is open.
			close(served)
		}
		err := mcpServer.Run(mcpCtx, mcpserver.RedactingTransport(&mcp.StdioTransport{}))
		stopHTTP()
		<-served
		if httpErr != nil {
			return fail("listen", httpErr)
		}
		if err := proc.Err(); err != nil {
			return fail("stopped", err)
		}
		if err != nil && ctx.Err() == nil {
			return fail("mcp", err)
		}
		return nil
	}
	if err := serveHTTP(ctx, log, cfg.HTTPAddr, handler, tlsCert, tlsKey, timeoutsFor(cfg)); err != nil {
		return fail("listen", err)
	}
	if err := proc.Err(); err != nil {
		return fail("stopped", err)
	}
	return nil
}

// checkProduction refuses a configuration that would serve a degraded API
// outside AKF_DEV: no database (every store answers 503), no bound workspace,
// or a configured token whose token_env is unset (that credential silently
// stops working). In development these stay warnings.
func checkProduction(cfg config.Config) error {
	if cfg.Dev {
		return nil
	}
	var problems []string
	if cfg.DatabaseURL == "" {
		problems = append(problems, "AKF_DATABASE_URL is empty")
	}
	if cfg.Workspace.ID == "" {
		problems = append(problems, "workspace.workspace_id (AKF_WORKSPACE_ID) is empty")
	}
	for _, env := range cfg.UnsetTokenEnvs {
		problems = append(problems, "token_env "+env+" is unset")
	}
	if len(problems) > 0 {
		return errors.New("refusing to start outside AKF_DEV: " + strings.Join(problems, "; "))
	}
	return nil
}

// httpTimeouts are the server-level bounds derived from the request timeouts.
type httpTimeouts struct {
	Read  time.Duration
	Write time.Duration
	// Drain bounds how long in-flight requests may finish after a stop signal.
	Drain time.Duration
}

// drainSlack and writeSlack are added to the longest request timeout: a
// request that is allowed to run for its full timeout can still write its
// answer, and is not cut by shutdown.
const (
	drainSlack = 5 * time.Second
	writeSlack = 10 * time.Second
)

// timeoutsFor derives the server bounds from the /v1 request timeout and, when
// the remote MCP endpoint is on, its request timeout. A zero /v1 request
// timeout (no per-request deadline) leaves WriteTimeout off.
func timeoutsFor(cfg config.Config) httpTimeouts {
	longest := cfg.HTTP.RequestTimeout
	if cfg.MCP.HTTP.Enabled {
		longest = max(longest, cfg.MCP.HTTP.Timeout())
	}
	t := httpTimeouts{Read: cfg.HTTP.ReadTimeout, Drain: longest + drainSlack}
	if cfg.HTTP.ShutdownBudget > 0 {
		join, flush := shutdownCleanup(cfg)
		t.Drain = min(t.Drain, cfg.HTTP.ShutdownBudget-join-flush)
	}
	if cfg.HTTP.RequestTimeout > 0 {
		t.Write = longest + writeSlack
	}
	return t
}

// Short-grace hosts reserve time for background shutdown and telemetry.
func shutdownCleanup(cfg config.Config) (join, flush time.Duration) {
	if cfg.HTTP.ShutdownBudget > 0 {
		return time.Second, time.Second
	}
	return loopStopTimeout, otelFlushTimeout
}

func newHTTPServer(addr string, handler http.Handler, t httpTimeouts) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       t.Read,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      t.Write,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

// serveHTTP serves until ctx ends, then blocks until in-flight requests have
// drained (or t.Drain passes), so the caller's deferred database close and
// telemetry flush run after the last handler. When tlsCert and tlsKey are set
// factoryd terminates TLS itself (mcp.http.tls.mode server). It returns the
// listener's error; a shutdown that misses its deadline is logged.
func serveHTTP(ctx context.Context, log *slog.Logger, addr string, handler http.Handler, tlsCert, tlsKey string, t httpTimeouts) error {
	server := newHTTPServer(addr, handler, t)
	// Preserve request contexts during graceful drain. When the deadline
	// expires, cancel and close them, including long-running MCP requests.
	requests, abortRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer abortRequests()
	server.BaseContext = func(net.Listener) context.Context { return requests }
	shutdownDone := make(chan struct{})
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
		case <-stopWatch:
			return
		}
		// ctx is already cancelled; the drain keeps its values (trace and log
		// attributes) but needs its own deadline.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.Drain)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Warn("http shutdown", "err", err)
			abortRequests()
			_ = server.Close()
		}
	}()
	log.Info("listening", "addr", addr, "tls", tlsCert != "")
	var err error
	if tlsCert != "" {
		err = server.ListenAndServeTLS(tlsCert, tlsKey)
	} else {
		err = server.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		// The deferred close(stopWatch) ends the watcher without a Shutdown.
		return err
	}
	// ListenAndServe returns as soon as Shutdown starts; wait for it to finish.
	<-shutdownDone
	return nil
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
	log.Error("WARNING: AKF_DEV is enabled; development tokens are accepted and must not be used in production")
}
