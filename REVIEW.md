# Review guide

For anyone reviewing a pull request here, person or agent. It says what
counts as a problem in this repository and how to report one. The rules a
change must follow are in [AGENTS.md](AGENTS.md); the threat model is in
[docs/security.md](docs/security.md).

## What failure means here

Failure in this repository means an agent acts on knowledge nobody approved,
or one workspace sees another's data. That is always **Important**. In
practice it is any change that:

- serves knowledge that is not in the active release, for example from an
  open pull request, a candidate or a pruned release;
- lets a page be published without a pinned `contract` or `policy` source
  behind each stable claim, or lets the curator propose an edit its evidence
  does not support;
- merges, or makes it possible to merge, a skill or a script, or anything
  while non-skill auto-merge is off (ADR 0009);
- moves the published pointer without reading the persisted hold and the
  expected generation, or reaches publication control from anything but the
  operator CLI;
- reads or writes across a workspace boundary, or bypasses row-level
  security;
- puts a secret, a credential value or a token in Git, a log, an error, a URL
  or workflow history;
- executes a script from a skill or a fetched document, or fetches outside
  `safehttp`;
- passes untrusted text (sources, knowledge, traces, model output) to a model
  or an agent without the hash-delimited untrusted block, or drops
  `untrusted_content` and `Notice` from one transport but not the others;
- adds a model call, HTTP request or SQL to workflow code, or changes a
  workflow's steps without `workflow.GetVersion`;
- edits a migration that is in a tagged release, or adds one that is not
  additive.

A weakened test or eval gate is the same finding as the change it lets
through.

## How to report

- Severity is **Important** (the list above, a wrong result, data loss, a
  crash), **Moderate** (a real bug with a narrow trigger, a missing test for
  new behavior, docs that now contradict the code) or **Nit**.
- A claim about behavior needs a file and a line as evidence, such as
  `internal/publication/control.go:33`. If you cannot point to the line,
  say it is a question, not a finding.
- Style and naming are a Nit. Report five Nits at most.
- Skip `go.sum`, generated files, recorded workflow histories under
  `testdata/histories`, recorded HTTP responses, and anything CI already
  checks (gofmt, golangci-lint, vet, deadcode, gosec, gitleaks, helm lint,
  documentation links).
- One round. After the author answers, check that each finding was fixed or
  answered; do not start a fresh review of the same diff.

## How much review a change needs

Branch rules require the code owner's review on every pull request. Within
that, scale the effort to the risk:

- Documentation and copy with green checks: read the diff once.
- Ordinary changes: one reviewer.
- Anything under `internal/publication`, `internal/curator`,
  `internal/mcpserver`, `internal/api`, `internal/auth`, `internal/secretref`,
  `internal/ingestion/safehttp`, `internal/retrieval`, `internal/workflows`, `migrations/`,
  `.github/`, `.claude/`, `scripts/check.sh` or `deployments/`: a fresh
  agent review against this file, and the owner's review.
