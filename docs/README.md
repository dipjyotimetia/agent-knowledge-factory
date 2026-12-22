# Documentation

New here? [Onboarding](onboarding.md) takes you from nothing to a working setup and then on by role. [Getting started](getting-started.md) publishes your own folder of Markdown with no GitHub App, and the [glossary](glossary.md) explains the terms.

Start with the [architecture guide](architecture.md) and [security](security.md).
The [codebase map](codebase-map.md) gives one line per package.
Operators: start with the [operator runbook](runbooks/README.md) (entry point to install, day-2, incidents, backup and release).

The same pages are published as a typeset reading site on GitHub Pages: <https://dipjyotimetia.github.io/agent-knowledge-factory/>. It is rendered from this directory by [`site/`](../site/README.md) on every change to `main`; Git stays the source.

## Reference

- [Architecture](architecture.md): the knowledge lifecycle, publication gates and the interactive diagram.
- [Security](security.md): trust boundaries, untrusted content, secrets and the gates that must not be weakened.
- [Operator runbook](runbooks/README.md): entry point for install, day-2 ops, incident playbooks, backup, release and routine checks.
- [Operations guide](operations-guide.md): environment variables, workspace configuration, CLI commands, HTTP endpoints and CI jobs.
- [CLI reference](cli-reference.md): every `kfactory` command and flag, generated from the binary.
- [Evaluation](evaluation.md): what the tests, benchmarks and the showcase measure.
- [Release checklist](release-checklist.md): the gates a release tag must pass.
- [Changelog](../CHANGELOG.md), [contributing](../CONTRIBUTING.md) and the [security policy](../SECURITY.md) for reporting a vulnerability.
- [OpenAPI 3.1 spec](../schemas/openapi.yaml) for every `/v1` route.
- [Architecture decision records](adr/README.md).

## Runbooks

[Operator runbook](runbooks/README.md) is the index and incident entry point. Topic runbooks:

Setting up and running a workspace:

- [Install on Kubernetes](runbooks/install-kubernetes.md)
- [Run on a serverless container platform](runbooks/install-serverless.md)
- [Kubernetes operations](runbooks/kubernetes-operations.md)
- [Temporal](runbooks/temporal.md)
- [Upgrade](runbooks/upgrade.md)
- [Local development](runbooks/local-development.md)
- [One process per workspace](runbooks/one-workspace.md)
- [GitHub App setup](runbooks/github-app.md)
- [Control API identity](runbooks/control-api-identity.md)
- [Remote MCP and the agent SDK](runbooks/remote-mcp.md)
- [Source connectors, drift and revocation](runbooks/sources.md)
- [Bulk import of existing content](runbooks/bulk-import.md)

Knowledge and retrieval:

- [Retrieval and context assembly](runbooks/retrieval.md)
- [Knowledge lifecycle, authority and conflict resolution](runbooks/knowledge-lifecycle.md)
- [Structured data-access contracts](runbooks/data-access.md)

Curation and learning:

- [Bounded agentic curator](runbooks/agentic-curator.md)
- [Investigation recovery](runbooks/investigation-recovery.md)
- [Experience ingestion](runbooks/experience-ingestion.md)
- [Proactive gap discovery](runbooks/gap-discovery.md)
- [Successful procedure mining](runbooks/procedure-mining.md)
- [Import and link a trace](runbooks/traces.md)
- [Agent execution replay](runbooks/execution-replay.md)
- [Learning effectiveness metrics](runbooks/learning-metrics.md)
- [Review SLA escalation](runbooks/review-sla.md)

Publication and recovery:

- [Publication and bootstrap](runbooks/publication.md)
- [Emergency rollback and recovery](runbooks/rollback.md)
- [Release notifications](runbooks/release-notifications.md)
- [Backup and restore](runbooks/backup-restore.md)

Data governance and operations:

- [Audit log: keys, verification and checkpoints](runbooks/audit.md)
- [Retention](runbooks/retention.md)
- [Erasure](runbooks/erasure.md)
- [SLOs and alerts](runbooks/slo.md)

Banking showcase:

- [Banking showcase](runbooks/banking-showcase.md)
- [Optional live model and GitHub sandbox](runbooks/banking-showcase-live.md)
- [Banking fixture README](../examples/banking/README.md)
