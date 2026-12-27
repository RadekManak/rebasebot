# How a sync protects the fork

A sync should leave the fork equal to the selected upstream plus the changes the fork still needs. Each such change is a *carry*. A clean merge answers whether Git could combine the edits. Reviewers also need to know what happened to each carry and whether the result still works.

See the [package map](../../ARCHITECTURE.md) for where each step runs, the [CLI contract](cli-design.md) for how to drive it and the [historical cases](../../hack/replay-corpus/README.md) for ways it can go wrong.

## Invariants come before code

| Invariant | A change that would break it |
|---|---|
| The plan reproduces the destination before new omissions. | A merge resolution changes a file outside either parent's patch and the plan silently loses it. |
| Every carry has an outcome. | A path rule leaves an empty commit where the carry switched a server to TLS. |
| Verification reads Git objects independently of planning and replay. | The verifier trusts the replay's list of affected paths and misses a renamed file. |
| The final tree preserves upstream and the fork's intent. | A deterministic generator erases an upstream option on every run. |
| Repairs survive interruptions and concurrent work. | A command deletes an edited worktree before it saves the decision, or a scheduled run overwrites a reviewer's push. |
| Every surface describes the same result. | A check passes for a newer head than the one verified, or the PR hides an open finding. |

For a new verification rule, show a recorded sync whose result changes. A generated case can then isolate the failure. Keep the historical pins and judgments independent of the implementation.

## 3.1 Data shapes first

The [report](../../internal/report/report.go) is also the saved session. It records the pinned inputs, plan, results, findings, decisions and publication state. The terminal, JSON, PR, check and notifications all read it. Keep a proposed fix distinct from a decision to accept a specific flag. Keep pending paths explicit even when the file contains no markers.

The destination supplies the [policy and scripts](cli-design.md#4-repo-configuration). The job supplies the schedule, Git identity, credentials, publication target and notification commands. A candidate that changes its own policy must face the original checks. Directly invoked scripts include the chain of symlinks used to reach them. Pinning the scripts still leaves the candidate's build files and dependencies executable. Follow the [two-checkout publication procedure](../../README.md#keep-credentials-away-from-repository-commands).

## 3.2 Pipeline

### 1. Plan

Pin the destination, previous upstream and selected upstream before replay. A replay sync joins the destination and upstream histories with a synthetic merge whose tree is upstream's. The commits above that merge restore the fork's changes. Starting the next sync with those reviewed copies preserves earlier resolutions.

Take the previous sync's surviving carries first, then subsequent changes in first-parent merge order, with topological order within each merge. Rebuild the destination against the previous upstream before applying new omissions. Account for preparation output. Stop on a mismatch. A matching tree alone cannot prove that a later exclusion was intentional, so record the reason and diff for each omission.

#### Folded merges

Recover changes made by a merge itself. When two branches cannot be replayed as individual commits, keep the merge as one carry. Name its members, show the paths that need review and identify the replay with the `Folded-from-merge` trailer. Inspect the merge with `git show --remerge-diff`.

Evaluate classification for each member. Omit the group only if policy drops every member and the merge added nothing of its own. If policy drops only some, retain the group and flag the conflict with policy. Key the decision by the merge so that later commits on the destination do not change its identity.

#### Changes no carry shows

A matching patch ID can point to an earlier application of the change. Upstream might since have reverted it. Check what the carry does on the actual parent. For a workaround retired by an upstream PR, examine which lines the result lacks and what the workaround replaced. A merge of the PR into another release branch is insufficient evidence.

When upstream switches release lines or rewrites history, identify changes unique to the old upstream. Look for an earlier omission that now costs the fork a change. In the other direction, a reverted sync, a squash or a hand merge of another release line can put upstream work into the carry list. A `carry-origin` finding asks a reviewer to check that attribution.

### 2. Replay

Replay each carry on the preceding result. Keep Git's original merge for comparison with a rule, driver or manual resolution. Pin merge settings and attributes. A machine's private drivers must never decide a sync. Treat a union merge as an explicit policy choice since it can retain both an obsolete line and its replacement.

Continue past a conflict to expose independent work. Record dependencies on unresolved paths and recheck later results when their parent changes. Treat a failed Git process or driver as an operational error. For the same pinned inputs, preserve commit metadata and deterministic output. Isolate changes from external inputs in a refresh commit.

With `strategy: merge`, the downstream delta since the merge base is one change. Preserve both parents, require one merge base and check downstream intent alongside upstream preservation. This strategy has no individual carries to reorder or exclude.

### 3. Prepare

After the candidate is complete, run `regenerate` for derived files, then `refresh` for external inputs. Give each its own commit so reviewers can attribute changes. A refresh can produce work even when upstream did not move. Compare each step with its parent, including deletions, modes and both names of a rename. Flag changes outside declared outputs.

### 4. Verify

1. **Markers.** Detect newly introduced conflict markers in commits and the final tree. A fixture may deliberately add marker text. An unresolved binary conflict still blocks readiness.
2. **Upstream preservation.** Compare against what the original carry deleted or added. Identify both lost upstream additions and resurrected deletions. Follow renames and copies across the stack. Compare counts in the region of the upstream change, since a copy elsewhere in the file can mask a loss.
3. **Intent.** Check the content and location of the original edit against what survived. Moving a call to another function can keep the same patch ID. An empty result needs an explanation even when a rule produced it.
4. **Final tree.** Repeat the relevant checks after preparation. Judge regenerated outputs on the tree that will ship. A repeatable build can still drop a fork patch.
5. **Behavior.** Run required repository checks on the final candidate. A clean replay can introduce an early return that bypasses fork code. A focused test should pass before the change, fail on that result and pass after repair.

Keep [advisory notes, flags and failures](cli-design.md#accepting-flags) distinct. Only a flag permits a recorded exception. Compare against the actual head before reporting a PR check.

### 5. Publish

Decide whether a sync is needed before writing the synthetic merge. Its first parent changes after landing, which would otherwise create an endless series of equivalent PRs. With no new upstream or refresh work, a routine sync is up to date. An explicit replay can restore a reverted release. Updating an open PR may still require a push when exclusions change the history but leave the tree identical.

## Publication and recovery

### Local progress

A session lives in Git's shared directory. Each worktree can bind to a different session. Commands that change sessions serialize through a repository lock. Read-only inspection remains available. A writer first pins new objects under `refs/rebasebot/in-progress/`, replaces the record by rename and then moves the session refs. The next writer finishes or discards an interrupted save according to which record survived. Save the resolution before reclaiming its worktree.

Keep backups and saved trees when pruning superseded sessions. Preserve unreadable records, open repairs and decisions that the replacement lacks. Refuse a damaged or unsupported record. A fresh checkout can recover only what was published.

### Published sessions

A branch and its record under `refs/rebasebot/heads/<branch>` identify the published revision. Pin its required inputs under `refs/rebasebot/sync/<sync-id>/`. An object ID written in prose cannot keep an object reachable. Missing inputs must prevent verification. A PR body may lag a successful push, so recover from the published refs first.

Compare decisions by their content. Two checkouts can assign the same local ID to different decisions. Preserve local and remote work on resume, respect an undo and surface competing resolutions. Reuse a resolution directly only for the same carry and parent tree. On a changed parent, merge the edit forward and recheck it. Retain the saved tree when an overlap requires another decision.

### What a publication may replace

| State of the target | Safe action |
|---|---|
| Branch unrelated to rebasebot | Refuse to overwrite it. |
| Previous publication still active, no new commits or active decisions | A scheduled run may update its own output. |
| Someone pushed a fix or recorded a decision | Leave it for repair. Reconcile with `resume` before replacing work the session has not read. |
| Published PR closed or merged | Preserve commits people pushed before reusing the branch. |
| Head or session record changed during the operation | Reject the stale lease and preserve local work. |

Match the PR by head repository, branch and intended base. A PR into another branch neither pauses nor closes this sync. Keep unlanded work under `refs/rebasebot/kept/<branch>/` in the same atomic push that replaces the branch. If that fails, leave the branch intact. Report commits whose changes are missing from the PR and base in `publish.kept`, terminal output and PR text. Recheck that list after folding in or undoing a fix. Leave the kept refs for the maintainer.

### Forge reconciliation

The local forge uses a bare repository for offline tests. GitHub can lag a push. Re-read the head with bounded retries, find or create the PR and reconcile managed fields even when no push was necessary. Preserve a person's title edits, draft and holds. Remove only labels the tool added. Respect pause labels and never reopen a closed PR merely to repeat the same publication.

Treat paths, subjects, snippets, forge data and command output as untrusted text. Render controls safely in terminals, quote suggested shell arguments and prevent markup, links or mentions in forge and chat output. Preserve exact values in JSON. A check belongs to the verified commit. A successful push followed by a failed PR update must be visible to the next run.

## 6. Migration, in units that each prove themselves

1. **Inventory the job.** Identify its destination branches, upstream selector, tag checks, toolchain, credentials, merge strategy, holds, title consumers and alert recipients. Decide how the job handles a missing release branch. Use [the converter](../../README.md#convert-a-python-configuration) without executing the old configuration. Review each behavior difference and unsupported hook with the repository owners.
2. **Translate policy.** Keep pinned-release validation [before replay](cli-design.md#preflight-for-pinned-releases). Move shared scripts into the destination. Map generated modules, vendor trees, manifests and lockfiles to `regenerate`, external dependency updates to `refresh` and pre-push correctness checks to `verify`. Preserve the job's Go and proxy requirements explicitly. Replace blanket conflict preferences with tested path rules. Confirm tag and trailer conventions with `plan --explain`.
3. **Run alongside the existing job.** Replay historical syncs under the proposed policy and audit what landed. Include the AWS TLS regression and the judged losses. Attach structured reports without publishing. Explain differences in carry inventory, proposed trees, readiness and alerts. Replace log parsing with [outcome handling](cli-design.md#exit-codes-and-outcomes).
4. **Exercise publication in a scratch fork.** Test both a conflicted replay and a merge. Resume from a fresh clone, repair and republish to the same PR. Check that a missing PR can be recreated, a retry preserves a manual hold and a stale writer cannot replace work. Run the [acceptance test](cli-design.md#acceptance-test).
5. **Move one consumer at a time.** Confirm write access for the branch and checks, retire the old job's PR branch safely and review the first live sync. Track missed changes and reviewer time. Keep the Python image and converter available until no consumer depends on them.

### Consumer checks

| Consumer | Before enabling writes |
|---|---|
| OpenShift release jobs | Check each branch selector, the repository's `UPSTREAM:` grammar and the generated manifests. Confirm the image supplies the hook toolchain and that someone receives failures. |
| OADP and Velero | Fail before replay if a pinned release tag moves. Preserve the split between deterministic generation and refreshing a dependency when upstream is unchanged. Check expected conflicts with path rules and retire log-based triage. |
| t3code | Preserve the PR title, pause labels, resolver trigger and required cross-reference check. Verify that a fresh clone can resume the same PR. |
| mcp-lifecycle-operator and openperouter | Exercise `strategy: merge` with both clean and conflicted histories, including preparation after a repair. |

See [remaining work](../remaining-work.md) for consumer-specific decisions and [packaging](../packaging.md) for release prerequisites.

## Known limits

- A hand sync may already have lost a carry or upstream edit. Later syncs inherit the landed baseline. Audit the earlier sync and inspect the merge that landed the PR separately.
- A squash can obscure the upstream boundary. A release line absent from the upstream history can make upstream commits look like fork work. A previously retired carry may be needed again after an upstream revert.
- Repeated text can hide a lost line or a resurrected block. Renames complicate attribution when checking what a dropped carry left behind. Review the [counterexamples](../../hack/replay-corpus/README.md#regression-cases).
- A session saved by an earlier build may lack newer checks. Verify it again before publishing after an upgrade.
