# Successful procedure mining (KF-30)

KF-27 learns from failures. KF-30 learns from runs that passed an independent objective check and turns a repeated successful pattern into a reviewable skill. It does not execute anything, grant any permission or publish anything. A human merges the skill pull request. Security properties are in [Procedure mining](../security.md#procedure-mining). Configuration is in the [operations guide](../operations-guide.md#procedure-mining-kf-30).

In-band human steering (a correction such as "no, do …" or "use this header" in a sanitised trace) is mined separately into a `create-skill` proposal that quotes the span. A secret span is dropped. A bare approval is not a skill. That proposal always needs a person. See [ADR 0009](../adr/0009-non-skill-auto-merge.md).

## Enable and disable

```yaml
experience:
  enabled: true
learning:
  discovery_enabled: true
  procedure_mining_enabled: true     # default false
  procedure_min_runs: 3              # 2..100
  procedure_window: 336h             # 1h..720h
  procedure_max_candidates_per_day: 5  # at most 20, shared with max_new_gaps_per_day
  procedure_tools:
    - name: validate_event_schema
      aliases: [avro-validate]
      purpose: validate-schema
      params_schema: movement-event-v1
    - name: check_dedupe_key
      purpose: check-dedupe
      params_schema: movement-event-v1
```

Off, nothing changes: the detector, hook, report builder and receipt sync are not installed, and `procedure-opportunity` stays a reserved kind that is never claimed. The worker (`factory-worker`) installs them through `procedure.Enable`. `factoryd` and `kfactory` install the hook so they can show a candidate's procedure detail. Setting it on needs the migration `017_procedure_mining.sql`.

## What counts as a run

An agent reports `tool.completed` events and ends the run with `run.completed` carrying a check reference and a check result:

```json
{"event_type": "run.completed", "outcome": "success",
 "attributes": {"check_ref": "ci-4411", "check_outcome": "success"}}
```

The reducer reports `outcome_source=independent_check` for that. The service stores the reference and does not verify it. A run is evidence for a pattern only when:

- it completed, with one outcome and no start conflict;
- the check result is the proof, with a reference that is a plain identifier, and the agent did not report failure while the check passed;
- it has a task kind;
- every tool call is on the allowlist, and no tool name is privileged;
- every failed call was replaced by a later successful call of the same tool (that retry is dropped), and there are 1 to 12 steps.

A run outside that list is excluded and counted as `procedure_excluded_<reason>` in `kfactory learning status`. Reasons: `incomplete`, `conflict`, `cancelled`, `outcome_unknown`, `self_reported`, `no_proof`, `proof_inconsistent`, `no_task`, `unknown_tool`, `privileged_tool`, `tool_outcome_unknown`, `unrecovered_tool_failure`, `too_many_steps`, `failed_other_pattern`.

## The pattern and its signature

A step is `{tool, purpose, param_schema, after, result}`. The tool is the canonical name after alias normalisation. Purpose and parameter-schema identifiers come from configuration. `after` lists the steps it depends on. A step without a `parent_span_id` depends on the step before it, so the observed order is kept. A step whose parent span is another step depends only on that step, and steps that share only that parent are put in a canonical order. The signature is a SHA-256 over the task kind, scope, cited knowledge URIs and the canonical steps, plus the release, and nothing about a run, an actor or time. Timing, arguments and results are never read.

## Eligibility, escalation and quota

Per signature, inside `procedure_window`:

| State | Meaning |
|---|---|
| `observed` | fewer than `procedure_min_runs` distinct runs with distinct check references, or an unresolved counterexample |
| `eligible` | enough support and no counterexample. Not yet claimed |
| `linked` | claimed under the daily quota, with a gap |

Runs that reuse one check reference add one run of support. A counterexample is the same pattern failing its independent check, or a run of it that a person durably corrected (a local preference does not count). It blocks eligibility, and takes it back from a candidate that is not yet linked. A candidate with enough support and a counterexample is `escalated`: one `procedure-conflict-escalated` audit event, reason `procedure_conflict`, and no gap. Distinct actors are recorded and are not required (`min_distinct_actors` does not apply to this kind). Quota overflow stays `eligible` and is claimed on a later day.

`kfactory learning resolve <id> --reason <code> --yes` is the operator action. Codes: `environment-fault`, `fixed-upstream`, `not-applicable`, `other`, `unrelated-check`. The counterexamples stay on record as resolved.

## From candidate to skill

1. The candidate becomes a `missing-procedure` gap (`candidate:<id>` idempotency key, so a restart creates the same gap). Its text is fixed wording, the tool names, counts and the existing overlapping skills.
2. The investigation is the bounded KF-28 one. `read_procedure` shows the abstract steps. Deterministic synthesis runs before any model.
3. Each step needs a sentence in an authoritative source (`contract` or `policy`) that names its tool. No sentence means `insufficient-evidence` with reason `no-evidence`: document the procedure in an authoritative source and the next attempt can use it.
4. The skill is `skills/<task>-<entity>/SKILL.md`. If an approved skill matches (same slug, or title, tags and steps), only the missing steps are added to it. If it already states every step, nothing changes.
5. The proposal is checked for discoverability: its own task finds it, and no other knowledge title has it as the best match. A failing check abstains.
6. Prepare rebuilds every skill directory the proposal touches and applies the mined-skill rules to a skill a procedure gap creates and to any skill tagged `procedure-mining`; a failure records the gap as insufficient evidence (`invalid-procedure-skill`) and no pull request opens. The KF-22 gate validates the OKF bundle and the Agent Skills rules and runs the retrieval evaluation. Then a pull request opens. A human reviews and merges. Publication re-verifies every span, and the release gate rejects any candidate release whose `procedure-mining`-tagged skill breaks the rules (receipt reason `invalid-procedure-skill`), including one a person merged by hand.

The review shows support runs, distinct actors, counterexamples, competing patterns, the lower bound, scope, the source span of each step, and the checkbox list of sentences the reviewer must confirm. Those sentences (access, expected output, abort and safety) are fixed text no source states.

## Receipts and recurrence

`procedure_synthesis_receipts` has one row per candidate: `pending`, `abstained`, `proposed`, `rejected` or `merged`, the proposal and target paths, the support and counterexample counts at the time, and a source digest list. It is derived from the gap, proposal and merge state on each scan. A counterexample of the same pattern after a merge is counted as a recurrence and does not reopen anything by itself. `effectiveness` is `unmeasured` until replay evaluation (KF-35).

## Migration and rollback

`017_procedure_mining.sql` is additive: three tables with forced row-level security, a guard trigger on resolution, and a wider `curator_decisions.method` check that adds `procedure`. No existing row changes. To turn the feature off set `procedure_mining_enabled: false`. Existing candidates, links and receipts stay, nothing new is claimed, and the worker stops syncing receipts. Rolling the schema back means dropping the three tables and restoring the earlier method check, which is safe only while no `procedure` decision exists.

## Limits

- The check reference is a client claim. A credential that can submit experience can submit invented proof.
- The pattern holds tool names, not arguments, so two runs with the same tools and different inputs look alike.
- Order comes from runs. A source rarely states it, so the reviewer confirms it.
- The lower bound is an uncertainty figure for small counts. It is not a probability that the skill will help.
- Whether a merged skill improves later runs is not measured here.
