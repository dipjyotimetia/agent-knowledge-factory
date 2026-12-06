# Structured data-access contracts

KF-32 gives a data-access page a validated, versioned shape. A contract says how an agent obtains current data from a system of record: which logical tool, which read-only operation, which permission policy and which parameters. It never stores rows, never carries a credential or a URL, and never grants access. The security properties are in [security](../security.md#data-access-contracts-kf-32). The package is [`internal/knowledge/dataaccess`](../../internal/knowledge/dataaccess/doc.go) and the JSON schema is [`schemas/data-access.schema.json`](../../schemas/data-access.schema.json).

## Format and the OKF mapping

A contract is an ordinary OKF v0.3 concept of type `DataAccess`. Its metadata is one extension key, `data_access`, in the frontmatter. The `okf` package keeps unknown keys as `Concept.Extensions`, so the bundle stays conformant and no companion file is needed. Everything that already means something in OKF keeps its meaning:

| Where | Field | Meaning |
|---|---|---|
| OKF frontmatter | `type: DataAccess` | The concept type. `data-access` is accepted as the index accepts it. |
| OKF frontmatter | `title`, `description`, `tags` | Human text. Not normative. |
| OKF frontmatter | `status` | `stable` is served. `draft` and `deprecated` are not. This is the contract's `status`. |
| OKF frontmatter | `sources` | The page's own provenance entries. Each needs an `id` and a `resource`. |
| OKF frontmatter | `generated`, `verified` | Trust events. A contract is `unverified` until a human verifies it. |
| `data_access` | `sources` | Ids of the page's own `sources` entries that ground the contract. |

```yaml
---
type: DataAccess
title: Read movement lifecycle events
status: stable
sources:
  - id: contract-src
    resource: https://github.com/acme/contracts/blob/<40-hex-sha>/contracts/avro/movement-lifecycle-event.avsc
data_access:
  schema_version: 1
  id: movement-lifecycle-events          # stable slug, unique in the bundle
  domain: payments
  owner: payments-platform               # a team, never a person
  provider: kafka                        # http grpc postgres bigquery kafka pubsub temporal observability other
  source_ref: {connection_id: banking-contracts, resource_id: movement.lifecycle.v2}
  access:
    tool: kafka.consume                  # registered logical tool. Advisory.
    mode: read-only                      # the only mode
    auth_ref: payments-read-policy       # a logical policy name, never a credential
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}   # nothing is cached
  validation: {contract_ref: movement-lifecycle-avro, revision: fixture-revision, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [contract-src]
  last_reviewed: 2026-11-24
  review_due: 2027-02-24
---
```

`source_ref.connection_id` is a registered source id (`sources[].id` in the config) or its stable connection UUID. `resource_id` is a logical resource of that source: a topic, a service, a dataset. Neither is a URL or a credential. Optional fields are `access.operation`, `freshness.max_age_seconds`, `validation.contract_digest`, `limitations[]` and `examples[]`. An example parameter is a placeholder such as `<event-id>`. A real value is refused.

The fixture page `examples/banking/fixture-knowledge/events/movement-query.md` is the migrated banking contract. Its body is unchanged, so the `movement-query` evaluation case still finds "Do not copy rows".

## Providers

Each provider has a registered read-only tool, a permission vocabulary, a resource format and an operation rule. An unknown provider, tool or permission is refused. `draft` pages are checked too but their non-content findings are warnings, so work in progress can be committed.

| Provider | Tool | Permissions | `resource_id` is | `operation` |
|---|---|---|---|---|
| `kafka` | `kafka.consume` | `topic-read` | the topic | optional. The `schema-match` check is required. |
| `pubsub` | `pubsub.pull` | `subscription-read` | the subscription | optional. The `schema-match` check is required. |
| `http` | `http.get` | `http-read` | a logical API id | required: `GET /path/{id}` or `HEAD /path` |
| `grpc` | `grpc.call` | `grpc-read` | a logical service id | required: `pkg.Service/Method` |
| `postgres` | `postgres.read` | `table-read`, `view-read` | a logical database id | required: a logical view or table, `schema.name` |
| `bigquery` | `bigquery.read` | `table-read`, `view-read` | a logical dataset id | required: a logical view or table |
| `temporal` | `temporal.query` | `workflow-query` | a workflow type or task queue id | required: the query name |
| `observability` | `observability.query` | `signal-read` | a logical signal source id | required: the logical signal or query id |
| `other` | operator registered | the tool's own list | a logical resource id | required |

The shipped examples are Kafka (`schemas/examples/data-access-kafka.json`), gRPC (`data-access-grpc.json`) and Temporal (`data-access-temporal.json`), all with synthetic contract references. PubSub and BigQuery have provider metadata and tests of the vocabulary above. There is no live connector for either, and none is planned here: the contract describes access, and executing it is the agent runtime's job.

To add a provider, add a `providerSpec` in `providers.go` (tool, permissions, resource and operation formats), the matching `if/then` in the schema, an example and a row above. Existing providers cannot be widened by configuration. For anything else, register a read-only tool for `other`:

```yaml
data_access:
  review_grace: 2160h          # default 90 days: how long after review_due a contract is still served, with a warning
  tools:
    - name: bank.lookup        # provider.verb, lowercase
      permissions: [lookup-read]   # must end in -read or -query
```

A tool whose name or permission contains a write word (`write`, `delete`, `update`, `produce`, `publish`, `admin`, `all` and the like), or that does not end in `-read` or `-query`, fails config load. Changing this section changes the policy digest, so earlier release receipts do not carry over.

## What the validator checks

`dataaccess.Validator{}.Validate(contract, registry, policy)` is pure metadata. It checks required fields, the closed enums, `mode: read-only`, the provider's tool, permission, resource and operation formats, the bounded parameter schema, the freshness strategy, the review dates and, when it has a registry, the source decision. It returns findings with a stable `code` and a field `path`. A finding never contains a value from the document.

Parameter schema subset: the root is an object with `additionalProperties: false`. Parameter types are `string`, `integer`, `number`, `boolean` and a bounded scalar `array` (`maxItems` is required). Allowed keywords are `type`, `description`, `enum` (short identifiers), `minimum`, `maximum`, `minLength`, `maxLength` (at most 1024), `format` (`date`, `date-time`, `uuid`), `items`, `minItems`, `maxItems`, `properties`, `required` and `additionalProperties`. There is no `$ref`, `default`, `const`, `pattern` or combinator. Depth is at most 4, there are at most 200 nodes and 24 properties per object, and a parameter cannot be named for a query, statement, command, URL, host, credential or rows.

Every string in a contract is scanned. It must not hold a credential, a URL (a URL with credentials is `credential-in-contract`), a template or shell fragment, SQL, a JSON row, an email address, a long number or an IBAN.

Codes: `schema-version`, `missing-field`, `unknown-field`, `invalid-type`, `size-limit`, `invalid-id`, `invalid-domain`, `invalid-owner`, `unknown-provider`, `source-ref-invalid`, `wildcard-access`, `invalid-tool`, `tool-provider-mismatch`, `destructive-access`, `unknown-permission`, `write-mode`, `credential-in-contract`, `invalid-auth-ref`, `missing-operation`, `invalid-operation`, `invalid-freshness`, `invalid-validation`, `invalid-check`, `missing-schema-check`, `invalid-scope`, `invalid-classification`, `classification-not-publishable`, `invalid-source-id`, `source-not-in-page`, `invalid-date`, `review-order`, `review-future`, `review-expired`, `invalid-limitation`, `invalid-example`, `customer-literal`, `url-not-allowed`, `executable-template`, `sql-statement`, `raw-rows`, `free-form-parameter`, `schema-keyword`, `schema-type`, `schema-additional-properties`, `schema-properties`, `schema-property-name`, `schema-required`, `schema-bound`, `schema-enum`, `schema-format`, `schema-depth`, `schema-size`, `schema-description`, `duplicate-id`, `wrong-type`, `source-unregistered`, `source-not-shareable`, `source-mismatch`. Warnings: `review-overdue`, `registry-unchecked`, `legacy-unstructured`.

## Where it runs

| Place | What is checked | Registry |
|---|---|---|
| `kfactory validate <tree>` | the full structural check, with codes and paths. Exit status 1 on an error. | no. It prints `registry-unchecked`. |
| Proposal gate (`curator.GroundEdits`, every proposal path) | structure, content and the review state of the resulting file, whole-bundle id uniqueness, and that each new normative value is inside a verified authoritative quote | no |
| `Steps.vetProposal` (before the pull request, and on every head update) | the proposed tree | yes when source enforcement is on |
| Publication evaluation (`publication.Service`) | the candidate tree, before the retrieval evaluation | yes, with `EnforceSources` (production wiring) |
| Index staging | structure and content. A contract that fails is not indexed. | no |
| Read (`knowledge.search`, `knowledge.get`) | scope, classification, review window and the source decision, in the read statement | via `knowledge_source_links` |

A fixture that has no source registry (`EnforceSources` off) still gets every check except the registry decision.

## Retrieval

`knowledge.search` takes `type: data-access` (HTTP: `type=data-access`) and returns only contracts and legacy data-access pages. Contracts are found by `id`, domain, owner, provider, `connection_id`, `resource_id`, tool, operation, `contract_ref`, permission and parameter names, as well as by title and description. `knowledge.get` returns the Markdown `body`, the active `revision`, `sources` (the provenance) and a separate typed `data_access` field with the validated contract, its status, `review_overdue` and a `notice`. The field is rebuilt from the validated contract and cannot hold anything the validator refused.

A contract after `review_due` is still served for the grace period with the warning `contract-review-overdue`. After the grace period it is not served and a tree that holds it is not publishable. A contract that is not `workspace` scoped and `workspace-shareable`, or has no review expiry, is not served. Revoking or denying the source its `source_ref` names (or any source it cites) withdraws it at the next read.

Reading a contract calls nothing: no tool, no network, no query. A caller that wants the data uses its own runtime and its own permission.

## Legacy pages

A DataAccess page without a `data_access` block is a legacy advisory page. It is indexed and searchable as before, carries the warning `legacy-unstructured` and has no `data_access` field. Nothing promotes it. To migrate one, open a reviewed pull request that adds the block (copy `schemas/examples/data-access-kafka.json` as a start, and cite the descriptor in `sources`). Once a page has a block it cannot lose it, and a new DataAccess page without one is refused, in a proposal and at publication.

## The curator

A data-access gap (`bad-data-access`) is handled by the deterministic synthesizer, which is reached when `curation.rules` is configured. It no longer writes a fixed `events/data-access.md` with a generic sentence. It looks for a `data_access:` block in authoritative evidence: a descriptor an owner publishes in a pinned, registered source. It writes a page only for a descriptor the gap names (by `id`, `resource_id`, `contract_ref` or `operation`), copies what the descriptor says and assigns only what the server decides: `schema_version`, `scope`, `classification`, `sources`, `last_reviewed` and `review_due` (90 days). A descriptor that sets those itself is ignored. The pages go to `data-access/<domain>/<id>.md`. An existing contract with the same `id` is updated in place, in its own file, and only its `sources` and `data_access` blocks change.

It abstains, with the reason in `reason_detail`, when evidence is missing: `no-descriptor`, `no-matching-descriptor`, `descriptor-incomplete` (no tool, auth reference, parameter schema, operation or required check), `descriptor-invalid` (write mode, unknown tool or permission, credential, unknown field), `conflicting-descriptors`, `source-unregistered`, `source-mismatch`, `source-unpinned`, `descriptor-too-large`, `path-collision`, `existing-layout`. It never invents a tool, a policy reference, a permission or a parameter. The model path is the same: a proposed page is accepted only when every normative value is inside a verified authoritative quote of a cited claim, whatever the model says.

## For KF-33 and KF-34

- `dataaccess.Contract`, `View`, `Report`, `Finding`, `Policy`, `Registry` and `Validator` are the typed surface. `dataaccess.FromConcept(okf.Concept)` and `CheckBundle(bundle, registry, policy)` read and validate a bundle. `CheckConcept` does one concept.
- `index.Hit.DataAccess` and `index.Item.DataAccess` (`*dataaccess.View`) are the retrieval surface. The raw form is `knowledge_items.metadata->'data_access'`, with `data_access_expires_at` beside it.
- `sources.Store.DataAccessRegistry` and `sources.DataAccessRegistryTx` build the registry snapshot. `sources.ContractLocation(resource)` is the link location (`contract://<resource_id>`) of a contract's `source_ref` in `knowledge_source_links`.
- `curator.DataAccessGate` carries the registry and policy into `GroundEnv`, `BuildEnv` and `Request`.
- Contracts add no table or column. They are stored in `knowledge_items.metadata`.

## Limits

- `kfactory validate` does not consult the registry. Source checks run at the proposal gate and at publication.
- The registry decision is the source-level KF-31 decision. A contract is "approved" when its sources are shareable now and a human merged it. Classification by path (`contract` or `policy`) is checked for machine proposals by the evidence gate, not for a human pull request.
- A contract describes one operation. Parameter schemas are a subset. Pagination, streaming and result shape are described by `validation.checks` names only.
- A page holds exactly one contract.
- The synthesizer runs only when no configured extractor already proposed an edit for the gap, and only when at least one extractor is configured (`curation.rules` or `curation.extractors`), as before KF-32.
- Evidence read back for an attempt now carries its `source_id` (`internal/investigation/evidence.go`): the synthesizer needs it to tie a descriptor to a registered source.
- The prompt of the model curator does not teach the contract format. A model proposal that does not fit is refused with the violation code.
- Updating an existing page keeps each source entry's `id`, `resource` and `title` only.

KF-33: a data-access page is critical guidance. Its review date is also the review date the scheduler reads, and the page may carry the `x-akf-*` lifecycle fields. See [Knowledge lifecycle](knowledge-lifecycle.md).

KF-34: a contract is also returned by `knowledge.context` as a section item with its typed `data_access` field and `limitations`, under the same read-time checks and the same "describes access, grants none" notice. The limitations are priced into the context budget with the item, so a contract is never returned without them. See [Retrieval](retrieval.md).
