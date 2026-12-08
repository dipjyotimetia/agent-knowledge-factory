// Command factoryd serves the control API.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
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
// this function returns. AKF_MIGRATE_ON_START=0 leaves migration to kfactory init.
func openDatabases(ctx context.Context, cfg config.Config, log *slog.Logger) (*postgres.DB, error) {
	if cfg.DatabaseURL == "" {
		return nil, nil
	}
	migrate := os.Getenv("AKF_MIGRATE_ON_START")
	if migrate == "" {
		migrate = "1"
	}
	if migrate != "0" {
		if cfg.InstallerDatabaseURL == "" {
			if !cfg.Dev {
				return nil, errors.New("set AKF_INSTALLER_DATABASE_URL; the API role must not own migrations")
			}
			log.Warn("serving with the same database role used for migrations; set AKF_INSTALLER_DATABASE_URL so the API role is not a superuser")
		} else {
			installer, err := postgres.Open(ctx, cfg.InstallerDatabaseURL)
			if err != nil {
				return nil, err
			}
			installer.Installer = true
			migrateErr := installer.Migrate(ctx, migrations.Files)
			if migrateErr == nil {
				migrateErr = installer.GrantAppRole(ctx, "akf_app")
			}
			installer.Close()
			if migrateErr != nil {
				return nil, migrateErr
			}
		}
	}
	app, err := postgres.OpenWith(ctx, cfg.DatabaseURL, postgres.Options{MaxConns: cfg.Database.MaxConns, StatementTimeout: cfg.Database.StatementTimeout})
	if err != nil {
		return nil, err
	}
	if err := app.CheckUnprivileged(ctx); err != nil && !cfg.Dev {
		app.Close()
		return nil, err
	}
	if migrate != "0" && cfg.InstallerDatabaseURL == "" && cfg.Dev {
		app.Installer = true
		if err := app.Migrate(ctx, migrations.Files); err != nil {
			app.Close()
			return nil, err
		}
		app.Installer = false
	}
	return app, nil
}

func main() {
	configPath := flag.String("config", os.Getenv("AKF_CONFIG"), "path to a YAML config file")
	mcpMode := flag.Bool("mcp", false, "also serve the knowledge MCP server on stdio")
	flag.Parse()
	logH, levelOK := logHandler(os.Getenv("AKF_LOG_FORMAT"), os.Getenv("AKF_LOG_LEVEL"))
	log := slog.New(logH)
	if !levelOK {
		log.Warn("AKF_LOG_LEVEL is not debug, info, warn or error; logging at info")
	}
	cfg, err := config.Load(*configPath, os.Getenv)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	if cfg.Dev {
		logDevMode(log)
	}
	if err := checkProduction(cfg); err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	for _, warning := range cfg.Warnings {
		log.Warn(warning)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
		log.Error("audit key", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopOTEL, err := otelx.Start(ctx, "factoryd")
	if err != nil {
		log.Error("opentelemetry", "err", err)
		os.Exit(1)
	}
	defer func() { _ = stopOTEL(context.Background()) }()

	appDB, err := openDatabases(ctx, cfg, log)
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	if appDB != nil {
		defer appDB.Close()
	}

	// Optional process counters for a scraper. Off unless AKF_METRICS_ADDR is
	// set, and a non-loopback address needs AKF_METRICS_TOKEN.
	var metricsHealth telemetry.Health
	if appDB != nil {
		metricsHealth.Ready = appDB.Ping
		go telemetry.WatchPool(ctx, 15*time.Second, appDB.PoolSnapshot)
	}
	if err := telemetry.Serve(ctx, log, os.Getenv("AKF_METRICS_ADDR"), os.Getenv("AKF_METRICS_TOKEN"), metricsHealth); err != nil {
		log.Error("metrics endpoint", "err", err)
		os.Exit(1)
	}

	authn, err := auth.New(cfg.Tokens)
	if err != nil {
		log.Error("auth", "err", err)
		os.Exit(1)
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
		knowledge, ranking, err = retrieval.NewIndex(appDB, os.Getenv)
		if err != nil {
			log.Error("search configuration", "err", err)
			os.Exit(1)
		}
		// Lexical search stays the default. A configured provider is attached
		// here and is not called unless the mode fuses vectors and a data
		// policy is set.
		engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
		if err != nil {
			log.Error("embeddings", "err", err)
			os.Exit(1)
		}
		timed = instrumentRetrieval(retrieval.NewPublic(knowledge, engine))
	}
	apiServer := api.New(log, ready, reader, authn)
	apiServer.BoundWorkspace = cfg.Workspace.ID
	apiServer.SetRequestTimeout(cfg.HTTP.RequestTimeout)
	if err := configureIdentity(ctx, log, cfg, apiServer); err != nil {
		log.Error("identity", "err", err)
		os.Exit(1)
	}
	if knowledge != nil {
		apiServer.SetKnowledge(knowledge.Published())
		apiServer.SetRetrieval(timed)
	}
	apiServer.WebhookSecret = os.Getenv("GITHUB_WEBHOOK_SECRET")
	apiServer.ReviewWorkspace = cfg.Workspace.ID
	if appDB != nil {
		apiServer.SourceEvents = &sources.WebhookIngest{DB: appDB, Lookup: os.Getenv}
	}
	if appDB != nil && cfg.Workspace.ID != "" {
		pub, disabled, err := wirePublication(cfg, appDB, knowledge, os.Getenv)
		if err != nil {
			log.Error("publication wiring failed", "err", err)
			os.Exit(1)
		}
		if disabled {
			log.Warn("publication disabled: webhook answers 503")
			apiServer.PublicationDisabled = true
		} else {
			apiServer.Publication = pub
			log.Info("publication wired; factory-worker checks the default-branch ruleset")
		}
		apiServer.GapIntake = gaps.NewService(appDB)
		apiServer.Gaps = apiServer.GapIntake
		apiServer.DB = appDB
		apiServer.Experience = experience.NewService(appDB, cfg.Experience)
		apiServer.Feedback = &feedback.Store{DB: appDB}
		// Read-only: factoryd lists candidates. The worker owns scanning and gap creation.
		apiServer.Learning = discovery.New(appDB, cfg.Workspace.ID, cfg.Learning)
		procedure.Enable(apiServer.Learning, cfg.Learning)
		// Metadata only: receipts and summaries of execution replay.
		apiServer.Replay = &replay.Store{DB: appDB, Workspace: cfg.Workspace.ID}
		// Read-only learning effectiveness report, computed from stored rows.
		apiServer.Metrics = learningmetrics.New(appDB, cfg.Workspace.ID, cfg.Metrics)
	}
	var startFn func(context.Context, string) error
	if appDB != nil && os.Getenv("AKF_PAUSE_INTAKE") != "1" {
		starter := workflows.AttemptStarter{Store: runtime.NewInvestigationStore(cfg, appDB)}
		startFn = starter.StartInvestigation
	}
	apiServer.StartGap = startFn
	temporalCfg := workflows.TemporalFromLookup(os.Getenv)
	if temporalCfg.Address != "" && appDB != nil {
		temporalClient, err := workflows.Dial(temporalCfg)
		if err != nil {
			log.Error("temporal", "err", err)
			os.Exit(1)
		}
		defer temporalClient.Close()
		apiServer.Reviews = runtime.NewReviews(temporalClient, cfg, appDB)
	}

	var remote *remoteMCP
	if cfg.MCP.HTTP.Enabled {
		in := remoteInputs{Start: startFn, Authn: authn}
		in.SharedLimit, in.SharedInflight = apiServer.ActorLimits()
		if knowledge != nil {
			in.Reader, in.Retrieval = knowledge.Published(), timed
		}
		if appDB != nil {
			in.Gaps = gaps.NewService(appDB)
		}
		if apiServer.Experience.Enabled() {
			in.Experience = apiServer.Experience
		}
		var buildErr error
		if remote, buildErr = buildRemoteMCP(ctx, log, cfg, in); buildErr != nil {
			log.Error("remote mcp", "err", buildErr)
			os.Exit(1)
		}
	}
	apiServer.SetMCPStatus(remote.Status)
	handler := otelx.Middleware(api.Observe(log, remote.Mount(apiServer.Handler())))
	tlsCert, tlsKey := "", ""
	if remote != nil {
		tlsCert, tlsKey = remote.TLSCert, remote.TLSKey
	}

	if *mcpMode {
		if cfg.Workspace.ID == "" {
			log.Error("mcp requires workspace.workspace_id in config")
			os.Exit(1)
		}
		if knowledge == nil || appDB == nil {
			// Search and context read the published index: without the
			// database there is nothing to serve.
			log.Error("mcp requires the database: set AKF_DATABASE_URL")
			os.Exit(1)
		}
		mcpServer := mcpserver.New(mcpserver.Deps{
			WorkspaceID: cfg.Workspace.ID,
			AgentID:     "stdio",
			ActorID:     cfg.Stdio.ActorID,
			Reader:      knowledge.Published(),
			Retrieval:   timed,
			Gaps:        gaps.NewService(appDB),
			Start:       startFn,
			Logger:      log,
		})
		// The HTTP server stops when stdio ends or the process is signalled, and
		// main waits for its graceful shutdown before the deferred closes run.
		httpCtx, stopHTTP := context.WithCancel(ctx)
		served := make(chan struct{})
		go func() {
			defer close(served)
			serveHTTP(httpCtx, log, cfg.HTTPAddr, handler, tlsCert, tlsKey, timeoutsFor(cfg))
		}()
		err := mcpServer.Run(ctx, mcpserver.RedactingTransport(&mcp.StdioTransport{}))
		stopHTTP()
		<-served
		if err != nil && ctx.Err() == nil {
			log.Error("mcp", "err", err)
			os.Exit(1)
		}
		return
	}
	serveHTTP(ctx, log, cfg.HTTPAddr, handler, tlsCert, tlsKey, timeoutsFor(cfg))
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
	if cfg.HTTP.RequestTimeout > 0 {
		t.Write = longest + writeSlack
	}
	return t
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
// factoryd terminates TLS itself (mcp.http.tls.mode server).
func serveHTTP(ctx context.Context, log *slog.Logger, addr string, handler http.Handler, tlsCert, tlsKey string, t httpTimeouts) {
	server := newHTTPServer(addr, handler, t)
	shutdownDone := make(chan struct{})
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() { // #nosec G118 -- the process context is already cancelled; shutdown needs its own deadline
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
		case <-stopWatch:
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), t.Drain)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	log.Info("listening", "addr", addr, "tls", tlsCert != "")
	var err error
	if tlsCert != "" {
		err = server.ListenAndServeTLS(tlsCert, tlsKey)
	} else {
		err = server.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("listen", "err", err)
		os.Exit(1)
	}
	// ListenAndServe returns as soon as Shutdown starts; wait for it to finish.
	<-shutdownDone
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
	log.Error("WARNING: AKF_DEV is enabled; development tokens are accepted and must not be used in production")
}
