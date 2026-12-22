# Glossary

Terms as these documents use them. The [architecture guide](architecture.md)
explains how they fit together.

| Term | Meaning |
|---|---|
| Workspace | The isolation boundary: one knowledge source, one published release, one set of gaps and operational rows. PostgreSQL row-level security confines the runtime role to one workspace. |
| Knowledge repository | The Git repository (or, in local mode, the folder) that holds approved knowledge. Git is the source of truth; the database is a rebuildable index. |
| Local mode | `workspace.knowledge_dir`: publish a folder on disk with no GitHub App, no pull requests and no worker ([getting started](getting-started.md)). |
| OKF bundle | The knowledge format: an `index.md` with `okf_version: "0.3"` and an `x-akf-uri-prefix`, plus one Markdown page per item with front matter. |
| Concept | A knowledge page (a reference, a note, a runbook) with a `kb://` URI. |
| Skill | An Agent Skill (`SKILL.md` and its folder). Indexed as untrusted bytes; its scripts are never run, and it is never auto-merged. |
| Data-access contract | A page with a `data_access` block that describes a read-only query an agent may run ([data access](runbooks/data-access.md)). |
| Source | A pinned or tracked external system (GitHub, Notion, Slack, SharePoint) read as evidence. An operator classifies its paths (`contract`, `policy`, ...) and decides whether it is workspace-shareable. |
| Evidence, grounding | A claim is grounded when it cites a pinned source classified `contract` or `policy`. The first release is rejected with `claim-evidence` if it holds ungrounded stable content; later, an ungrounded change is withheld. |
| Withheld | A merged file that a release leaves out because its change has no valid evidence. The last approved text keeps being served and an operator is alerted ([ADR 0030](adr/0030-stored-evidence-and-withheld-changes.md)). |
| Golden cases | `curation.cases`: questions the published knowledge must answer. The release gate scores the candidate against them and refuses a critical failure or a regression. |
| Release gate | The checks a tree passes before it can be published: bundle validity, evidence, lifecycle, golden cases, and optionally execution replay ([publication](runbooks/publication.md)). |
| Candidate | A tree the release gate is evaluating, staged in a private index no agent can read. |
| Release, published pointer | The release agents read. Only a validated candidate can become it, and only in a transaction that reads the hold and the generation. |
| Generation | A counter on the workspace that every promotion and control action advances, so a stale writer cannot move the pointer. |
| Hold | A state in which nothing is promoted. A new workspace starts held; an operator lifts it with `kfactory publication resume`. |
| Rollback, quarantine | Operator-only publication control on the local CLI: serve an earlier release, or deny a commit and its content ([rollback](runbooks/rollback.md)). |
| Operator | A person on the local CLI with the `akf_operator` database role. Never a bearer token. |
| Gap | An agent's report that knowledge is missing or wrong. Stored, deduplicated and queued for investigation; it never changes knowledge by itself. |
| Investigation, attempt | One run of `InvestigateGapWorkflow` for a gap: gather evidence, propose a change, wait for review. Attempts are rows in PostgreSQL; Temporal runs them. |
| Curator | The bounded component that turns evidence into a proposed edit and opens a pull request. It can never merge a skill or, by default, anything. |
| Proposal | The curator's change, mapped to its pull request and base revision. An open pull request is never published knowledge. |
| Batch job | A periodic worker task (curation drain, retention, source sync, discovery, re-embed) run from the lease-fenced `scheduled_jobs` table (`kfactory jobs list`). |
| Experience | Agent run events imported for learning discovery. Observations, never evidence. |
| Learning candidate | A repeated failure pattern found in experience. When it crosses its threshold it becomes a gap; it cannot publish anything. |
| Feedback | An agent's or person's observation about a published item. Never evidence. |
| Execution replay | An optional gate that replays recorded agent tasks against the baseline and the candidate ([execution replay](runbooks/execution-replay.md)). |
