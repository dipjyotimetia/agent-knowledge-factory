# ADR 0030: The release gate reads stored evidence, and leaves out what it cannot prove

- Status: accepted
- Date: 2026-12-22

## Context

A review before the first installation found that the release gate fetched
its evidence from the providers on every run, at the commit configured that
day. Four faults followed from it:

- A provider outage or rate limit rejected releases that had nothing to do
  with that provider.
- Moving a pin made pages that cite the old commit unprovable, although
  nothing about them had changed.
- One merged change without valid evidence rejected the head, so nothing
  merged after it could be released until a person reverted it.
- Tracked sources were synced, checked and watched for drift, but neither the
  gate nor an investigation ever read them as evidence.

The same review found that source permission checks, retention and re-embedding
did not start until Temporal answered, that a panic in one background loop
ended the worker, and that a batch job could outlive its lease.

## Decision

### 1. Evidence is read from storage

Source sync and investigations store immutable, digest-addressed versions in
`source_snapshots`. The gate reads those and contacts no provider
(`sources.Store.CitedEvidence`). For each resource a page cites it reads the
version the page names, or the current one when it names none, and only where
`source_access_allowed` answers yes at that moment. What is not stored,
registered or shareable is no evidence. A version that a source has replaced
supports only text that cites exactly that version, so nobody can write
against a superseded policy without saying so. A curator proposal says so by
recording its exact versions: if the source moves between the proposal and the
merge, the proposal is still judged against the versions its reviewer saw, and
drift detection then flags the page. Authority (`contract`,
`policy`, `secondary`) comes from the operator's configuration, and a change to
it applies to every stored version at the next reconcile.

### 2. A change without evidence is left out, and the rest is released

This was put to the project owner, who chose it over stopping every release.
Each file that differs from what the active release serves has to be a
validated curator change or be supported by current contract or policy text. A
file that fails is *withheld*: the release serves its last approved text, or
nothing if it is new. A curator pull request and a skill directory are served
whole or not at all.

The gate is not weaker for it. Nothing unproven is served, every other check
(structure, secrets, quarantine, lifecycle, retrieval, execution) still
rejects the whole candidate, and what is served is always the text of a Git
commit: the receipt and the release record the commit each withheld file is
served from and a digest of the served tree. A gap whose fix is withheld stays
open. Each withheld file is audited once (`publication-withheld`), counted in
`akf_publication_withheld_files`, alerted on (`AKFPublicationWithheld`), listed
by `kfactory publication status` and carried in the release notification. The
file is released at the same commit once its evidence is valid.

These still reject the candidate, on purpose:

- A page that did not change but cites a source that has been revoked. The
  last approved text cites it too, so there is nothing safe to fall back to.
- Quarantined content, even when it is withheld. Quarantine is an operator's
  denial of the commit, so the text has to leave Git. The same check reads the
  served tree, because the text served in place of a withheld file comes from
  an older commit, which may be the quarantined one.
- The first release, which has no approved text to fall back to. This includes
  the first one after a quarantine that left nothing safe to serve: a merged
  proposal that no longer validates, or text an earlier release left out,
  rejects it until the evidence is valid or the text leaves Git.

A deleted page is not withheld. Removing knowledge needs no evidence; the
critical retrieval cases decide whether it may go.

### 3. Tracked sources supply evidence

An investigation reads the pinned sources as before, plus at most ten stored
documents of the tracked sources that the gap is about: those cited by the
pages it names, then those whose text matches it
(`sources.Store.GapEvidence`). They count against the same source budget, and
the merged proposal is checked against the exact versions it recorded.

### 4. Work that protects readers does not wait for Temporal

Source sync, retention and re-embedding start as soon as PostgreSQL, the branch
ruleset and the source registry are ready. Only the jobs that start an
investigation wait for Temporal. Each background loop is restarted after a
panic, with backoff; one that keeps failing makes the worker not ready
(`akf_background_panics_total`, `AKFBackgroundPanics`). A release that panics
spends an attempt and ends `retry-exhausted`, like any other failure. A batch job that cannot
renew its lease is stopped before the lease ends.

### 5. One claim shape

A deterministic extractor used to store claims without evidence spans, checked
by a weaker validator than a model's. Every stored proposal now carries spans,
and `curator.Validate` refuses one that does not. An extractor edit whose
evidence cannot be located is refused before a pull request is opened. The
weaker check remains for a person's direct edit, which names a source and not
a place in it.

## Consequences

- `kfactory sources sync`, the worker or `kfactory index --run` has to have
  stored a source before a page that cites it can be released. A new pin takes
  effect at the next sync.
- A revocation purge stays final: a purged version still proves that a citation
  existed, by digest, and can support no new text.
- Changing only the version a page cites is a change to the page, so it needs
  current support like any other.
- Reconciliation asks the forge only about pull requests whose text is in the
  head, and keeps up to 64 MiB of verified trees between passes.
