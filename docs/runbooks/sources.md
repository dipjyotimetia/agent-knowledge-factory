# Source connectors, drift and revocation

KF-31 turns the pinned evidence fetch into incremental, bounded, immutable and permission-aware source discovery. This runbook is the operator contract. The security properties are in [security](../security.md#source-connectors-and-revocation-kf-31).

## What a source is

A source is configured under `sources[]` with a stable `id`. The id plus the provider connection identify it (`github:owner/repo`, `notion:host`, `slack:host/channel`). Evidence, snapshots, changes, checkpoints and reverse links are stored under that identity, so two sources that expose the same path never share a row. A source without an `id` is not registered and is never authority. Changing the provider connection behind an existing id is refused and revokes the source: use a new id.

| Field | Meaning |
|---|---|
| `mode` | `pinned` (default) reads exactly the configured revision. `tracked` follows a ref or an allowlisted scope. |
| `pin_sha` xor `tracked_ref` | GitHub only. Exactly one, matching `mode`. |
| `credential_ref` | `env:NAME` or `oauth:NAME`. A literal secret fails config load and the database refuses it. `oauth:NAME` is read from `AKF_OAUTH_NAME`, which the process may fill from a local secret store at start. The value is never stored. |
| `acl` | `workspace` (default) or `mapped`. In both modes a tagged object is visible only to a caller whose tags overlap, and empty tags never hide an object. `mapped` requires principals: an object without any is stored as `acl:unknown`. SharePoint defaults to `mapped`. |
| `default_authz_tags` | GitHub, Notion and Slack only. Static `user:` or `group:` style tags stored on every object of the source, so only callers presenting an overlapping tag see it. Changing the list retags stored objects at the next reconcile. |
| `webhook_secret_ref` | Optional `env:NAME` or `oauth:NAME` for `POST /v1/sources/{id}/events`. Empty disables the webhook. |
| `tenant_id`, `client_id`, `site_id` or `site_host`+`site_path`, `drive_ids`, `auth` | SharePoint only. `auth` is `client_secret` (default) or `certificate`. The secret or PEM is `credential_ref`, never a literal. |
| `allow_hosts`, `base_url` | Allowed `host` or `host:port` values. https only. Credentials in `base_url` fail config load. |
| `allow_paths`, `paths`, `channel` | GitHub path prefixes, Notion root page ids and Slack channel or message timestamps. |
| `classification` | Prefix to `contract`, `policy` or `secondary`. The empty key is the provider default. Assigned by the operator, never inferred from text. |
| `workspace_shareable` | Default `false`. Only a shareable source can reach the curator, the model and the published index. |
| `shareable_until` | RFC 3339 attestation expiry. Required for Notion and Slack, which have no API that states who can read an object. |
| `permission_ttl` | How long a successful permission check stays valid (`1m` to `168h`, default `24h`). Unknown and expired both deny. |
| `poll_interval` | Scheduled sync interval (default `15m`, minimum `1m`). |
| `max_requests`, `max_bytes`, `max_changes` | Per-run HTTP request budget (default 200, ceiling 2000), per-document response and per-snapshot byte cap (1 MiB, ceiling 2 MiB; listings such as a Git tree, a compare or a Graph delta page have a fixed 8 MiB cap instead), and changes recorded per run (500, ceiling 5000). |
| `overlap_seconds` | Slack only: how far a scan re-reads before its high-water mark (default 300). |

A tracked GitHub source resolves `tracked_ref` once per scan to a commit SHA, diffs the previous head against it (compare API, bounded) or lists the tree on the first scan, and fetches changed files by that SHA. A rename is a tombstone for the old path plus an add. A history that is not a fast-forward falls back to a bounded full rescan and is flagged `non-fast-forward`. The compare API returns at most 300 changed files for a whole comparison, so a diff that reaches 300 files is treated as incomplete and also rescans, flagged `diff-truncated`; so does a compare response larger than the 8 MiB listing cap. A tree that GitHub reports as truncated is never a complete listing (flag `tree-truncated`), so nothing is inferred deleted from it. A path that is not a readable file at the scanned commit (a symlink, a submodule, a directory, or a file too large for the contents API) is rejected with a reason code and the scan moves on. A 403 that is not a rate limit is a refusal: the source stops with `unauthorized` and its checkpoint stays put, so the change is read again once access returns. A Notion 403 and a Slack channel that the app can no longer read (`not_in_channel`, `channel_not_found`, `is_archived`) stop the source the same way and still count as a denial in the permission check. A rate limit is never a denial: a GitHub 403 with `Retry-After`, `X-RateLimit-Remaining: 0` or a secondary-limit message, and a Notion 403 with `Retry-After`, fail the permission check as `rate-limited` and leave the source's access state and evidence alone. A Notion source reads its allowlisted root pages and their direct child pages with pagination. A tracked Notion scan that reads every root and every page of their children is a complete listing: a known child page it does not return (moved under a parent outside the allowlist, or hard-deleted) is tombstoned as `absent-from-listing`. As for every provider, nothing is inferred deleted from an empty listing. The page version is `last_edited_time`. The body is markdown rendered from `GET /v1/blocks/{id}/children`, including nested blocks. The page object has no body field, and a child page or child database is a separate location, not inlined. A Slack source reads one channel with a cursor and an overlap window, and reads `conversations.replies` for each thread parent in that window, with the same overlap bound. A reply is its own location `slack://{channel}/{ts}` and its snapshot metadata carries `parent` set to the parent timestamp. An edit is a new version. A message that stops appearing is never inferred deleted. An explicit tombstone is.

## Running it

The worker reconciles the registry at start and schedules `SyncSourcesWorkflow` (`akf-sources-<workspace>`) at the shortest `poll_interval` of the shareable sources. The workflow reconciles, syncs each source in turn, then scans for drift. A source that fails never stops the next, and each source has its own checkpoint.

```bash
kfactory sources sync [--source <id>] [--force]   # run now, print counts and codes
kfactory sources status                            # lag, errors, access state, revocations
kfactory sources list                              # id, provider, mode, classification, shareable
kfactory sources revoke --source <id> [--location <loc>] --reason <code> --yes   # operator
```

`status` and `list` print metadata only: no content, URL, cursor or credential. `lag_seconds` is the time since the last successful scan, and `-1` means never. `consecutive_failures` and `last_error_code` explain a stalled source. Codes: `unauthorized`, `rate-limited`, `provider-unavailable`, `not-allowlisted`, `budget-exhausted`, `permission-unknown`, `attestation-expired`, `provider-denied`, `page-limit`.

## Signed source webhooks

`POST /v1/sources/{id}/events` wakes one source. It is not a bearer route. The source's `webhook_secret_ref` (`env:NAME` or `oauth:NAME`) is the HMAC key. Send `X-AKF-Workspace`, `X-AKF-Timestamp` (unix seconds, within five minutes) and `X-AKF-Signature-256` (`sha256=` HMAC-SHA256 of `timestamp + "." + body`). The body is `{"kind":"upsert","locations":["..."]}` with kind `upsert`, `delete` or `permission-change`. Locations are optional and must sit inside the source allowlist. A replay of the same signed delivery (same timestamp and body) is one sync request. The same body under a new timestamp is a new request. The handler enqueues the sync. It does not fetch the provider. `kind` and `locations` are validated and recorded but do not change what the sync does: every kind runs an ordinary scan of the source, and an object is withdrawn only by what that scan observes (an archived or absent page, a provider tombstone or a failed permission check). To withdraw one location at once, use `kfactory sources revoke --location`. The next source schedule runs a source that has a pending request even when its poll interval has not elapsed. The secret is not stored.

## SharePoint

`provider: sharepoint` reads one site through Microsoft Graph. It is read-only. App-only auth is client credentials (`auth: client_secret`, the secret in `credential_ref`) or a certificate (`auth: certificate`, the PEM of the certificate and private key in `credential_ref`). `tenant_id` and `client_id` are not secrets. Set `site_id`, or `site_host` and `site_path`. `drive_ids` limits document libraries. Leave it empty to read every document library on the site.

Discovery uses drive delta queries and the site pages list. A drive item is pinned by its eTag. A page is pinned by its eTag. Text is extracted from site pages, docx and pdf only, and only up to `max_bytes`. A pdf with JavaScript, launch, embedded-file, external-file or encryption markers, or with a stream the scan cannot read, is refused (see the [bulk import runbook](bulk-import.md) for the rules). Other files are not stored. A file larger than `max_bytes`, or one Graph gives no download URL for, is rejected for that version with a reason code and the scan moves on; it is fetched again when its eTag changes. Graph listings (delta pages, the pages list, item metadata) are read under a fixed 8 MiB cap rather than `max_bytes`, and a listing larger than that stops the source without moving its checkpoint. A deleted drive item is a tombstone. Absence is a deletion only for a scan that listed the whole site. A later delta does not treat a missing row as a delete. A delta scan lists only the items Graph reports as changed, and a permission-only change is not guaranteed to be among them. So at most every 24 hours the next scan drops its delta links and lists every drive whole: each item's permissions are read again, an item whose permissions changed gets a new content identity and new tags, and absent items are tombstoned. Until that scan, an unchanged item can keep the tags it had before a permission-only change. The drive list and each item's permission list follow Graph's `@odata.nextLink` for up to 20 pages; a longer list stops the source rather than storing a partial tag set.

Drive item permissions, inherited ones included, become tags. An Entra user or group becomes `user:<object-id>` or `group:<object-id>`. A SharePoint site group (Owners, Members, Visitors or a custom group, which is how ordinary site inheritance shows up) becomes `spgroup:<web-id>:<group-id>`: `web-id` is the last comma-separated part of the site id (`host,site-guid,web-guid`), lowercased, and `group-id` is the site group's number. A grant the connector cannot map to a caller principal (a SharePoint site user without an Entra id, an application, a device, or a sharing link that names no one, such as an organization or anonymous link) adds `acl:unknown`. An item whose only grants are unmappable is therefore hidden from every caller in both `mapped` and `workspace` modes, and an item with mapped grants as well stays visible to those principals only. Display names are not stored. A tagged object is hidden from a caller who presents no tags and from a caller whose tags do not overlap. Site pages have no permission list on the Graph `sitePage` resource, so they are stored as `acl:unknown` and are hidden from every caller in `mapped` and `workspace`. SharePoint defaults to `acl: mapped`. `acl: workspace` stores an item whose permissions come back empty as untagged (visible). Site pages cannot be made visible: cite a drive document instead. `allow_hosts` defaults to the Graph host of `base_url` and its login authority: `graph.microsoft.com` and `login.microsoftonline.com` (the default), `graph.microsoft.us` or `dod-graph.microsoft.us` and `login.microsoftonline.us`, or `microsoftgraph.chinacloudapi.cn` and `login.chinacloudapi.cn`. The token is requested from that login authority and scoped to that Graph host. Any other `base_url` host is refused, so the credential is never sent to it. If you set `allow_hosts`, include the login host. Only `*.sharepoint.com` download hosts are accepted without listing: in a national cloud, list the tenant download host (for example `contoso.sharepoint.us`) in `allow_hosts`. A file download uses the Graph download URL without the Graph bearer token, and only on `*.sharepoint.com` or an allowlisted host.

Entra app registration, done by the owner, not by this service:

1. Register an application in the tenant. Note the tenant id and application (client) id.
2. Create a client secret or upload a certificate. Put the secret or the PEM in the environment named by `credential_ref`. Do not write it into config or Git.
3. Grant Microsoft Graph application permission `Sites.Selected`. Admin consent is required. `Sites.Selected` does not grant every site.
4. Grant the app access to the one site, for example with `POST /sites/{site-id}/permissions` as a Global Admin or SharePoint Admin, role `read`. Do not grant `Sites.Read.All` or `Sites.FullControl.All` for this connector.
5. Optional sandbox: set `SANDBOX_SHAREPOINT_TENANT_ID`, `SANDBOX_SHAREPOINT_CLIENT_ID`, `SANDBOX_SHAREPOINT_CLIENT_SECRET` and `SANDBOX_SHAREPOINT_SITE_ID`, then `go test -tags sandbox ./internal/ingestion/sharepoint/`. Without those values the test skips.

A token's `authz_tags` must use the same `user:`, `group:` and `spgroup:` ids the Graph permission objects carry. Membership of a SharePoint site group is not expanded: give a caller `spgroup:<web-id>:<group-id>` only if it belongs to that group. A token with no tags does not see mapped SharePoint objects.

First use: run `kfactory sources sync` (or start the worker) so the registry and the access state exist, then `kfactory publication resume`. Until a source has a successful permission check it denies, and publication rejects trees that cite it with `source-revoked` or `source-unregistered`.

## The permission decision

One database function, `source_access_allowed(workspace, source, location)`, answers for serving, publication, evaluation and rollback. A source is shareable when the operator configured it so and its attestation has not expired, and its last permission check says allow and has not expired, and the object is not revoked or (for Notion and Slack) deleted. GitHub proves access with a repository read. Notion and Slack prove reachability only, so shareability rests on the operator's expiring attestation.

Item tags (`source_objects.authz_tags`) narrow that decision. An object with no tags is unchanged. A tagged object is visible only to a caller whose token `authz_tags` overlap, whatever the `acl` mode. The release gate, promotion, baseline evaluation, rollback and governance scans run without tags, so a tagged object fails them with `source-revoked`. GitHub, Notion and Slack objects are untagged unless `default_authz_tags` is set, so their decision does not change. The connector SDK is [`sdk/go/akfsource`](../../sdk/go/akfsource). The three connectors implement that interface and are registered with it. A sync cursor moves only after the page commits (`Checkpoint`).

Changing `default_authz_tags` or `acl` takes effect at the next reconcile (`kfactory sources sync` or the worker schedule).

A failed check records the failure and keeps the previous check's own expiry. A transient failure is therefore never a deletion and never an immediate denial, and a source that cannot be checked stops being served when its last proof expires.

## Revocation

A source becomes denied when a permission check confirms the provider denies it, when its configuration stops being shareable or is removed, when its attestation lapses, or when an operator revokes it. An object is revoked when the provider reports a permission change on it, when a Notion page or Slack message the owner deleted is tombstoned, or by `--location`.

In one transaction under the workspace row lock a revocation: records the access state, marks the object's reverse links revoked permanently, counts the affected items of the active release, advances the publication generation (which fences every staged promotion), purges retained snapshot bodies and marks the provenance links of gaps that rested on them `rejected`, and appends a `revocation_events` row and an audit record. Reads in the same statement as the next query exclude the affected items. Unrelated shareable items keep being served.

If the active release has no reverse links the revocation fails closed: nothing is rebuilt or backfilled, the workspace is held and retrieval is disabled (`503 retrieval_unavailable`). The runtime role may enter that hold and cannot lift it. Nothing is reconstructed from Git.

Remediation is a reviewed removal PR for the item, or an authorised source that passes a new check, then `kfactory publication resume`. A rollback to a release that cites a revoked source is refused (`revalidation-source-revoked`, or `source-revoked` once the old release is linked), and a promotion validated before the revocation fails the generation check.

## Drift

When a recorded change supersedes a version that an approved item of the active release cites, the drift scan writes a `drift` candidate through the shared KF-27 machinery, with the old and new versions and digests in `learning_candidate_drift`. A deletion, a rename's old path and a permission change are high severity. It is eligible at once because a digest change is deterministic. By default it only waits for an operator, because changes never rewrite knowledge. Set `learning.drift_creates_gap: true` to send eligible drift candidates through the same candidate-to-gap outbox, where the normal evidence, validation and human review apply. First sight of an object, and a version whose content digest did not change, are not drift. Drift scanning needs `learning.discovery_enabled`.

## Retention and deletion

`kfactory retain` and the daily retention workflow empty snapshot bodies past `retention_days` and keep the row with its digests as a receipt. A revocation purge is final: a purged body is never restored, not even by refetching the same version. Deleting a provider object at the provider and syncing purges its bodies the same way for Notion and Slack. Receipts hold digests, not content. A digest is not anonymous.

## Limits

- Deletion detection is not complete. GitHub tracked scans see removals and renames. Notion sees archived pages, and a tracked Notion scan tombstones a child page that left its root. A pinned Notion source sees only its configured pages being archived. Slack sees tombstones. A provider-wide deletion that the API never exposes is not detected.
- Notion has no history API, so a version that moved between discovery and fetch is skipped and rediscovered on the next scan.
- A Notion page body is the rendered block tree of that page (paragraphs, headings, lists, to-dos, toggles, quotes, callouts, code, equations, tables, columns, synced blocks and the other text-bearing block types). Child pages are separate snapshots. Files, images, video, audio and PDFs contribute their caption only; the bytes and signed file URLs are not stored. Bookmark, embed and link-preview URLs are kept as text and are still sanitised.
- Slack replies are read for thread parents the history scan returns. A new reply on a parent older than the overlap window is not seen until that parent is read again. `ListsAll` stays false. Message text is stored; files are not downloaded.
- A re-grant of an object-level revocation needs new content, and an item of a release that cited a revoked object stays withdrawn in that release.
- Rollback to a release that cites a revoked source is refused rather than served with items removed.
- Drift candidates expire with the learning window if no one acts.
- The runtime role writes the access state, so a compromised worker can allow a source. The operator role boundary protects only hold, quarantine and control events.

KF-33 records a `source-withdrawn` lifecycle event for each item a revocation takes out of service, and an operator can withdraw a single item with `kfactory knowledge withdraw`. See [Knowledge lifecycle](knowledge-lifecycle.md).
