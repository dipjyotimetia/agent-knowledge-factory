# Upgrade notes: December 2026 review fixes

These notes describe the review-fixes branch. Git remains the source of truth for approved knowledge. This branch is not published knowledge until a person merges the pull request.

## What changes for an existing deployment

- Bearer tokens must be at least 32 bytes unless `AKF_DEV` is on. A `token_env` that is unset is skipped and logged. The authenticator stores only SHA-256 digests.
- An agent can read the gaps it filed and the canonical gap of a duplicate it filed. `GET /v1/proposals` is curator and reviewer only.
- Pull requests require a pinned base. The GitHub App installation token is limited to the knowledge repository with contents write, pull requests write, and metadata read.
- The worker refuses to start unless a ruleset on the default branch requires a pull request and blocks fast-forward, and the App cannot bypass any ruleset. `AKF_REQUIRE_BRANCH_RULESET=0` works only with `AKF_DEV`.
- Webhook replay matches the SHA-256 of the signed body as well as the delivery id. Deliveries older than 30 days with no publication operation are deleted.
- `factoryd` migrates with `AKF_INSTALLER_DATABASE_URL` and then closes that pool. It exits if that URL is missing, unless `AKF_DEV` is on. The API role must be `NOSUPERUSER` and `NOBYPASSRLS`.
- Retention deletes in batches and heartbeats. Search adds trigram indexes on `knowledge_items.body` and `knowledge_sections.body`.
- A configured GitHub App that cannot be wired fails process start. With no GitHub configuration, `/readyz` reports publication disabled and a verified webhook answers 503.
- Review-check failures are logged. On the new workflow version, 24 consecutive failures fail the investigation. Schedules are updated when the interval changes. `AKF_PAUSE_INTAKE` pauses a schedule and later unpauses only that note.
- Migrations take an advisory lock, store a checksum, and refuse a file that sorts before the newest applied migration unless `AKF_ALLOW_OUT_OF_ORDER_MIGRATIONS=1`.
- GitHub calls time out after 30 seconds. A missing gap is 404. Any other gap read error is 500. An unmapped pull request is 404 `unmapped_pull_request`. An identity mismatch is 403.
- A publication operation is claimed at most `AKF_PUBLICATION_MAX_ATTEMPTS` times (default 20) and then rejected with reason `retry-exhausted`. The wait doubles from 15 seconds up to 15 minutes.
- The V1 curation workflows (`TriageGapWorkflow`, `DrainOpenWorkflow`) were removed; the worker had already stopped registering them. Every investigation runs `InvestigateGapWorkflowV2`. A V1 history still open on a server cannot replay: drain it or import it with `kfactory curate --import-legacy` before upgrading (see the [investigation upgrade runbook](runbooks/investigation-upgrade.md)).
- The worker metrics port serves `/healthz` and `/readyz`. `/readyz` pings the database and Temporal and does not return the error. An unstamped binary reports version `dev`.

## Migrations

Apply 023, 024 and 025 with the installer role. They are additive. Migration 021 stays unused.

- `023_webhook_digest.sql` adds webhook event and payload digest columns.
- `024_search_trgm_body.sql` builds trigram indexes. On a large `knowledge_items` table, create those indexes `CONCURRENTLY` before the upgrade so the migration finds them.
- `025_publication_attempts.sql` adds `publication_operations.attempts`.

## New environment variables

| Variable | Default |
|---|---|
| `AKF_DB_MAX_CONNS` | 8 |
| `AKF_DB_STATEMENT_TIMEOUT` | 15s for factoryd; 5m for the worker when unset (was no timeout; set `0` to keep that). Candidate staging always runs without one |
| `AKF_HTTP_READ_TIMEOUT` | 30s |
| `AKF_HTTP_REQUEST_TIMEOUT` | 30s |
| `AKF_GITHUB_TIMEOUT` | 30s |
| `AKF_PUBLICATION_MAX_ATTEMPTS` | 20 |
| `AKF_RETENTION_BATCH` | 1000 |
| `AKF_REQUIRE_BRANCH_RULESET` | 1 |
| `AKF_MIGRATE_ON_START` | 1 |
| `AKF_ALLOW_OUT_OF_ORDER_MIGRATIONS` | off |
| `AKF_REQUIRE_LIVE` | unset; the CI temporal job sets it |

The same rows are in [operations guide section 7](operations-guide.md#7-environment-variables-and-config-fields) and `.env.example`.

## Manual steps before production

- [ ] Put a ruleset and `CODEOWNERS` on the knowledge repository default branch exactly as the [GitHub App runbook](runbooks/github-app.md) says. The GitHub App must not be able to bypass the ruleset. Classic branch protection is not enough for the worker check.
- [ ] Install the GitHub App only on the knowledge repository, with contents write, pull requests write, and metadata read.
- [ ] Give the API role `NOSUPERUSER NOBYPASSRLS`. Set `AKF_INSTALLER_DATABASE_URL` to a separate migration role.
- [ ] If `knowledge_items` is large, create the migration 024 indexes `CONCURRENTLY` before upgrading.
- [ ] Rotate static tokens so each is at least 32 bytes.
- [ ] Mark the Temporal CI job required after it is green.
- [ ] For the sandbox workflow, set `RUN_GITHUB_SANDBOX=true`, the App secrets, `SANDBOX_ADMIN_TOKEN`, the Notion and Slack read secrets, and the `SANDBOX_*` repository variables. `SANDBOX_ADMIN_TOKEN` is not the App token. It closes the trial pull request and deletes the curator branch.
- [ ] Grant the release workflow packages write so it can push `ghcr.io/<owner>/<repo>:<tag>`.

## Deviations from the review plan

- The branch is based on `main` after the Dependabot `x/sys` merge. The open MCP SDK and Temporal SDK updates are not included.
- The request-id and metrics commit was added after the live-Temporal CI commit. Those commits were already pushed, so the planned order was not rewritten.
- When a proposal has no base SHA, the open step pins the pull request to the forge head and does not store that SHA on the proposal.
- `EnforceRetention` takes a variadic options argument so existing callers still compile.
- The section search arm reuses the existing pattern argument. It does not add another one.
