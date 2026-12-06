package telemetry

// Review escalation and release notification instruments. Labels are fixed
// outcomes. None carries a subscriber, URL, login or identifier.
var (
	// ReviewEscalations counts review SLA escalations by result: requested
	// (reviewers asked for), audited (no reviewers configured, audit only),
	// refused (the forge or the pull request does not allow it) and error.
	ReviewEscalations = Default.NewCounter("akf_review_escalations_total", "Review SLA escalations by result.",
		Label{"result", []string{"requested", "audited", "refused", "error"}})
	// NotificationDeliveries counts release webhook delivery attempts by result.
	NotificationDeliveries = Default.NewCounter("akf_release_notification_deliveries_total", "Release notification webhook deliveries by result.",
		Label{"result", []string{"delivered", "retry", "failed"}})
)
