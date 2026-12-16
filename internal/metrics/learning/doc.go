// Package learning computes the learning metrics learning effectiveness report.
//
// The report answers one question: how are the factory's loop and the agents
// that use it doing, measured from stored events and receipts? It combines
// three kinds of evidence and never blends them:
//
//   - observational production measures (run outcomes, retrieval telemetry,
//     proposal decisions, gap lifecycle receipts) that describe what happened;
//   - controlled replay measures (paired trials of a baseline and a candidate
//     on the same cases, with the same runner and configuration), reported per
//     cohort and separately for the deterministic fixture runner and a live
//     model; and
//   - operational records (quarantines, revocations, replay safety findings).
//
// A metric is not proof of causality. A change in a rate between two windows
// says what changed, not why. Nothing here claims that a piece of knowledge
// improved a production outcome, and a replay result describes only the cases
// it ran.
//
// Every figure is computed on demand from existing tables inside one read-only
// REPEATABLE READ transaction under row-level security, so a report is
// internally consistent and deterministic: the same stored data, window,
// filters, as_of and configuration give the same report. Counts are of
// distinct canonical identifiers (runs, gaps, proposals, comparisons), never of
// events, duplicates or retries. A zero denominator gives a null value, never
// zero.
package learning
