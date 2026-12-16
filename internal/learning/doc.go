// Package learning turns sanitised experience into ranked learning hypotheses
// (learning discovery). It holds the pure part: candidate types, trusted classification
// policy, canonical signatures, scoring and the detectors. It performs no I/O.
//
// A learning candidate is a hypothesis linked to experience events. It is not
// evidence, not approved knowledge and not a credential. A detector never
// publishes, never calls a source and never copies free text from an event.
// Failure after retrieval is correlation, so every gap built from a candidate
// is labelled a hypothesis and carries no claim of root cause.
//
// A new detector kind (procedure mining, source drift, knowledge conflicts, learning metrics) implements Detector, declares a
// KindSpec and is passed to discovery.Config.Detectors. The scanner,
// checkpoint, quota, outbox, dismissal and expiry are shared. A kind that needs
// its own durable records or eligibility rule also implements discovery.Hook.
// procedure mining (internal/learning/procedure) is the worked example of both.
package learning
