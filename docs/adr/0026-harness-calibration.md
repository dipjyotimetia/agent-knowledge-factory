# ADR 0026: Calibrate the curator harness to current models

**Status:** Accepted  
**Date:** 2026-12-13  
**Relates to:** [ADR 0003](0003-security-boundary.md), [ADR 0005](0005-orchestration.md), [ADR 0009](0009-non-skill-auto-merge.md)

## Context

The curator's model loop (`internal/curator`) was sized for models that
needed tight structure. The Anthropic post
[Unhobbling agent harnesses](https://claude.dev/blog/unhobbling-agent-harnesses/)
(8 Dec 2026) describes structure that helped earlier models and now limits
newer ones. It recommends showing the model its real resource limits, giving
it the goal and completion criteria instead of steps, setting effort through
the effort parameter rather than prompt wording, giving specific feedback on
failures, and giving unattended runs a way to report a broken environment.
It also says to keep required approvals and the narrow tools that enforce a
boundary, and to measure before and after with an eval.

A review of the curator against that post found:

1. **The token budget was too small.** The default attempt had 8000 tokens,
   four calls and 1500 output tokens per call. Every call resends the
   transcript, and a thinking model spends output on reasoning. The new
   harness eval shows every careful investigation stopping on `tokens` after
   two calls under the old default.
2. **No sense of time.** The prompt showed counts but not the wall clock.
3. **Tool errors said nothing actionable**: `not-found-or-invalid`,
   `invalid-arguments`, `result-too-large`. Each one still cost a strike.
4. **One action per reply.** Independent reads each took a model call that
   resent the whole transcript.
5. **Depth could only be set through the prompt.** The adapter spoke Chat
   Completions only, with no effort setting and no prompt caching.
6. **No environment-problem channel.** The model could not say that evidence
   was unreadable or a tool was failing.
7. **No eval of the harness itself.**

Already in line with the post, and kept: deterministic end-of-work checks
(grounding, quality, the shared validator) with specific rejection codes fed
back and a three-strike limit; no per-step reviewer; no forced sub-agents;
no emphasis words or reasoning scaffolds; the closed tool registry, the
untrusted-content delimiters, egress and redaction checks, and never-merge.
Those are boundaries, not hobbles.

## Decision

- **Budgets.** Defaults become 10 calls, 60000 tokens, 24 tool steps, 5
  minutes, 128 KiB of evidence and 8000 output tokens. The hard maxima and the
  database CHECK constraints are unchanged and remain the backstop. Started
  attempts keep the limits stored on their budget row.
- **Resource signal.** The last block of every message shows each remaining
  limit and the elapsed and remaining wall time. The system prompt says to
  submit or abstain when little is left.
- **Goal and completion criteria.** The system prompt states the goal, what
  counts as done, and the reason behind each boundary rule.
- **Batched reads.** A reply may carry up to four non-terminal actions. Each
  is dispatched, charged and recorded as its own step, so replay, caps and
  the ledger rows are unchanged. Terminal actions must be sent alone. A
  single-action reply is stored as before, so `akf-curator/2` payloads replay.
- **Specific tool errors.** Errors name the problem, the expected arguments
  and where a valid id comes from. They are fixed strings and computed
  numbers; a field name appears only when it is a plain identifier.
- **Environment problems.** `abstain` accepts `environment-problem` with a
  `problem` from a fixed list. It is logged, treated as a transient
  abstention (the gap returns to `triaged`) and not retried automatically.
- **Claude provider.** `curation.model.provider: anthropic` uses the Claude
  Messages API through the official Go SDK, with `effort` (default `high`)
  and prompt caching of the system prompt and the stable part of the
  transcript. It applies the same egress, secret and personal-data checks as
  the Chat Completions adapter, ignores the SDK's environment defaults, and
  turns SDK retries off so the ledger counts every call.
- **Harness eval.** `TestHarnessEval` runs gap scenarios with expected
  decisions under the old budget, the new budget and batched reads, and
  prints decision, stop reason, calls and tokens. It fails if the defaults
  cut a careful investigation short. `TestHarnessEvalLive` runs the same
  scenarios against a real provider when `AKF_CURATOR_EVAL_LIVE=1` is set
  (since replaced by the curator eval; see the update below).
- `PromptVersion` becomes `akf-curator/3`.

Not adopted: the post's general-tools advice (a shell or SQL instead of
narrow tools). The curator reads untrusted content and must not gain a shell,
network or write path (ADR 0003). Server-side refusal fallbacks are also not
adopted for now: the decision records the configured model id, and a fallback
would answer with another model without the ledger knowing.

## Consequences

- An attempt can cost up to 60000 tokens by default instead of 8000. The
  eval's careful investigations use about 9000 with batched reads and 22000
  without. Operators who need a lower ceiling set the `curation.max_*` keys
  and should run the harness eval at the new values first.
- Decisions made under `akf-curator/3` are not comparable token for token
  with `akf-curator/2` decisions.
- Re-run the harness eval, live if possible, whenever the curator's model
  changes. The right amount of structure moves with each model generation.

**Update (2026-12-20).** `TestHarnessEvalLive` is replaced by the curator
eval (`TestCuratorEvalLive`, `TestCuratorEvalGraders` in `internal/curator`):
thirteen cases including the three above, adversarial ones among them,
several trials per case, deterministic outcome and safety graders, a report
and the `live-curator-eval.yml` workflow. See
[the agentic curator runbook](../runbooks/agentic-curator.md#evaluating-the-curator).
