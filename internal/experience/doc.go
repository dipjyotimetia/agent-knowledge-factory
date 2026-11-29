// Package experience is the owner of experience event ingestion and the run
// reducer (KF-26).
//
// Experience is a sanitised, immutable signal from a task run. It is a
// hypothesis input for later learning stages (KF-27, 29, 30, 35, 36, 37). It
// is never authoritative evidence, never a credential and never approved
// knowledge. Nothing in this package opens a proposal, publishes, or fetches a
// URL or file named by an event.
//
// Pipeline:
//
//	raw batch  -> DecodeBatch  -> DecodeEvent (strict, versioned, sanitised)
//	           -> Store.Commit (one transaction: dedup, ownership, rate limit,
//	              append events/links/receipts, reduce touched runs)
//	adapters (FromOTelJSON, FromTranscript) emit Envelope values that enter
//	the same pipeline, so there is one validation path.
//
// Downstream consumers read through Store.ListEvents (cursor ordered by
// received_at then id), Store.ListLinks, Store.GetRun and Store.ListRuns. Event
// consumers must de-duplicate by event ID and must treat CorrectionText as
// untrusted data.
package experience
