# Changelog

All notable changes to this project are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and releases use [semantic versioning](https://semver.org/). The [upgrade runbook](docs/runbooks/upgrade.md) says how to move between releases.

## [Unreleased]

### Fixed

- Investigation recovery: parked and stuck investigations recover more reliably.
- Publication queue: fixes to how release operations are claimed, retried and completed.
- Source connectors: fixes to the read-only connectors.
- API, MCP and SDK parity: the HTTP API, both MCP transports and `sdk/go/akf` agree on results and errors.
- Helm chart: a default install no longer crashloops. Values with no safe default (`workspaceId`, `knowledge.owner`, `knowledge.repo`, `env.extraSecret`) fail the render with a message. The migration job gets `env.extraSecret`. The ConfigMap is an ordinary release resource, so pods roll on a config change and `helm rollback` restores it.
- Compose: a cold start converges without a GitHub App.

### Added

- Helm chart: `knowledge.*`, `temporal.*` (also on factoryd, for reviewer actions), `extraVolumes`, `extraVolumeMounts`, `imagePullSecrets`, `serviceAccount`, `podAnnotations`, `podLabels`, `ingress`, `factoryd.probeScheme`, `factoryd.preStopSleepSeconds`, `logLevel`, `image.digest`, and `NOTES.txt`.
- `AKF_LOG_LEVEL` for factoryd and factory-worker. The worker and `kfactory` warn when `AKF_DEV` is on.
- Release workflow: a GitHub Release with signed binaries, checksums and an SBOM; a linux/amd64 and linux/arm64 image; the chart as an OCI artifact.
- Install, upgrade and contribution guides, and a security policy.

### Changed

- Helm chart: `worker.temporalAddress` and `worker.temporalNamespace` moved to `temporal.address` and `temporal.namespace`. The image defaults to `ghcr.io/dipjyotimetia/agent-knowledge-factory` with the chart `appVersion` as tag. The worker's default memory limit is 2Gi. factoryd's grace period is 60s.
- The migration baseline (`001` to `008`) is frozen from `v0.1.0`.
