# GitHub App setup

The factory does not ship a private key. Create the app in the GitHub organization that owns the knowledge repository, then put the secrets in the process environment.

## Knowledge repository app (write, no merge)

Install the app on the knowledge repository only.

- Permissions: Contents (read and write), Pull requests (read and write), Metadata (read).
- Do not grant Administration.
- Do not add the app to `CODEOWNERS`.
- A repository ruleset on the default branch, enforcement Active: require a pull request, block force pushes, and restrict deletion. The App must not be able to bypass the ruleset (`current_user_can_bypass` is `never`). Classic branch protection is not enough: the worker reads the ruleset API and refuses to start without it unless `AKF_DEV=1` and `AKF_REQUIRE_BRANCH_RULESET=0`.
- Leave "Allow auto-merge" off for the app's pull requests if the repository enables auto-merge globally, and do not grant the app a workflow that merges.

Environment:

- `GITHUB_APP_ID`
- `GITHUB_APP_INSTALLATION_ID`
- `GITHUB_APP_PRIVATE_KEY` (PEM contents; the config file stores `env:GITHUB_APP_PRIVATE_KEY`)

The worker mints an installation token from these three values, scoped to `workspace.knowledge_repo` with exactly Contents write, Pull requests write and Metadata read. A 422 from GitHub means the App is missing one of those permissions or is not installed on that repository. It does not read a pre-issued bearer token unless `GITHUB_APP_ID` is unset and `GITHUB_APP_TOKEN` is set for a local fake. The publisher allows GET under the knowledge repository, POST only for a Git tree, a commit, a pull request, or a `refs/heads/curator/<uuid>` ref, and refuses every PUT, PATCH, DELETE and any path that merges. There is no unpinned contents-API path. A pull request requires the expected base SHA. Merge happens in the GitHub UI, and publish indexes the tree at the verified merge commit.

GitHub signs the raw body of `POST /v1/github/webhook` with `GITHUB_WEBHOOK_SECRET`. The handler checks the repository, installation, default branch and, for PR events, the persisted PR number. A supported event returns HTTP 202 with a durable operation ID. Repeated deliveries return the same ID. The worker independently resolves the forge state before validating the tree. Configure the actual default branch using `workspace.default_branch` or `AKF_DEFAULT_BRANCH`. Follow the [publication runbook](publication.md) for bootstrap and recovery.

The knowledge repository is `workspace.knowledge_owner` / `workspace.knowledge_repo`. `GITHUB_KNOWLEDGE_OWNER` and `GITHUB_KNOWLEDGE_REPO` override those fields when the process loads config. The publisher does not read a second copy of the repository name.

A live GitHub App run is opt-in. Set the repository variable `RUN_GITHUB_SANDBOX` to `true` and the secrets `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, `GITHUB_APP_PRIVATE_KEY`, and `GITHUB_WEBHOOK_SECRET`. CI only checks that those values are present. It does not call GitHub with them.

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
