// Package learning turns sanitised experience into ranked learning hypotheses
// (KF-27). It holds the pure part: candidate types, trusted classification
// policy, canonical signatures, scoring and the detectors. It performs no I/O.
//
// A learning candidate is a hypothesis linked to experience events. It is not
// evidence, not approved knowledge and not a credential. A detector never
// publishes, never calls a source and never copies free text from an event.
// Failure after retrieval is correlation, so every gap built from a candidate
// is labelled a hypothesis and carries no claim of root cause.
//
// A new detector kind (KF-30, 31, 33, 36) implements Detector, declares a
// KindSpec and is passed to discovery.Config.Detectors. The scanner,
// checkpoint, quota, outbox, dismissal and expiry are shared. A kind that needs
// its own durable records or eligibility rule also implements discovery.Hook.
// KF-30 (internal/learning/procedure) is the worked example of both.
package learning
