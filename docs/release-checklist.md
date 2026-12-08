# Release checklist

Status: pending the first tagged release.

This is the release gate. It is a checklist for a person to complete before a `v*` tag is pushed. Nothing here is signed off: a box is ticked by the release owner after looking at the evidence named beside it. It claims what the code and tests show, and nothing about environments nobody ran. Copy the unticked list into the release pull request or issue and tick it there; do not tick this file.

Record where the evidence was produced (machine, PostgreSQL and Temporal versions) next to the results. A developer machine is not a production environment.

## 1. Pull requests and tests

| Check | Evidence | Checked |
|---|---|---|
| Every change in the release was merged by a human | For each pull request since the previous tag (or since the first commit, for the first release), confirm in the forge that a person merged it. Do not include an open pull request | [ ] |
| Acceptance tests ran | A test name that starts `TestNNX` carries acceptance ID `NN-X`. Run the whole suite with the commands in section 4 and record the result next to it. A skipped test is a recorded gap, never a pass | [ ] |
| Pre-production steps are done | The [manual steps before production](operations-guide.md#manual-steps-before-production) are complete for the target installation | [ ] |

## 2. Invariants

Tick a box when the stated evidence has been looked at. Where the evidence is a test, run it. Where it is a search, run it.

| Invariant | Evidence | Checked |
|---|---|---|
| No alternative publication pointer writes | Only `internal/publication` writes `published_sha`, the active release and the generation in production. `internal/index` also writes `published_sha`, but only behind `index.NewFixture`, which only tests construct. Search: `grep -rn "published_sha" internal cmd --include='*.go'` and read every writer; `Test25...` and `Test31E...` cover promotion, rollback and revocation fences | [ ] |
| No candidate reads from public routes | `retrieval.Public` has no candidate or revision capability (`Test34...` capability tests, `Test38E` `E-03`, `E-04`). A public read that names a private SHA or candidate ID returns no content | [ ] |
| No trace path opens in the worker | `trace_ref` is an opaque ID resolved from the database; `Test24...` and `Test38E` `E-02` | [ ] |
| No global feedback consumption | Feedback is linked, never consumed (`Test29A`, `Test38B` `B-02`) | [ ] |
| No shared activity state | Activities hold no per-attempt mutable state and take fenced leases (`Test23...`; `Test38A` `A-06` restarts the worker) | [ ] |
| No unchecked source fetching | Fetches go through `safehttp` with host, path, byte and request budgets (`Test31...`; `Test38E` `E-08`, `E-17`) | [ ] |
| No bypass on rollback or revocation | `Test25...`, `Test31E...`, `Test38D` `D-11`, `D-12`, `Test38F` `F-07` to `F-11` | [ ] |
| No unbounded model or tool call loop | Budgets, bounded dispatcher, forbidden-tool abstain (`Test28...`; `Test38E` `E-09`) | [ ] |
| No scripts executed | Skills and fetched documents are bytes (`Test30...`, `Test32...`, `Test35...`; `Test38B` `B-04` adds no script) | [ ] |
| No live source writes | Connectors issue GET only (`Test31...`; `Test38D` `D-13` counts methods) | [ ] |
| No fabricated evaluation metrics | Every figure in a showcase report is read from stored rows or a replay receipt; a skipped or failed scenario fails the run (`Test38A`, `Test38G`) | [ ] |
| Fresh install | `internal/storage/postgres` migration tests apply every file in `migrations/` on an empty database, and the application role sees only its workspace | [ ] |

## 3. Other release conditions

| Condition | Evidence | Checked |
|---|---|---|
| PostgreSQL application-role RLS | Every showcase scenario runs as `akf_app` with forced row-level security. `Test38G` `ApplicationRoleCannotReadAnotherWorkspace` shows the role cannot bypass it | [ ] |
| Race detector | `make test` runs `go test -race -count=1 -p 1 ./...`; `make demo-v2` runs the showcase under `-race` | [ ] |
| Live Temporal restart | `Test23RestartDuringBankingReviewAndReplay`, `Test25LiveRollbackSurvivesWorkerRestartAndResume`, `Test38GLiveTemporalScenarios` against a live server | [ ] |
| Deterministic demo | `make demo-v2` twice gives the same stable digest (`Test38GRerunIsDeterministic` does it in one process) | [ ] |
| Documentation matches the code | [Banking showcase runbook](runbooks/banking-showcase.md), [architecture](architecture.md#banking-showcase-kf-38), [security](security.md#banking-showcase-kf-38), [evaluation](evaluation.md#kf-38-banking-showcase) and the [operations guide](operations-guide.md#banking-showcase-kf-38) were written from the implementation; `Test38HDocumentationNamesTheImplementedCommand` checks the command names | [ ] |
| Security review | A person reviews the diff of every pull request in the release for the invariants above. This checklist is not a security review | [ ] |
| Remaining opt-in integrations recorded | See section 5 | [ ] |
| Migrations are additive | Every new file in `migrations/` since the previous tag keeps the previous release working while the pre-upgrade job runs, and no file of a previous tag changed (`git diff <previous-tag> -- migrations/` shows only added files). From `v0.1.0` the baseline 001 to 008 is frozen ([migration rules](../migrations/CLAUDE.md)) | [ ] |
| Upgrade from the previous release | The [upgrade runbook](runbooks/upgrade.md) followed against an installation of the previous tag with data in it: the job migrates, both Deployments roll, `/readyz` is 200, `kfactory publication status` shows the same active release and `kfactory audit verify` succeeds. For the first release, the [install runbook](runbooks/install-kubernetes.md) followed instead | [ ] |
| Changelog | `CHANGELOG.md` has an entry for the tag that names configuration, chart value and schema changes | [ ] |

## 4. Commands to run and record

```bash
export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
make check                                   # golangci-lint v2 and the race-enabled suite
make build
gosec -quiet ./...
go test ./internal/demo -run '^TestBankingLearningCycle$' -count=1
temporal server start-dev --headless --port 17238 &    # optional: a live server
TEMPORAL_ADDRESS=127.0.0.1:17238 go test -race -count=1 -p 1 -run 'Live|Test23Restart' ./internal/demo/
TEMPORAL_ADDRESS=127.0.0.1:17238 make demo-v2     # fails unless the live re-run happened
```

## 5. What this release does not verify

- The optional live model and the GitHub sandbox ([live guide](runbooks/banking-showcase-live.md)) were not run. No result in this repository describes a real model, a real GitHub App or a real merge.
- The fixture runner is a deterministic policy agent. A showcase pass shows the loop and the fixture checks work on defined cases. It is not evidence that an agent improves on real work, and no number from it should be quoted as model performance.
- The execution cases, fixtures and pages were authored together. Held-out means not shown to the curator and not linked to a gap.
- Production readiness is not claimed for any environment that was not run: no multi-replica deployment, no real identity provider, no real forge and no production data were exercised.
- A security review, the final human merge of every pull request and the decision to enable features in production belong to people.
