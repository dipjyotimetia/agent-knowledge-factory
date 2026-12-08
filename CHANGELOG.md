# Changelog

All notable changes to this project are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and releases use [semantic versioning](https://semver.org/). The [upgrade runbook](docs/runbooks/upgrade.md) says how to move between releases.

## [Unreleased]

Read **Changed** before upgrading a pre-release installation: several changes refuse what was accepted before.

### Changed

- Database: the baseline migrations `001`, `003`, `005` and `007` were edited in place (audit chain uniqueness, the knowledge index and its section `fence` column, held publication candidates, withdrawal checks). A database created from `main` before this change fails with `migration <file> changed after it was applied`: recreate it. The baseline (`001` to `008`) is frozen from `v0.1.0`.
- Search index: sections now avoid cutting inside fenced code, and a section id is derived from its ordinal and text, so documents with code fences get new section ids and citations. Re-index with a fresh bootstrap (`kfactory index --bootstrap`; recreating the database, above, needs one anyway), and expect section ids that clients stored earlier to stop resolving.
- HTTP API and MCP: an agent token without `actor_id` is refused with `403 actor_required` on the gap routes (report and list), as on the experience routes. Config load warns about such a token.
- factoryd refuses to start outside `AKF_DEV` when `AKF_DATABASE_URL` is empty, `workspace.workspace_id` (`AKF_WORKSPACE_ID`) is empty, or a configured token's `token_env` is unset. The worker and `kfactory` only warn about an unset `token_env`.
- Rate limits: remote MCP tool calls spend from the same per-actor budget as `/v1`, so `/v1` and `/mcp` share one limit per actor.
- SharePoint: `base_url` must be a known Microsoft Graph host (`graph.microsoft.com`, `graph.microsoft.us`, `dod-graph.microsoft.us`, `microsoftgraph.chinacloudapi.cn`); any other host is refused, so the client credential is never posted to it.
- Source connectors: a GitHub or Notion 403 that is not a rate limit, and a Slack channel the app can no longer read (`not_in_channel`, `channel_not_found`, `is_archived`), now stop the source with `unauthorized` and keep its checkpoint, instead of skipping the object as vanished.
- Source connectors: GitHub and SharePoint listings (trees, compares, delta pages, metadata) are read under a fixed 8 MiB cap instead of `max_bytes`. A larger listing stops the source without moving its checkpoint; a GitHub compare that large falls back to a tree rescan.
- PDF extraction: zlib-compressed (FlateDecode) PDFs are now read, PNG and TIFF predictors are undone, and more PDFs are refused: names starting with `/JS`, `/JavaScript`, `/Launch`, `/EmbeddedFile`, `/RichMedia`, `/Encrypt`, `/FFilter` or `/FDecodeParms`, and an `/OpenAction` that is not a direct destination array (also `#xx`-escaped, and inside Flate streams: every Flate in a chain is applied and each layer scanned, before and after the predictor); a Flate stream that does not inflate cleanly; streams that inflate past the size cap in total; more than 1024 streams; a `stream` keyword with no `endstream`; any `/Filter` in a stream's dictionary region whose value is not a name or array of Flate or image-only filters (LZW, ASCIIHex, ASCII85, RunLength, Crypt, unknown or indirect); predictor parameters that cannot be read (indirect `/DecodeParms` or `/DP`, conflicting or out-of-range values, or a predictor on a chain of several Flate filters); and an image-only filter (DCT, JPX, CCITTFax, JBIG2) on a stream whose own dictionary is not an image XObject (`/Subtype /Image`, no `ObjStm`, `XRef` or `Form`). A glued keyword (`/Length 77stream`) is still recognised, while words such as `upstream` or `Bitstream` are not keywords. A bare `/F` (external file) key is not refused.
- Secret scanner: matches any PEM private key header and armored PGP private key blocks, connection strings with a password (mysql, mariadb, mongodb, redis, amqp, mssql, sqlserver, including an empty user) and temporary AWS `ASIA` key ids. Content that passed before may now be rejected or redacted.
- Governance: a lifted withdrawal still denies the exact text it was raised against, so a rollback to a release that carries it is refused and a commit that restores it is not served.
- `kfactory init` is idempotent: on an existing workspace it prints `workspace <id> already initialized` and exits 0, and it refuses when the configured knowledge repository or root differs from the stored row ([upgrade runbook](docs/runbooks/upgrade.md#migration-errors)). It applies a changed display name, and a changed non-zero retention, to the existing row and prints what it changed.
- Gap reports with an unknown `severity` are rejected with `400 invalid_report` (field `severity`, reason `invalid_value`) instead of being stored.
- Helm chart: `worker.temporalAddress` and `worker.temporalNamespace` moved to `temporal.address` and `temporal.namespace`. The image defaults to `ghcr.io/dipjyotimetia/agent-knowledge-factory` with the chart `appVersion` as tag. The worker's default memory limit is 2Gi. factoryd's grace period is 60s. The factoryd `preStop` sleep needs Kubernetes 1.30 and is left out on an older cluster.
- `AKF_DEV`: factoryd and factory-worker log the notice at error level, so `AKF_LOG_LEVEL=error` does not hide it.
- Curator inputs: the published skills the procedure overlap check reads (and that can reach the curator) now pass the same release and withdrawal checks as search. A skill an operator withdrew, one whose source was revoked or narrowed in scope, and every skill of a quarantined or disabled release are no longer listed. Before, only approval and supersession were checked.
- Governance claim scan: it reads the active release through the same served-item check as search, so a structured data-access contract outside its window no longer makes claims.
- Curator withdrawn paths: an item whose withdrawal check cannot be decided is treated as withdrawn (fail closed). Expired or stale items stay readable to the curator, as before.
- Database: `008_row_level_security.sql` creates one policy name, `workspace_isolation`, on every tenant table (the operational core tables used `<table>_workspace`). Recreate a database created from `main` before this change. Each workspace transaction now sets the workspace, the authorization tags and the statement timeout in one statement instead of three.
- Internal: `internal/experience` is the only package that reads its tables. Feedback and the curator read experience through `experience.RunCitesRevision`, `ForeignRun`, `RunOwners`, `SummarizeEvent` and `EventKnowledgeURIs` (ADR 0023 §4), and a test fails when another package names `experience_events`, `experience_run_summaries` or `experience_knowledge_links`; storage, erasure, the metrics packages and the one bounded steering join are allowlisted. No behavior change.

### Added

- `GET /v1/knowledge` without `uri` lists item metadata of the active release (paged, no body). MCP tools `knowledge.list` and `knowledge.list_gaps` match the REST lists. `GET /v1/gaps` pages with `limit` and `next_cursor`.
- Gap validation errors name the field and reason (`400 invalid_report` with `field` and `reason` on HTTP; `gap rejected: invalid_report field=... reason=...` on MCP), never the value. MCP tool errors start with a stable code, and `sdk/go/akf` maps each to the REST status.
- `AKF_LOG_LEVEL` (debug, info, warn, error) for factoryd and factory-worker. The worker and `kfactory` also warn when `AKF_DEV` is on.
- Helm chart: `knowledge.*`, `temporal.*` (also on factoryd, for reviewer actions), `extraVolumes`, `extraVolumeMounts`, `imagePullSecrets`, `serviceAccount`, `podAnnotations`, `podLabels`, `ingress`, `factoryd.probeScheme`, `factoryd.preStopSleepSeconds`, `logLevel`, `image.digest`, and `NOTES.txt`.
- Compose: a one-shot `factory-init` service runs `kfactory init` before factoryd and the worker start.
- Release workflow: a GitHub Release with signed binaries, checksums and an SBOM; a linux/amd64 and linux/arm64 image; the chart as an OCI artifact. The tag must be `vMAJOR.MINOR.PATCH[-PRERELEASE]`, and a re-run replaces the release files.
- Install, upgrade and contribution guides, and a security policy.

### Fixed

- Source connectors: a rate-limited GitHub 403 (`Retry-After`, `X-RateLimit-Remaining: 0`, secondary limit) or a Notion 403 with `Retry-After` is no longer read as a permission denial, which after two runs revoked the source and purged its evidence.
- GitHub: a compare under 300 files but over the listing cap no longer fails every run with the checkpoint stuck.
- Investigation recovery: orphaned, parked and `pending-pr` attempts recover, and abstentions are retried.
- Publication: a release operation no longer repeats the release gate, and timed-out runs finish.
- Helm chart: a default install no longer crashloops. Values with no safe default (`workspaceId`, `knowledge.owner`, `knowledge.repo`, `env.extraSecret`) fail the render with a message. The migration job gets `env.extraSecret`. The ConfigMap is an ordinary release resource, so pods roll on a config change and `helm rollback` restores it. A default install on Kubernetes 1.28 or 1.29 no longer fails on the `preStop` sleep action.
- Compose: a cold start converges without a GitHub App.
