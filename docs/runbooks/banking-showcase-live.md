# Banking showcase: optional live model and GitHub sandbox (the banking showcase)

This guide is separate from the default showcase on purpose. The default, `make demo-v2`, uses no credential and no network ([runbook](banking-showcase.md)). Everything below is opt-in, is not required by any gate, and **is not run by the release checklist**. No result in this repository describes a real model, a real GitHub App or a real merge. Any number you produce this way is a live result for that model on that day and must never be mixed with a deterministic report.

## Rules that do not change

- The curator opens a pull request. This showcase leaves `publication.auto_merge_non_skill` off, so a person merges in GitHub. There is no merge token and no branch-protection bypass. Non-skill auto-merge, when an operator turns it on elsewhere, is [ADR 0009](../adr/0009-non-skill-auto-merge.md). Skills still need a person.
- Use an **isolated knowledge repository** created for the trial, never `dipjyotimetia/distributed-systems` and never a repository with real content. The showcase fixtures describe a synthetic banking domain. Do not put customer data, production payloads or credentials in it.
- Credentials are references. Configure `env:GITHUB_APP_PRIVATE_KEY` and similar. A literal secret fails config load.
- The default `make demo-v2` refuses to start when any of these credentials is in its environment. Run the live trial from a separate shell and a separate database, never in the same environment as the deterministic run.

## Optional A: a live model for the curator or the replay runner

1. Set `curation.model.enabled: true` and `allow_data_transfer: true` in a copy of `examples/banking/config.yaml`, name the model, and export `AKF_MODEL_API_KEY` from your secret store. Review the data policy in the [agentic curator runbook](agentic-curator.md) first: prompts carry gap text and evidence quotes.
2. A model-judged replay is a different report (`mode: live`). It needs `--live`, repetitions of 2 to 10 and an explicit `--pass-threshold`; see [Execution replay](execution-replay.md#runners).
3. Run it against a **copy** of the database (`createdb akf_live_trial`), never the one the deterministic showcase uses.

## Optional B: a GitHub sandbox

1. Create a throwaway private repository and a GitHub App installed on that repository only, with the minimum permissions in the [GitHub App runbook](github-app.md). Protect the default branch so that only a person can merge.
2. Point `workspace.knowledge_owner` and `knowledge_repo` at the sandbox, load `examples/banking/showcase/` knowledge into it by a human commit, and run the worker.
3. File a gap, let the curator open the pull request, review and merge it yourself in GitHub, and watch the signed webhook publish it. The workflow `.github/workflows/sandbox.yml` runs that trial only when the repository variable `RUN_GITHUB_SANDBOX` is `true`.
4. Tear down: delete the sandbox repository and uninstall the App. Revoke the model key.

## What to record

The commit, the model identifier, the seed policy (no shipped provider supports a seed, so the run is not reproducible), the repetitions and threshold, and the report. Say "live, not reproducible" in anything you publish. Do not report a live result next to the deterministic fixture result as if they measured the same thing.
