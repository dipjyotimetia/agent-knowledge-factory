// Package feedback owns human feedback classification and learning (feedback classification).
//
// Feedback is an observation. It is never evidence, never a credential and
// never a source of authority. A feedback row records who said what about
// which published release, with the actor and role taken from the
// authenticated principal and never from the request. The text is bounded,
// redacted and screened before it is stored.
//
// A classification says what kind of statement it is (a durable domain,
// procedure or data-access correction, a personal preference, task context, a
// temporary exception, a review comment or unknown), how widely it applies
// (task, actor, team or workspace), for how long, and how much to trust it
// (unverified, reviewer-attested or source-backed). Classifications are
// appended, never updated. Only the evidence validator can record
// source-backed. A reviewer attestation is a lead, not publication authority.
//
// There is no global consumed marker. A curator attempt asks
// ListRelevantFeedback for the observations that name the knowledge it
// investigates, and the proposal it produces links to exactly those, with a
// disposition per link. A rejected proposal leaves the feedback available, and
// the same feedback cannot produce another proposal without new evidence.
//
// The package performs no network I/O. A model classifier is an optional
// interface, bounded by a call budget, and sees only sanitised text.
package feedback
