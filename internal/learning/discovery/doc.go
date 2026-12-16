// Package discovery is the shared candidate detector and checkpoint (learning discovery).
// It is the single candidate-to-gap mechanism: procedure mining, source drift, knowledge conflicts and learning metrics add
// detector kinds and reuse the scanner, checkpoint, quota, outbox, dismissal
// and expiry rather than building a second pipeline.
//
// A scan pages the experience stream by (received_at, id), re-evaluates every
// run those events touched from its stored summary and events, and records
// signals against candidates in the same transaction that advances the
// checkpoint. An eligible candidate becomes a gap only through the outbox: the
// link is written atomically with the status change and the daily quota, the
// gap is created idempotently through the existing gap service, and the
// investigation starts through the canonical queue.
//
// Candidates are untrusted metadata. They cannot publish, call a source or
// open a proposal. No raw run text, correction text or tool argument is read,
// stored or placed in a gap.
package discovery
