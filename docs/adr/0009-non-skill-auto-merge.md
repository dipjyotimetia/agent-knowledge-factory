# ADR 0009: Non-skill memory may auto-merge; skills stay human-signed

**Status:** Accepted  
**Date:** 2026-12-02  
**Supersedes, for non-skill memory only:** the never-merge rule in [ADR 0003](0003-security-boundary.md) and the publication sections that said the GitHub App never merges. Skills, scripts, and every workspace that has not opted in are unchanged.

## Context

The curator could add or update knowledge, and it could let lifecycle expiry and source withdrawal hide an item, but it could not retire an item on purpose. Harrison Chase ([How to build a knowledge factory for AI agents](https://langchain.com/blog/knowledge-factory)) said the factory loop should retire stale knowledge, that a good curator does not hoard low-value items, and that skills often want a human sign-off while other memory may merge.

The owner decided that split on 2 Dec 2026:

- Skills, and anything that contains a script, always keep a human sign-off.
- Domain knowledge, data-access notes and other non-skill memory may auto-merge, only when every gate passes, and only when the workspace opts in. The default is off.

GitHub cannot limit a ruleset bypass to a set of paths. A bypass that let the App skip the ruleset would also let it merge a skill. This design does not use a bypass.

## Decision

1. **Retire is a curator decision.** `retire` rewrites the item into a tombstone and opens a pull request. It does not delete the path. The tombstone records a closed reason (`stale`, `superseded`, `low-value`, `contradicted`), a server last-verified stamp, and the evaluation query. A concept is `status: deprecated`. A skill sets `metadata.x-akf-status: retired` and the index stops approving it. The proposal row and the audit chain record the retirement. A skill retirement still needs a person.

2. **The curator does not hoard.** Before a pull request is stored, a create whose body is already in the tree, or is below the size floor (40 characters unless a real correction of an existing file), becomes `no-change` with `already-represented` or `below-value-threshold`. A retire is not screened out.

3. **Auto-merge is opt-in and default off.** `publication.auto_merge_non_skill` in the workspace config is the only way to turn it on. `AKF_AUTO_MERGE_KILL=1` forces it off and, on the next review check, disables auto-merge GitHub had already enabled on that pull request. Turning the opt-in off does the same for a pull request the audit log shows as armed. A rejected review disables it too, while the opt-in is on or the pull request is armed, so a declined pull request cannot merge later; the rejection completes only once the disable succeeded, and each failed try is audited. A rejection is recorded before GitHub is read (`proposal-decline-requested`), and the proposal is marked rejected before the disable is tried; from then on it is never armed again, and while the opt-in is on each later step tries the disable. A pull request adopted by an operator retry after the base moved, without a passing evaluation in that step, is never armed. A parked pull request (review expired) is never newly armed; the kill switch and the opt-in turned off still disable it, and one that is still armed is re-checked at its evaluated head on each review check, so a later push or a gate that now fails disables it. Any gate that refuses a pull request GitHub already has armed (a changed head, a deletion, `admit`, the ruleset or the checks) also disables it. The environment variable cannot turn the feature on.

4. **One allowlisted GitHub path.** `GitHub.RequestNonSkillAutoMerge` is the only caller of `enablePullRequestAutoMerge` and `disablePullRequestAutoMerge`. Both are GraphQL mutations with a fixed query. Disable takes only the pull request node ID. Enable also takes `expectedHeadOid`, the 40-hex head the gates were evaluated at, so GitHub refuses it if the head moved between the checks and the request. A push after that is outside this pin: the ruleset and the required checks still apply to it. `publish.Publisher` does not have the method. REST `PUT/POST .../merge`, `mergePullRequest`, and every other GraphQL document are refused by `allowedCall`. The App still cannot bypass the ruleset.

5. **Every gate has to pass, and the forge re-reads the pull request.** The caller’s path list is not trusted. Auto-merge is requested only when all of these hold:
   - the decision is `update` or `retire`, never `create-skill`;
   - every changed path is a markdown note (`.md`) outside `skills/` and outside dot directories such as `.github/`; anything else (CODEOWNERS, CI config, source, a Makefile, a Dockerfile, a script of any extension) needs a person, as does a shebang or an agent-instruction file such as `AGENTS.md`;
   - the proposal risk is `low`, and no sentence is listed for reviewer confirmation (the `acknowledge` list);
   - no changed path is a withdrawn knowledge URI or a path of an open quarantine (an open quarantine with unidentified content blocks every path), read from the persisted state, and the check fails closed;
   - the changed files stay within the blast-radius cap (default 5 files and 16 KiB of fetched file bytes, hard cap 20 files and 64 KiB);
   - the evaluation gate already accepted the tree (it did not regress);
   - evidence is pinned (an update cites source revisions with a digest; a retire cites only the pinned tree, so a model's retire never auto-merges);
   - the proposal records no contradictions;
   - the secret scan of the fetched file bytes is clean;
   - the pull request does not delete or rename a file (a rename deletes its previous path);
   - the caller names the head it reviewed and the pull request is still at that head;
   - required check runs are present, complete, and successful;
   - the ruleset check still says the App can never bypass, code owners cover skills and scripts but not a plain knowledge page, code-owner review is required, required approvals are 0, and at least one status check is required.

6. **Human steering becomes a skill proposal.** A sanitised transcript is mined for a human instruction (`no, do …`, `use this …`, `instead, use …`). A bare approval is ignored. A span that matches a secret rule is dropped and is not copied. The result is a `create-skill` proposal that quotes the span, is filed as a gap for the existing investigation path, and always requires human sign-off. Raw chat is not served.

7. **Revert stays with a person and the operator.** The App does not push a revert. To undo a merged non-skill change: set `AKF_AUTO_MERGE_KILL=1` if more merges should stop, open a human pull request that reverts the squash commit, and if the tree was promoted run `kfactory publication rollback` (or quarantine). That command still reads the persisted hold and generation. Publication control is not exposed on the HTTP API, MCP, or the worker.

## Threat model

| Threat | What holds |
|---|---|
| Compromised worker enables auto-merge on a skill or a script | The allowlisted method refuses before any GraphQL call. CODEOWNERS still requires a human if a request were forged outside this process. The App cannot bypass the ruleset. |
| Compromised worker calls the merge API or a different mutation | `allowedCall` refuses every REST merge path and every GraphQL document other than the two fixed mutations. |
| A model-written claim, a freshness stamp, or a retire merges without a person | Auto-merge refuses when risk is not `low`, when any sentence needs reviewer confirmation, or for a retire (no source evidence). The grounding gate also treats `verified`, `generated`, `stale_after` and `status` frontmatter lines as claims that need a cited quote, and a key-shaped line outside the frontmatter is prose. |
| Auto-merge of a withdrawn or quarantined item | `admit` refuses a pull request that touches a withdrawn URI or a quarantined path. Withdrawals are still lifted only by a remediation release at promotion. |
| A pull request is armed, then more commits are pushed | GitHub keeps auto-merge armed after a push, and `expectedHeadOid` is checked only at enable time. The forge disarms on a later head mismatch, but between pushes the ruleset and required checks are the only guard. Restrict who can push to `curator/*` branches (branch rule or ruleset) to the App. |
| Auto-merge while a gate is red | The method re-fetches the diff, the check runs and the ruleset. Pending, failed, or missing checks do not enable auto-merge. |
| A ruleset change grants the App a bypass | Startup and each enable attempt refuse when `current_user_can_bypass` is not `never`. |
| A blanket CODEOWNERS rule makes non-skill changes look unreviewed while skills are also unreviewed, or the reverse | Startup refuses auto-merge unless skills and scripts have an owner and a plain page does not. |
| A secret in a retire, an auto-merged page, or a steering span | The secret scanner rejects the draft, the pull request, the fetched blob, and drops the span. |
| Kill switch is too late | `AKF_AUTO_MERGE_KILL=1` stops new enables and disables an auto-merge GitHub has not completed. A commit that already landed is reverted by a person, then rolled back by the operator. |
| Low-value knowledge accumulates | The quality gate records `no-change` instead of opening a pull request. Retire is how an item that is already in the tree leaves the approved set. |
| Replay of an old discovery history | The steering activity is behind `workflow.GetVersion("human-steering")`. Older histories do not schedule it. Auto-merge runs inside existing activities, so it does not change their command sequence. |

## Manual GitHub settings

Leave these unset until `publication.auto_merge_non_skill` is set. The worker refuses to start with that flag on if any item below is missing. Do not put the App on a ruleset bypass list. GitHub cannot scope a bypass to non-skill paths.

1. Repository → Settings → General → Pull Requests → **Allow auto-merge**: on.
2. Optional and recommended: enable a **merge queue** on the same ruleset, with the same required checks. `enablePullRequestAutoMerge` then enqueues instead of merging in place. The App still cannot bypass.
3. Ruleset on the default branch, enforcement **Active**, bypass list **empty** (`current_user_can_bypass` is `never`):
   - Require a pull request. Required approving reviews: **0**. Require review from Code Owners: **on**.
   - Require status checks. Name at least one check the repository actually runs.
   - Block force pushes.
   - Restrict deletions (recommended; already required by the existing check only as a documented setting, not as a new code requirement).
4. `CODEOWNERS` at the repository root (or `.github/CODEOWNERS`), humans only:

   ```
   /skills/ @OWNER/knowledge-reviewers
   **/scripts/** @OWNER/knowledge-reviewers
   ```

   Do not add a `*` rule. Do not add the GitHub App.

5. App permissions stay Contents (read and write), Pull requests (read and write), Metadata (read). Do not grant Administration.

With the flag off, the ruleset must still require a pull request, block force pushes, keep App bypass `never`, and require a human review: either at least one approving review or code-owner review. A pull request rule with neither is refused at startup.

## Consequences

- A workspace that does not set the flag behaves as before. Every pull request waits for a person.
- A skill, a script, and a `create-skill` proposal never auto-merge, including a retirement of a skill.
- Turning the flag on without the GitHub settings stops the worker. That is intentional.
- The published pointer still moves only through the existing publication path, which reads the hold and the generation. Auto-merge lands a commit. It does not skip promotion, quarantine, or rollback.

## Update (2026-12)

The product had not been deployed, so every `workflow.GetVersion` gate was removed and workflows run only their current branch. The "Replay of an old discovery history" row no longer applies: the steering activity is always scheduled, and there are no older histories to replay.
