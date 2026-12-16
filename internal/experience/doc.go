// Package experience is the owner of experience event ingestion and the run
// reducer (experience ingestion).
//
// Experience is a sanitised, immutable signal from a task run. It is a
// hypothesis input for later learning stages (learning discovery, feedback classification, procedure mining, execution replay, learning metrics, remote MCP). It
// is never authoritative evidence, never a credential and never approved
// knowledge. Nothing in this package opens a proposal, publishes, or fetches a
// URL or file named by an event.
//
// Pipeline:
//
//	raw batch  -> DecodeBatch  -> DecodeEvent (strict, versioned, sanitised)
//	           -> Store.Commit (one transaction: dedup, ownership, rate limit,
//	              append events/links/receipts, reduce touched runs)
//	the FromOTelJSON adapter emits Envelope values that enter
//	the same pipeline, so there is one validation path.
//
// Downstream consumers read through Store.ListEvents (cursor ordered by
// received_at then id), Store.ListLinks, Store.GetRun and Store.ListRuns.
// Code that already holds a workspace transaction uses the functions in
// read.go. No other package writes SQL against the experience tables (ADR 0023
// §4; enforced by TestOnlyExperienceNamesItsTables). Event
// consumers must de-duplicate by event ID and must treat CorrectionText as
// untrusted data. A human.flagged event (ADR 0025) carries only an enumerated
// FlagReason: no text and no knowledge references.
package experience
