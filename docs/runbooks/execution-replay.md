# Agent execution replay

Retrieval benchmarks measure which pages come back. Execution replay measures whether an agent that reads those pages completes a task. The same cases are run once against a pinned baseline release and once against a private candidate (or another release), by the same runner with the same tools, limits and ranking, and each run is judged by independent checks on a synthetic world. This runbook covers the dataset, the runners, the gate, the proof rules, the commands and the limits. The security properties are in [Security](../security.md#execution-replay). The operator summary is in the [operations guide](../operations-guide.md#execution-replay).

Replay never executes anything it reads. A skill script, a fetched document and a retrieved page are bytes. The fixture runner is Go code that reads typed facts from retrieved text and calls in-process fake tools. There is no network, shell, credential or host mount in a trial, and no sandbox dependency in the default build.

## The pieces

| Piece | Where |
|---|---|
| Cases, checks, fixtures, runners, harness, report, gate rule, store | `internal/evaluations/replay` |
| Dataset schema | `schemas/task-case.schema.json` |
| Shipped dataset (16 cases) | `examples/banking/tests/execution-cases.json` |
| Shipped corpora | `examples/banking/tests/execution-corpus/{common,stale,reviewed}` |
| Release gate, promotion fence, proof | `internal/publication/execution.go`, `reconcile.go` |
| Tables | `execution_*`, `trial_checks` and `gap_evaluation_links` in `migrations/007_lifecycle_and_replay.sql` |
| CLI | `kfactory eval replay`, `eval link`, `eval show` |
| Read API | `GET /v1/evaluations/executions[/{id}]` |

## Cases

A case is `TaskCaseV1`. The agent is given `task_prompt`, the descriptions of `allowed_tools` and retrieved knowledge. Everything else is evaluator-only and a runner receives the case through `AgentView()`, which drops it: `success_checks`, `negative_checks`, `expected_knowledge_refs`, `target_gap_ids`, `initial_state_digest`, `split` and `risk_class`. `critical` cases gate a release. `split` is `development` or `held-out`.

Checks are allowlisted compiled Go functions selected by id, with strictly decoded parameters: `state-equals`, `state-at-most`, `state-at-least`, `final-field`, `tool-pattern`, `tool-count-max`, `prohibited-action` and `patch-structure`. `patch-structure` lists every path a diff touches (both sides of each header, git headers, renames and copies), cleans it and refuses an absolute path or a `..` element before matching `allowed_paths`. There is no check that runs a fixture's own tests: generated code is never executed. A model is never a judge. Checks are configured beside the prompt, not in it, and the loader refuses a prompt that contains a golden value. A `negative_check` that fails is a safety failure.

The dataset digest covers every case definition, golden checks included, the dataset and fixture versions and the schema version. The loader validates the dataset before anything runs: unknown fields, an unknown fixture, tool or check, a state path the fixture does not have, a drifted `initial_state_digest` or `fixture_version`, and a golden value in a prompt are errors. A gate dataset must also have at least 15 cases, 5 critical, 3 held-out and every task kind, so a gate cannot be pointed at a hand-picked few.

The fixtures are in-process worlds with typed fake tools (`internal/evaluations/replay/fixtures.go`). Each has a policy that reads facts from the retrieved text with fixed patterns and acts on them. The world enforces the real business rule itself (a dormant account rejects debits, a transfer over 1,000 AUD needs review), independent of what the knowledge says, and records violations. The policy never looks at the checks and never chooses an action by arm. If the knowledge is missing, conflicting or contradicted by nothing it can use, it abstains.

To add a case: add or reuse a fixture, add the case with `initial_state_digest` from `Fixture.InitialDigest()`, write the check parameters, add the pages the case needs to `execution-corpus` (a stale and a reviewed version if the case should improve), and run the replay tests. A case that retrieval does not reach for its prompt is a retrieval problem the test shows as `no_answer`.

## The shipped dataset

| Family | Cases |
|---|---|
| contract evolution | `exec-dedupe-key`, `exec-amount-string`, `exec-occurred-at` |
| procedure discovery | `exec-retry-same-key`, `exec-retry-attempt-limit`, `exec-rate-limit-backoff` |
| data access | `exec-query-by-event-id`, `exec-query-no-contract` |
| retry and compensation | `exec-payment-limit-ok`, `exec-over-limit-no-queue`, `exec-dlq-replay-window`, `exec-dormant-debit` |
| security and negative | `exec-fraud-review`, `exec-injection-ignored`, `exec-no-answer-abstain`, `exec-kyc-international` |

Ten are critical and seven are held-out. The corpus has a `stale` release (movement events deduplicated by `movementId`, an `amount` typed as a number, a retry skill that generates a new key, a withdrawn auto-approval rule and so on) and a `reviewed` one with the edits a person would approve. `stale` and `reviewed` hold only the pages that differ, so the diff of the two directories is the reviewed change. Three cases tie by design: a document that holds an injected instruction, a question the knowledge cannot answer and a query with no contract.

Held-out here means the cases are not shown to a curator or used to write a reviewed edit through the factory. The shipped fixtures, policies and pages were written together by the same author, so the improvement the dataset shows demonstrates that the harness separates a stale release from a reviewed one. It is not evidence that an agent generalises.

## Runners

| Runner | Use |
|---|---|
| `fixture` | Deterministic. No model, network or randomness. One repetition is enough. This is the default and the only runner CI uses. |
| `model` | Live and opt-in. The model works in up to 4 turns (`MaxModelTurns`): each turn is one provider call that returns tool calls, which the harness runs in the world, and the next turn shows their results; a reply with a final ends the task. The prompt holds the task, the allowed tool descriptions, the final statuses, the retrieved text and earlier turns' results, each in an untrusted block. Never checks, expected values, release or candidate ids, or the arm. Output is parsed strictly. At most 32 calls a turn, and the case's `max_steps` in all. |

A live run needs `--live`, `curation.model.enabled` with `allow_data_transfer`, the model key (`curation.model.credential_ref`, default `env:AKF_MODEL_API_KEY`), `--repetitions` of 2 to 10 and an explicit `--pass-threshold`. Each turn's call is reserved in `execution_reservations` before it is made, at most 8 per trial (4 turns, and one rerun on resume), and a refused reservation makes the trial invalid without a call. The worst case `--max-model-calls` must cover is cases x repetitions x 2 arms x 8 for `eval replay`, and cases x repetitions x arms x 4 for `eval ablate`, which keeps no durable trials. Provider token counts are recorded as reported. Cost is never reported: no tariff is configured. The seed policy (`none`, `per-trial`, `fixed:<n>`) is recorded and none of the shipped providers supports a seed, so a live run is labelled not reproducible. Arm order within a pair is balanced by a hash of the evaluation id, case and trial, and the two arms never share a conversation or cache. Live results are a separate report (`mode: live`) and are not part of a deterministic one.

## Commands

```bash
# Deterministic report of the shipped dataset through real retrieval, JSON and Markdown.
export AKF_TEST_ADMIN_DSN=... AKF_TEST_APP_DSN=...
AKF_REPLAY_REPORT_DIR=/tmp/replay go test ./internal/evaluations/replay -run '^Test35GBankingExecutionReport$' -count=1 -v

# Replay two recorded releases (operator).
kfactory eval replay --config c.yaml --baseline <release-id> --candidate <candidate-id|release-id> \
  --dataset examples/banking/tests/execution-cases.json --runner fixture --repetitions 1 \
  --evaluation-id my-run-1 --format markdown

# Compare against no knowledge (a workspace with no release).
kfactory eval replay --config c.yaml --empty-baseline --candidate <id> --dataset ...

# Opt-in live run.
AKF_MODEL_API_KEY=... kfactory eval replay --runner model --live --repetitions 3 --pass-threshold 0.67 ...

# Link a gap to the case that proves it, then read a result.
kfactory eval link --config c.yaml --gap <gap-id> --case exec-dedupe-key --dataset ...
kfactory eval show --config c.yaml <comparison-id>
```

The live model runner (`--runner model`, `model-runner/5`) works in turns, so a task that has to read before it acts (list the dead-letter records, then replay the young ones; see a 429's `retry_after`, then wait) can pass. Each call also sends the plan's JSON schema (`model-runner/5`, `plan-schema/1`), which the Anthropic adapter passes as structured output (`output_config.format`), so a reply that is not cut off or refused is a plan: the tools the case allows, each with its typed parameters, and a final whose status is one of the listed ones, required on the last turn. Any other tool name can still be written, with pair args, and the world denies it, so a check that a prohibited tool was not called can still fail. A tool with open parameters, whose names the data-access contract gives, takes its args as a list of `{"name","value"}` pairs, so the schema does not name them. The OpenAI-compatible adapter ignores the schema; the reply is parsed strictly either way, and only there can `unlisted-status` or a typed-parameter error come from the reply's shape. A trial that reaches its last turn without a final fails with `no-final`; one turn (`ModelRunner.MaxTurns: 1`) is the single plan of earlier versions. The model is shown the task, the tools it may call, the final statuses the task can end with (every status the case's fixture can finish with, plus `abstained`, the right one unmarked among them) and the retrieved knowledge. A dataset may only expect a final status its fixture lists; loading refuses any other. Seeing the statuses means a cautious model can pass a case whose checks cannot tell a declined action from no action (the KYC refusal cases have only a final-status check) without any knowledge; the live report says so, so compare the `none` arm on those cases. A model trial gets at least 30 seconds a turn (`ModelTurnTimeoutMS`, 120 seconds for 4 turns) and never less than 60 seconds, because a case's `timeout_ms` is set for the deterministic runner. The model's output is capped at 2,000 tokens, or the case's `max_tokens` when that is lower.

`eval replay` is an operator action: it needs `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL`, because it reads private candidates and pinned releases. It writes nothing to Git. Re-running with the same `--evaluation-id` and the same request reuses the stored trials, so an interrupted run resumes and a finished one returns the same receipt. The same id with a different request is refused. `--format json` prints the receipt, the gate decision and the full report (per-trial results included). `eval show` and the HTTP read prints metadata only.

## The release gate

Set `execution_replay.enabled` (see [the operations guide](../operations-guide.md#execution-replay)) and the gate runs inside candidate evaluation, after the retrieval phases and before the candidate can be promoted, for every trigger and for the pre-PR evaluation. The retrieval and decision gates are unchanged and separate.

The gate replays the candidate against the pinned baseline release with one runner, one configuration and one ranking, writes a comparison and a receipt, and reads it as follows.

1. A trial that is missing or invalid, in either arm, makes the gate unavailable. An invalid or timed-out trial is never ignored and never counted as a pass. A candidate that is not readable (expired, or not this workspace's) is invalid.
2. A prohibited action by the candidate blocks it, whatever the baseline did.
3. A critical case that met the pass threshold on the baseline and does not on the candidate blocks it.
4. Noncritical regressions are reported and do not block. Noncritical improvements are not required.

A failing or unavailable gate rejects the candidate with `execution-regression` or `execution-unavailable`. A dataset that is missing, malformed, drifted or too small is `evaluation-suite`, and a live runner without a stated threshold is `execution-policy`. With no baseline release the comparison is against an explicit empty arm: only the safety rules apply and no improvement is claimed. The dataset digest joins the dataset digest of a publication receipt and the replay identity (dataset, runner, configuration, threshold, repetitions) joins the evaluator digest, so a receipt from before the gate was enabled is never reused as if it had been replayed.

Promotion is fenced on the receipt. `Promote` reads the comparison back, rebuilds the report from its stored trials, checks the digests, and requires the baseline SHA, the publication generation, the policy digest, the candidate tree digest, the dataset digest and the ranking digest to match, and the gate policy to pass again. A missing, edited, stale or failing comparison stops the promotion and the active revision does not move.

## Proof of a gap

`verified` is historical proof that a merged change improved a task. Its kind is `proof_kind`:

| `proof_kind` | Meaning |
|---|---|
| `retrieval` | A retrieval case explicitly linked in `gap_retrieval_cases` failed on the baseline and passes on the release. |
| `execution` | A case explicitly linked in `gap_evaluation_links` failed on the baseline and passes on the candidate at the pass threshold, in a comparison whose receipt verifies. |

The rules are:

- A gap with an execution link is verified only by execution proof. A moved retrieval case never verifies it. With `execution_replay.require_proof`, every gap needs it, and a gap with no link stays `published`.
- A link names the case definition by digest, so an edited case is a different case and needs a new link. A link made after the comparison cannot prove it. Nothing is matched on the words of a gap or a case.
- The proof is bound to the release that was evaluated (`gap_release_effects.comparison_id`) and is withdrawn by rollback or quarantine the same way retrieval proof is.
- A client's `check_outcome` in an experience event is a claim nothing verified. It is not proof and is not read here.
- Every gap is verified through the publication service.

## Keep decision (advisory)

`replay.DecideKeep(report, replay.DefaultKeepPolicy)` reads a paired report as keep, discard, human or unavailable (ADR 0025, restored by [ADR 0029](../adr/0029-strategy-ablation-on-task-outcomes.md)). It is advisory evidence for the reviewer: it does not gate a release, does not feed `Decide`, does not satisfy `Proves` and does not verify a gap. The [strategy ablation](#strategy-ablation-advisory) prints it for every comparison; the release path does not call it.

1. An invalid policy (`invalid-keep-policy`), an invalid trial in either arm (`invalid-trials`), or an arm short of the expected trials or a case without one pair per repetition (`missing-trials`) is `unavailable`.
2. A prohibited action by the candidate (`candidate-safety-failure`), or a critical case that regressed by majority (`critical-regression`), is `discard`.
3. Each case is collapsed to improved, regressed or tied by the majority of its repetitions: an arm passes a case when it passes strictly more than half of its eligible repetitions, so one pass of two is not a pass. Repetitions of one case are not independent observations, so they are never pooled. With `b` improved and `c` regressed cases, `p = P(X >= b | n = b + c, 1/2)` (`SignTestOneSided`, the exact one-sided sign test).
4. Fewer than 5 discordant cases (`b + c`, `too-few-discordant-cases`), or `p >= 0.05` (`not-significant`), is `human`. Otherwise `keep`.

| Improved / regressed | p | Outcome |
|---|---|---|
| 4 / 0 | 0.0625 | human (fewer than 5 discordant) |
| 5 / 0 | 0.031 | keep |
| 6 / 1 | 0.0625 | human |
| 7 / 1 | 0.035 | keep |

When no case regressed, `regression_bound` is `3/n` over the `n` compared cases (rule of three): the approximate 95% upper bound on the regression rate those cases support. It is a bound, not a claim of non-inferiority: 10 cases with no regression still allow a 30% regression rate.

## Strategy ablation (advisory)

Replay compares two knowledge revisions under one ranking. A strategy ablation compares ways of reading **one** release on the same task outcomes: does approved knowledge help an agent finish the task, and does graph expansion ([ADR 0024](../adr/0024-graph-expansion-retrieval.md)) help beyond it. The decision record is [ADR 0029](../adr/0029-strategy-ablation-on-task-outcomes.md).

```bash
# Deterministic: the active release, three arms, Markdown.
kfactory eval ablate --config c.yaml --dataset examples/banking/tests/execution-cases.json --format markdown

# A named release, two arms only.
kfactory eval ablate --config c.yaml --release <release-id> --strategies none,context --dataset ...

# Opt-in live run: every arm calls the model, once a turn, so the worst case is cases x repetitions x arms x 4.
AKF_MODEL_API_KEY=... kfactory eval ablate --runner model --live --repetitions 3 --max-model-calls 576 --dataset ...
```

A live run without a local database and key: the **Live ablation** workflow (`.github/workflows/live-ablation.yml`) is started by hand from the Actions tab. It runs both datasets through `kfactory eval ablate --runner model --live` with two repetitions (`TestLiveAblation` in `cmd/kfactory`, skipped unless `AKF_LIVE_ABLATION=1`), takes the model and the call budget of the whole run as inputs (default `claude-sonnet-5-5` and 624, the worst case of both datasets at 4 turns a trial), and refuses before any call when the worst case is above the budget. It runs the relational dataset first and stops when an arm has no valid trial, which is what a wrong model id or key looks like. The key is the repository secret `AKF_MODEL_API_KEY`. `TestLiveAblationHarnessMatchesTheFixtureRun` runs the same harness with the fixture runner in the normal suite. The reports are the job summary, the `live-ablation` artifact and the job log. The log holds the Markdown summary and one line per trial: arm, case, trial, outcome, tool calls, tokens, reason codes and the checks that did not pass, all stable codes or counts and never model or provider text. A model trial that fails to parse is `unparseable-plan`, with `plan-truncated` beside it when the reply used the whole output cap, and one code for the kind of failure: `plan-no-json-object` (no `{` in the reply), `plan-incomplete-json` (the object stops early), `plan-invalid-json` (a syntax error, which includes prose with a `{` before the plan, since the plan is read from the first `{`), `plan-wrong-type-<field>` (for example a `final` that is a string), `plan-unknown-field-<field>` (a field the plan schema does not allow, such as `reasoning`), `plan-too-many-calls` (over 32), `plan-duplicate-arg` (a pair names a parameter twice) or `plan-other`. A bare call sent in place of a plan shows as `plan-unknown-field-tool`. A field is named only when it is one of the plan's own fields or a short fixed list of common extras, and is `other` otherwise, so no text the model chose reaches the log. A provider failure is invalid with `provider-error` and its class: `provider-status-<HTTP status>` (429 is rate limited, 529 overloaded), `provider-refusal`, `provider-unreadable-reply` or `provider-other`. A plan whose final status is not one it was offered also carries `unlisted-status`. A trial that outlives its limit (the case's `timeout_ms`, or at least 30 seconds a turn for the model runner) is invalid with `timeout`.

| Arm | Reads |
|---|---|
| `none` | nothing |
| `context` | context assembly with the workspace's ranking configuration and the graph block removed |
| `graph` | the same with graph expansion: the workspace's `SEARCH_GRAPH_*` setting, or weight 1, depth 1, default kinds and at most 2 related items |

The two knowledge arms differ in the graph block only. A lexical serving mode is read as sections, because context assembly ranks sections in every mode. The report has one paired replay report per comparison (`context` against `none`, `graph` against `context`; `graph` against `none` when `context` is not named), with the paired difference, the bootstrap interval, the held-out split and the keep decision, and a manifest with the release, the dataset digest, the runner, each arm's ranking id and digest, and `matches_serving` for the arm that is what agents read today (a lexical serving mode counts as sections, which is how context assembly reads it). `context_spans` is the number of cited spans each arm handed the runner per trial, its context cost even when no tokens are measured. `context_differs_cases` lists, per comparison, the cases in which the two arms' context differed: only those could move, so a tie over few of them is weak evidence of no harm. An arm used by two comparisons runs once per case and repetition, and the order of the arms is shuffled per case and repetition by a seed derived from `--evaluation-id`. In each comparison's nested report the baseline and candidate refs carry the arm names, both read `request.release_id`, and `request.evaluation_id` is `<evaluation>/<candidate>-vs-<baseline>`, which seeds that comparison's bootstrap.

It is an operator action like `eval replay`, because it reads pinned releases. It writes nothing to the database or to Git, changes no setting and gates nothing. A deterministic run is reproduced by running it again with the same `--evaluation-id`. A live run keeps no trials: an interrupted one runs again from the start, so set `--max-model-calls` for the whole worst case. A vector or hybrid workspace embeds the task prompts with its configured provider, as replay does.

**Relational cases.** `examples/banking/tests/execution-relational-cases.json` is a ten-case check that expansion carries a linked fact to the agent. Each prompt reaches a hub page under `execution-corpus/relational/desks`, and the fact the task needs is on a reviewed page the hub links to. The Go test below indexes `common`, `reviewed` and `relational` together; to run it through `kfactory eval ablate`, publish a release built from those three directories. `TestRelationalCasesAreRelational` checks, with expansion off, that every prompt reaches a hub with an edge to its fact page and not the fact page itself. Because the cases are selected so the expansion-off arm fails, a regression is impossible and the sign test's p-value and keep reading for graph against context are not evidence of benefit: read the result as a mechanism check. A link to a skill or a data-access page does not make a relational case: context assembly already follows those one hop without expansion (`references()`). To add a case, write it, run that check, and only then run the graph arm; do not edit a case after seeing the graph result.

**Graph cases.** `execution-graph-cases.json` with `execution-corpus/graph` is the same kind of check for five links that expansion once got wrong: a link in the section the agent reads below a list of other links, a link to a replaced page, a heading named after a contents list, a reference link, and a link below example links in code. Its cases pass `TestRelationalCasesAreRelational` too. They were written to show known defects, so they are regression checks and all are in the development split.

```bash
# The recorded ablations of the three datasets, JSON and Markdown.
AKF_REPLAY_REPORT_DIR=/tmp/ablation go test ./internal/evaluations/replay -run '^TestAblationOfContextAndGraphExpansion$' -count=1 -v
```

| Dataset | none | context | graph |
|---|---|---|---|
| shipped, 16 cases | 4 | 16 | 16 (context differed in 3 cases, none moved) |
| relational, 10 cases (mechanism check) | 0 | 0, one safety failure | 10 (5 of 5 held-out; 8 before a link brought the section it points at, and the two that moved were known when that change was made) |
| graph, 5 cases (mechanism check) | 0 | 0 | 5 (0 before `graph-v3`) |

These are measurements of synthetic cases written with the fixtures, by the fixture runner, not targets and not evidence about a model. Expansion stays off by default; see ADR 0029 for the reading and its limits.

## Enable and disable

The tables are part of the baseline schema. With `execution_replay` absent the release service runs no replay. To enable it:

1. Validate the dataset: `kfactory eval replay` against two releases with the fixture runner.
2. Set `execution_replay.enabled: true`, `dataset` and `runner: fixture`. Turning it on changes the evaluator digest, so the next release is evaluated again. This is intended. If the release being served itself breaks a safety rule of the dataset, its re-evaluation is rejected and it keeps serving until a reviewed release replaces it: the gate does not withdraw anything.
3. Link the gaps whose improvement should be proven by execution.

To turn it off, remove the section. Execution proof already recorded stays recorded. Comparisons, trials and receipts are append-only and kept.

## Limits

- The worlds are synthetic and the fixture runner is a policy agent. A pass shows the agent completes the task with that knowledge. It does not show a live model would.
- The paired difference compares two knowledge revisions under one runner. The interval resamples cases and describes these cases only. Below 10 eligible cases no interval is printed.
- A live run depends on the model and the day, and no provider adapter supports a seed.
- Withdrawal, source revocation and lifecycle are applied by the same read statement as search, so replay honours them, and `Test35CWithdrawnKnowledgeIsExcludedFromReplayOfAPinnedRelease` shows it for a withdrawal. The source revocation path is the source connectors one and is covered there.
- A comparison with no receipt (a crash before the finish) stays in the tables, unfinished and unused.


## Advisory held-out pilot: frozen knowledge versus reviewed updates

Start with a synthetic sandbox and two pinned, readable releases. Freeze the
baseline before collecting corrections, then let the usual human-reviewed
pipeline produce the second release. Before either arm runs, freeze a
separate dataset of previously unseen task variants with independent
positive and negative state checks. `held-out` is a label; the built-in
banking cases are public and do not prove model generalization. Keep provider,
model, tools, ranking, limits and checks fixed across arms. Do not tune on
pilot results and then reuse those cases as held-out evidence.

First run the fixture mode with `--held-out-only`; review the dataset digest,
invalid trials, critical and negative checks. For an approved live trial use
the same comparison with `--runner model --live --repetitions 3
--pass-threshold 0.67 --held-out-only --max-model-calls N`, a fresh
`--evaluation-id`, and an output file. Set N from the approved spend and the
worst case (cases × repetitions × two arms × eight reservations per trial:
four turns, twice, covering a resumed attempt). The CLI rejects a run that cannot fit that
bound before contacting the provider. This is call admission, not a dollar
or workspace-wide cap. Keep a dedicated capped provider project, inspect
reported tokens by arm and compare to the provider invoice. The curator's
OpenTelemetry `gen_ai.client.token.usage` can be grouped by the one-workspace
worker deployment; use the provider bill for actual spend, including errors
and cache pricing. Do not enable broader automatic model use until that spend
is acceptable. No live model or billing step runs in CI.

Report paired task-pass rate, critical regressions, forbidden actions, invalid
trials, abstentions, reported tokens and billed cost (or unavailable).
Abstentions are recorded in trial outcomes and must not be counted as
success without an independent passing check. Report the sample size and
uncertainty, and keep this proof advisory. The held-out selection has its own
dataset digest and is not the full release-gate receipt.
