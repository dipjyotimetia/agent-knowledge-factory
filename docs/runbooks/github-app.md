# GitHub App setup

The factory does not ship a private key. Create the app in the GitHub organization that owns the knowledge repository, then put the secrets in the process environment. The one-time steps before production are listed in the [operations guide](../operations-guide.md#manual-steps-before-production).

## Knowledge repository app (write, no merge)

Install the app on the knowledge repository only.

- Permissions: Contents (read and write), Pull requests (read and write), Metadata (read).
- Do not grant Administration.
- Do not add the app to `CODEOWNERS`.
- A repository ruleset on the default branch, enforcement Active: require a pull request, block force pushes, and restrict deletion. The App must not be able to bypass the ruleset (`current_user_can_bypass` is `never`). Classic branch protection is not enough: the worker reads the ruleset API and refuses to start without it unless `AKF_DEV=1` and `AKF_REQUIRE_BRANCH_RULESET=0`.
- Non-skill auto-merge stays off unless the workspace sets `publication.auto_merge_non_skill: true`. That flag does not grant a bypass. Before turning it on, follow the manual settings in [ADR 0009](../adr/0009-non-skill-auto-merge.md): allow auto-merge on the repository, required approvals 0, code-owner review on, at least one required status check, and a `CODEOWNERS` file that covers `/skills/` and `**/scripts/**` and does not cover ordinary pages. A merge queue is recommended and optional. `AKF_AUTO_MERGE_KILL=1` stops the feature without a config change. Skills and anything with a script still need a person.

Environment:

- `GITHUB_APP_ID`
- `GITHUB_APP_INSTALLATION_ID`
- `GITHUB_APP_PRIVATE_KEY` (PEM contents). This is the default of `publication.github.private_key_ref`. To mount the key as a file instead, set `publication.github.private_key_ref: file:/run/secrets/github-app.pem` (an absolute path; see [secret references](../security.md#secret-references)). With `GITHUB_APP_ID` set, a key that does not resolve stops factoryd and the worker at start.

The worker mints an installation token from these three values, scoped to `workspace.knowledge_repo` with exactly Contents write, Pull requests write and Metadata read. A 422 from GitHub means the App is missing one of those permissions or is not installed on that repository. It does not read a pre-issued bearer token unless `GITHUB_APP_ID` is unset and `GITHUB_APP_TOKEN` is set for a local fake. The publisher allows GET under the knowledge repository, POST for a Git tree, a commit, a pull request, a `refs/heads/curator/<uuid>` ref, or the two fixed non-skill auto-merge GraphQL mutations. It refuses every PUT, PATCH, DELETE, every REST merge path, and every other GraphQL document. There is no unpinned contents-API path. A pull request requires the expected base SHA. With auto-merge off, a person merges in the GitHub UI. With it on, only a non-skill pull request that has passed every gate is handed to GitHub auto-merge, and publish still indexes the tree at the verified merge commit.

GitHub signs the raw body of `POST /v1/github/webhook` with `GITHUB_WEBHOOK_SECRET`. The handler checks the repository, installation, default branch and, for PR events, the persisted PR number. A supported event returns HTTP 202 with a durable operation ID. Repeated deliveries return the same ID. The worker independently resolves the forge state before validating the tree. Configure the actual default branch using `workspace.default_branch` or `AKF_DEFAULT_BRANCH`. Follow the [publication runbook](publication.md) for bootstrap and recovery.

The knowledge repository is `workspace.knowledge_owner` / `workspace.knowledge_repo`. `GITHUB_KNOWLEDGE_OWNER` and `GITHUB_KNOWLEDGE_REPO` override those fields when the process loads config. The publisher does not read a second copy of the repository name.

A live GitHub App run is opt-in. Set the repository variable `RUN_GITHUB_SANDBOX` to `true` and the secrets `SANDBOX_GITHUB_APP_ID`, `SANDBOX_GITHUB_APP_INSTALLATION_ID`, `SANDBOX_GITHUB_APP_PRIVATE_KEY`, and `SANDBOX_ADMIN_TOKEN`, plus the variables `SANDBOX_OWNER`, `SANDBOX_REPO` and `SANDBOX_BRANCH`. GitHub reserves secret names that start with `GITHUB_`, so `.github/workflows/sandbox.yml` maps the `SANDBOX_GITHUB_APP_*` secrets to the `GITHUB_APP_*` variables the factory reads. The scheduled job opens a pinned pull request in that sandbox repository and runs the read-only connector checks. The knowledge repository also needs human CODEOWNERS and branch protection that the app cannot bypass.

## Banking source app or token (read only)

The banking `distributed-systems` repository is never written.

- Fine-grained PAT or GitHub App with Contents: read, on that repository only.
- `GITHUB_READONLY_TOKEN`
- Config reference: `env:GITHUB_READONLY_TOKEN`

Public reads of the pinned SHA work without a token. A token is only needed for a private repository or for a higher rate limit. Tests use recorded HTTP fixtures and do not call GitHub.

## Webhook

- Payload URL: `https://<factory>/v1/github/webhook`
- Secret: `GITHUB_WEBHOOK_SECRET`
- Events: Pull requests, Pushes.
- The endpoint rejects unsigned deliveries unless a test explicitly enables insecure mode. Compose does not enable that mode.
