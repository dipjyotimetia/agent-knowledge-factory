# Security policy

## Reporting a vulnerability

Report a vulnerability privately through a GitHub security advisory for this repository: <https://github.com/dipjyotimetia/agent-knowledge-factory/security/advisories/new>. Do not open a public issue, pull request or discussion for it.

Include:

- The affected version (release tag or commit) and component (`factoryd`, `factory-worker`, `kfactory`, the Helm chart, the SDK).
- What an attacker can do and what they need first (a bearer token, a role, network position, a crafted knowledge or source document).
- Steps or a minimal test that reproduce it, and the configuration involved. Remove secrets, tokens and customer data from logs and configuration before you send them.
- Any fix or mitigation you have in mind.

The report stays private until a fix is released or the maintainers and the reporter agree to disclose it.

## Supported versions

Only the latest release receives security fixes. Upgrade to it ([upgrade runbook](docs/runbooks/upgrade.md)) before reporting a problem in an older release, or say that you could not.

## Scope

The trust boundaries, the gates that must hold and the handling of untrusted content and credentials are described in [docs/security.md](docs/security.md). A way around one of those gates (workspace isolation, row-level security, evidence and approval gates, publication control, secret redaction, script execution) is a vulnerability. Settings that `AKF_DEV` relaxes are for a local machine and are out of scope when `AKF_DEV` is on.
