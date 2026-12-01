package telemetry

// Default is the process registry. Its instruments reset when the process
// restarts. The learning metrics report is the durable record.
var Default = NewRegistry()

// Fixed label value sets. They are the only values a label may take.
var (
	surfaces     = []string{"api", "cli"}
	reportResult = []string{"ok", "invalid", "forbidden", "unavailable", "disabled"}
	eventTypes   = []string{"run.started", "knowledge.retrieved", "knowledge.used", "tool.completed", "human.corrected", "run.completed"}
	receiptState = []string{"accepted", "duplicate", "rejected"}
	reasonCodes  = []string{"malformed_json", "unknown_field", "invalid_field", "missing_field", "unsupported_schema_version", "timestamp_future",
		"timestamp_expired", "secret_detected", "text_too_long", "run_not_available", "trace_not_available", "run_event_limit", "run_owner_unmapped"}
	replayModes    = []string{"deterministic", "live"}
	replayOutcomes = []string{"pass", "fail", "unavailable"}
	detectorReason = []string{"retrieval_empty", "stale_ref", "check_failed", "human_correction", "tool_infra", "outcome_unknown"}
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
		Label{"result", []string{"ok", "error"}})
)

var retentionTables = []string{
	"publication_candidates", "knowledge_items", "trace_records", "curator_payloads",
	"experience_events", "experience_run_summaries", "ingestion_receipts", "query_logs",
	"evidence_links", "source_snapshots", "source_sync_runs", "source_changes",
	"knowledge_claims", "feedback", "learning_candidates", "webhook_deliveries",
}
