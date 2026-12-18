## What and why

<!-- What this changes and the problem it solves. Link the issue if there is one. -->

## How it was tested

<!-- Commands you ran (scripts/check.sh, make check, package tests, make helm-check) and their result. A skipped test is a gap, not a pass. -->

## Checklist

- [ ] `scripts/check.sh` passes, and the changed behavior was exercised as a user would use it.
- [ ] No gate is weakened (evidence, approval, workspace isolation, secret redaction, publication control). See AGENTS.md.
- [ ] No secrets, customer data or production payloads; configuration stores `env:NAME` references.
- [ ] Docs updated (runbook, operations guide, docs/README.md and docs/codebase-map.md for new files), and CHANGELOG.md "Unreleased" for operator-visible changes.
- [ ] `.github/deadcode.allow` updated if an exported function is reachable only from tests.
- [ ] A schema change is a new, additive migration file.
