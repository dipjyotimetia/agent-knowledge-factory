package telemetry

// Default is the process registry. Its instruments reset when the process
// restarts. The learning metrics report is the durable record.
var Default = NewRegistry()

// Fixed label value sets. They are the only values a label may take.
var (
	surfaces     = []string{"api", "cli"}
	reportResult = []string{"ok", "invalid", "forbidden", "unavailable", "disabled"}
	eventTypes   = []string{"run.started", "knowledge.retrieved", "knowledge.used", "tool.completed", "human.corrected", "human.flagged", "run.completed"}
	receiptState = []string{"accepted", "duplicate", "rejected"}
	flagReasons  = []string{"frustration", "re_ask", "knowledge_wrong", "knowledge_missing"}
	reasonCodes  = []string{"malformed_json", "unknown_field", "invalid_field", "missing_field", "unsupported_schema_version", "timestamp_future",
		"timestamp_expired", "secret_detected", "text_too_long", "run_not_available", "trace_not_available", "run_event_limit", "run_owner_unmapped"}
	replayModes    = []string{"deterministic", "live"}
	replayOutcomes = []string{"pass", "fail", "unavailable"}
	detectorReason = []string{"retrieval_empty", "stale_ref", "check_failed", "human_correction", "human_flag", "tool_infra", "outcome_unknown"}
)

// Instruments. Labels are event kind, decision or outcome, detector reason and
// mode. None carries an identifier or text.
var (
	// LearningReports counts learning metrics report requests by surface and outcome.
	LearningReports = Default.NewCounter("akf_learning_metrics_requests_total", "Learning metrics report requests by surface and result.",
		Label{"surface", surfaces}, Label{"result", reportResult})
	// LearningReportSeconds is the time to build a report.
	LearningReportSeconds = Default.NewHistogram("akf_learning_metrics_report_seconds", "Time to build a learning metrics report.",
		[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}, Label{"surface", surfaces})
	// ExperienceEvents counts experience events by type and receipt status.
	ExperienceEvents = Default.NewCounter("akf_experience_events_total", "Experience events by event type and receipt status.",
		Label{"event_type", eventTypes}, Label{"status", receiptState})
	// ExperienceFlags counts human.flagged events (ADR 0025) by flag reason and
	// receipt status. A flag rejected before its reason was read is counted
	// only in ExperienceEvents and ExperienceRejections.
	ExperienceFlags = Default.NewCounter("akf_experience_flags_total", "human.flagged experience events by flag reason and receipt status.",
		Label{"reason", flagReasons}, Label{"status", receiptState})
	// ExperienceRejections counts rejected experience events by reason code.
	ExperienceRejections = Default.NewCounter("akf_experience_rejections_total", "Rejected experience events by reason code.",
		Label{"reason", reasonCodes})
	// DetectorSignals counts classified runs by detector reason.
	DetectorSignals = Default.NewCounter("akf_detector_classified_runs_total", "Runs classified by the gap discovery detector, by reason.",
		Label{"reason", detectorReason})
	// ReplayComparisons counts finished replay comparisons by mode and outcome.
	ReplayComparisons = Default.NewCounter("akf_replay_comparisons_total", "Finished execution replay comparisons by mode and outcome.",
		Label{"mode", replayModes}, Label{"outcome", replayOutcomes})
	// BranchRulesetProtected is 1 when the worker last saw a ruleset the App cannot bypass, and 0 otherwise.
	BranchRulesetProtected = Default.NewGauge("akf_branch_ruleset_protected", "1 when the knowledge default branch ruleset blocks the GitHub App.")
	// RetentionRowsDeleted counts rows removed by retention, by table.
	RetentionRowsDeleted = Default.NewCounter("akf_retention_rows_deleted_total", "Rows deleted by workspace retention, by table.",
		Label{"table", retentionTables})
	// RetentionRuns counts retention passes.
	RetentionRuns = Default.NewCounter("akf_retention_runs_total", "Workspace retention passes by result.",
		Label{"result", []string{"ok", "error", "legal-hold"}})
	// HTTPRequests counts API requests by route, method and status class.
	HTTPRequests = Default.NewCounter("akf_http_requests_total", "HTTP requests by route, method and status class.",
		Label{"route", httpRoutes}, Label{"method", httpMethods}, Label{"code_class", codeClasses})
	// HTTPRequestSeconds is the handler duration by route.
	HTTPRequestSeconds = Default.NewHistogram("akf_http_request_seconds", "HTTP request duration by route.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}, Label{"route", httpRoutes})
	// PublicationOperations counts publication outcomes.
	PublicationOperations = Default.NewCounter("akf_publication_operations_total", "Publication operations by trigger and result.",
		Label{"trigger", publicationTriggers}, Label{"result", publicationResults})
	// InvestigationSteps counts investigation activity steps.
	InvestigationSteps = Default.NewCounter("akf_investigation_steps_total", "Investigation steps by kind and result.",
		Label{"kind", investigationKinds}, Label{"result", []string{"ok", "error", "legal-hold"}})
	// GitHubRequests counts GitHub API calls.
	GitHubRequests = Default.NewCounter("akf_github_requests_total", "GitHub API calls by method and result.",
		Label{"method", httpMethods}, Label{"result", []string{"ok", "error", "refused"}})
	// PublicationQueueDepth is the number of unfinished publication
	// operations of the bound workspace, by state. The worker samples it.
	PublicationQueueDepth = Default.NewGauge("akf_publication_queue_depth", "Unfinished publication operations by state.",
		Label{"state", publicationQueueStates})
	// PublicationQueueOldestSeconds is the age of the oldest queued, validating
	// or staged publication operation, and 0 when there is none. Held
	// operations wait for an operator and are not counted.
	PublicationQueueOldestSeconds = Default.NewGauge("akf_publication_queue_oldest_seconds",
		"Age in seconds of the oldest queued, validating or staged publication operation.")
	// PublicationWithheld is the number of merged files the active release
	// leaves out because their change has no valid evidence. Agents read the
	// last approved text of each, so a person has to fix the page or its source.
	PublicationWithheld = Default.NewGauge("akf_publication_withheld_files",
		"Merged files the active release leaves out for lack of valid evidence.")
	// LoopPanics counts panics recovered from the process's background loops
	// and scheduled jobs. The loop or job is started again after a delay.
	LoopPanics = Default.NewCounter("akf_background_panics_total", "Recovered panics of background loops and scheduled jobs.",
		Label{"loop", loops})
	// DBPoolConnections is the Postgres pool of this process by state.
	DBPoolConnections = Default.NewGauge("akf_db_pool_connections", "Postgres pool connections of this process by state.",
		Label{"state", poolStates})
	// DBPoolWaitedAcquires counts acquisitions that found no idle connection.
	DBPoolWaitedAcquires = Default.NewCounter("akf_db_pool_waited_acquires_total",
		"Postgres pool acquisitions that had to wait for a connection.")
	// DBPoolCanceledAcquires counts acquisitions abandoned before a connection was free.
	DBPoolCanceledAcquires = Default.NewCounter("akf_db_pool_canceled_acquires_total",
		"Postgres pool acquisitions cancelled before a connection was available.")
	// RetrievalSeconds is the duration of knowledge_search and knowledge_context
	// by configured ranking mode, operation and result. It never carries the query.
	RetrievalSeconds = Default.NewHistogram("akf_retrieval_seconds", "Retrieval duration by ranking mode, operation and result.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		Label{"mode", retrievalModes}, Label{"op", []string{"search", "context"}}, Label{"result", []string{"ok", "error"}})
	// EmbeddingRequests counts embedding provider calls by provider and result.
	EmbeddingRequests = Default.NewCounter("akf_embedding_requests_total", "Embedding provider calls by provider and result.",
		Label{"provider", embeddingProviders}, Label{"result", []string{"ok", "error"}})
	// EmbeddingTexts counts texts sent to an embedding provider.
	EmbeddingTexts = Default.NewCounter("akf_embedding_texts_total", "Texts sent to an embedding provider, by provider.",
		Label{"provider", embeddingProviders})
	// EmbeddingRequestSeconds is the duration of one embedding provider call.
	EmbeddingRequestSeconds = Default.NewHistogram("akf_embedding_request_seconds", "Embedding provider call duration by provider.",
		[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}, Label{"provider", embeddingProviders})
	// SourceSyncRuns counts finished source sync runs by provider, outcome
	// and stable failure code ("none" for a run without one).
	SourceSyncRuns = Default.NewCounter("akf_source_sync_runs_total", "Source sync runs by provider, outcome and code.",
		Label{"provider", sourceProviders}, Label{"outcome", sourceOutcomes}, Label{"code", sourceCodes})
	// SourceObjectsRejected counts source objects a sync rejected (a secret,
	// an oversized or unsupported body, a version conflict), by provider.
	SourceObjectsRejected = Default.NewCounter("akf_source_objects_rejected_total", "Source objects rejected by a sync, by provider.",
		Label{"provider", sourceProviders})
	// SourcesDenied is the number of configured, shareable, unretired sources
	// of the bound workspace whose access decision is currently deny. The
	// worker samples it after every source sync.
	SourcesDenied = Default.NewGauge("akf_sources_denied", "Shareable sources whose access decision is currently deny.")
	// SourceMaxConsecutiveFailures is the largest consecutive failure count of
	// any source of the bound workspace, sampled after every source sync.
	SourceMaxConsecutiveFailures = Default.NewGauge("akf_source_max_consecutive_failures",
		"Largest consecutive sync or permission-check failure count of any source.")
	// SourceAccessExpiresTimestamp is the earliest time, in unix seconds, at
	// which an allowed source stops being served unless a sync renews its
	// permission check (or the operator renews its attestation). It is 0 when
	// no source is allowed. An absolute time stays correct when syncs stop.
	SourceAccessExpiresTimestamp = Default.NewGauge("akf_source_access_expires_timestamp_seconds",
		"Earliest unix time at which a currently allowed source's access expires; 0 when none is allowed.")
	// ProcessReady is 1 once the worker has reached its dependencies and
	// started polling, and 0 while it is still starting or retrying.
	ProcessReady = Default.NewGauge("akf_process_ready", "1 when the process finished starting and serves work, 0 while it waits for a dependency.")
	// StartupRetries counts failed attempts to reach a dependency at startup.
	StartupRetries = Default.NewCounter("akf_startup_retries_total", "Failed attempts to reach a dependency during startup, by dependency.",
		Label{"dependency", []string{"database", "forge", "temporal"}})
)

var sourceProviders = []string{"github", "notion", "slack", "sharepoint"}

var sourceOutcomes = []string{"complete", "partial", "failed", "skipped", "revoked"}

var sourceCodes = []string{"none", "unauthorized", "rate-limited", "provider-unavailable", "not-allowlisted", "budget-exhausted",
	"permission-unknown", "attestation-expired", "provider-denied", "page-limit", "credential-unavailable", "connector-config",
	"content-rejected", "checkpoint-moved", "canceled", "not-found", "internal", "not-shareable", "operator-revoked"}

var publicationQueueStates = []string{"queued", "validating", "staged", "held"}

// Loops a process supervises. A scheduled job is counted as "job-" and its
// kind.
const (
	LoopPool             = "db-pool"
	LoopPublication      = "publication"
	LoopPublicationQueue = "publication-queue"
	LoopReconcile        = "publication-reconcile"
	LoopNotifications    = "notifications"
	LoopJobs             = "jobs"
	LoopCurationJobs     = "curation-jobs"
	LoopInvestigations   = "investigations"
)

var loops = []string{LoopPool, LoopPublication, LoopPublicationQueue, LoopReconcile, LoopNotifications, LoopJobs, LoopCurationJobs, LoopInvestigations,
	"job-reembed", "job-curation", "job-retention", "job-discovery", "job-sources"}

var poolStates = []string{"acquired", "idle", "constructing", "total", "max"}

var retrievalModes = []string{"lexical", "sections", "vector", "hybrid-rrf"}

var embeddingProviders = []string{"hash", "openai"}

// PublicationQueueStates returns the states PublicationQueueDepth reports.
func PublicationQueueStates() []string { return append([]string(nil), publicationQueueStates...) }

var httpRoutes = []string{
	"GET /healthz", "GET /readyz", "POST /v1/github/webhook", "POST /v1/sources/{id}/events",
	"GET /v1/workspace", "GET /v1/search", "GET /v1/knowledge", "POST /v1/context",
	"GET /v1/gaps", "POST /v1/gaps", "GET /v1/gaps/{id}", "POST /v1/gaps/{id}/decision",
	"GET /v1/proposals", "GET /v1/evaluations", "GET /v1/evaluations/executions", "GET /v1/evaluations/executions/{id}",
	"GET /v1/metrics/learning", "GET /v1/review",
	"POST /v1/experience/events", "GET /v1/experience/runs", "GET /v1/experience/runs/{run_id}", "GET /v1/experience/stats",
	"POST /v1/feedback", "GET /v1/feedback", "GET /v1/feedback/{id}",
	"POST /v1/feedback/{id}/classification", "POST /v1/feedback/{id}/dismissal",
	"GET /v1/learning-candidates", "GET /v1/learning-candidates/{id}",
	"other",
}

var httpMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}

var codeClasses = []string{"2xx", "3xx", "4xx", "5xx"}

var publicationTriggers = []string{"push", "pr-merge", "pr-head", "reconcile", "bootstrap", "operator", "resume"}

var publicationResults = []string{"promoted", "rejected", "held", "retry", "stale"}

var investigationKinds = []string{"prepare", "open", "review", "drain", "retain"}

// HTTPRoute returns a registered route pattern, or other.
func HTTPRoute(pattern string) string {
	for _, route := range httpRoutes {
		if route == pattern {
			return route
		}
	}
	return Other
}

// CodeClass maps an HTTP status to a fixed class.
func CodeClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return Other
	}
}

var retentionTables = []string{
	"publication_candidates", "knowledge_items", "trace_records", "curator_payloads",
	"experience_events", "experience_run_summaries", "ingestion_receipts", "query_logs",
	"evidence_links", "source_snapshots", "source_sync_runs", "source_changes",
	"knowledge_claims", "feedback", "learning_candidates", "webhook_deliveries",
	"publication_operations", "source_webhook_receipts", "source_sync_requests",
	"knowledge_source_links", "knowledge_embeddings", "knowledge_ann_embeddings",
}
