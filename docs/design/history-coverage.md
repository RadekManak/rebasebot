# Rebasebot history against the new design

Every issue and PR in openshift-eng/rebasebot (112 records, #1 to #112, fetched 2026-12-10), mapped to the section of [design.md](design.md) or [cli-design.md](cli-design.md) that covers it. Records with the same treatment share a row. **Open** marks records still open.

Status:
- **Kept**: the design keeps the behavior.
- **Changed**: the need is met another way.
- **Not needed**: the cause goes away in the rewrite.
- **Rejected**: the design removes the behavior on purpose.

#111 and #112 can merge into the Python tool meanwhile.

## Carry selection and replay

| # | Record | Status | Where |
|---|---|---|---|
| 2, 3 | Replay as cherry-picks after the common ancestor | Changed | [§3.2](design.md#32-pipeline) step 2 |
| 4, 11, 13 | Synthetic two-parent base with the upstream tree, `-s ours` | Kept | [feature map](cli-design.md#3-features-keep-replace-or-drop) |
| 7 | `UPSTREAM:` tag support | Changed | [§3.3](design.md#33-what-a-repo-declares) |
| 64 | Drop a PR-tagged carry only if its merge is in the source | Kept | [§3.2](design.md#32-pipeline) step 1 |
| 90, 91 | **Open.** PR merged into another branch; several PRs in one tag | Changed | [§3.2](design.md#32-pipeline) step 1 |
| 21, 22 | Exclude commits during a run or a manual repair | Changed | [One-run exclusions and reversible drops](cli-design.md#dropping-a-carry) |
| 107 | **Open.** Update a PR when exclusions change history but leave the same tree | Changed | [When to publish](design.md#when-to-publish) |
| 15, 23, 94 | Squash commits from bot emails | Rejected | [feature map](cli-design.md#3-features-keep-replace-or-drop) |
| 40, 42, 49, 68 | Find the previous sync merge correctly | Kept | [§3.2](design.md#32-pipeline) step 1, [§5 invariants](design.md#invariants-come-before-code) |
| 65 | Carry in the plan but missing from the result | Changed | [§3.2](design.md#32-pipeline) step 4.3 |
| 66 | Topological order for downstream commits | Changed | [§3.2](design.md#32-pipeline) step 1 |
| 84 | Replay the previous sync PR's carries first | Kept | [§3.2](design.md#32-pipeline) step 1 |
| 95 | **Open.** Recover changes that exist only in merge commits | Changed | [§3.2](design.md#32-pipeline) step 1 |
| 110 | Force replay when dest reverted a release | Changed | [When to publish](design.md#when-to-publish) |
| 31, 32 | **#31 open.** Delimiter-based `git log` parsing | Not needed | [§5 git](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |

Wrong carry sets and orders are the longest-lived bug class here: a dozen fixes and issues since 2021.

## Conflict safety and recovery

| # | Record | Status | Where |
|---|---|---|---|
| 6, 35 (part) | Delete-shaped conflicts | Kept | [§3.3](design.md#33-what-a-repo-declares) |
| 100 | Keep upstream files on false rename/delete | Changed | [§3.2](design.md#32-pipeline) step 4.3 |
| 77, 78, 85 | `-Xtheirs` drops upstream content; `--conflict-policy` | Changed | [§3.2](design.md#32-pipeline) step 4 |
| 89 | **Open.** Pause on conflict or hook error, then continue | Changed | [Saved progress](cli-design.md#saved-progress), [repair walkthrough](cli-design.md#a-human-going-through-one-carry-at-a-time) |
| 103 (part) | Manual conflict instructions in the PR | Changed | [§3.2](design.md#32-pipeline) step 5 |

## Build and dependency preparation

| # | Record | Status | Where |
|---|---|---|---|
| 5, 17 | Go module update as one fresh commit | Changed | [§3.2](design.md#32-pipeline) step 3 |
| 8, 34, 43, 48, 83 | Go module script details | Changed | [§5 core](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |
| 54, 57, 59 | Lifecycle hooks and failure handling | Changed | [Tag preflight](cli-design.md#preflight-for-pinned-releases), [preparation and final verification](design.md#32-pipeline), [exit codes](cli-design.md#exit-codes-and-outcomes) |
| 56 | A failing hook must fail the run | Kept | [exit codes](cli-design.md#exit-codes-and-outcomes) |
| 60 | Hook scripts from remote git repos | Kept | [§3.3](design.md#33-what-a-repo-declares) |
| 58, 70 | Builtin CAPI manifest hook; go.mod normalizer | Rejected | [§5 core](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |
| 67, 92 | `--always-run-hooks`, carries on hook-only runs | Changed | [§3.2](design.md#32-pipeline) step 3 |
| 108, 109 | Pre-push preparation and hooks in merge mode | Changed | [§3.4](design.md#34-replay-or-merge) |
| 9, 14, 37, 46, 55, 69, 73, 93 | Image bumps | Changed | [§5 core](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |

## PR publication and controls

| # | Record | Status | Where |
|---|---|---|---|
| 16, 29 | `rebase/manual` pauses the bot | Kept | [§3.2](design.md#32-pipeline) step 5 |
| 39 | `--ignore-manual-label` | Changed | [§3.2](design.md#32-pipeline) step 5 |
| 38 | Keep a human-added title prefix | Kept | [PR record](design.md#the-pr-record) |
| 81 | Title prefix | Changed | [feature map](cli-design.md#3-features-keep-replace-or-drop) |
| 101 | `--pr-labels` for a non-squash merge method | Changed | [§5](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |
| 30, 44, 51, 52, 53, 74 | PR reconciliation | Kept | [forge layer](design.md#the-forge-layer-reconciles-on-every-run) |
| 106 | Merge mode publishes the merged tree | Kept | [§3.4](design.md#34-replay-or-merge) |
| 102, 103 | Opt-in merge sync mode | Changed | [§3.4](design.md#34-replay-or-merge) |

## Source selection

| # | Record | Status | Where |
|---|---|---|---|
| 33, 75 | Sync onto a tag or a commit SHA | Kept | [config](cli-design.md#4-repo-configuration) |
| 61, 62, 98, 99 | Source ref hook and latest-stable selector | Changed | [feature map](cli-design.md#3-features-keep-replace-or-drop) |
| 104 | Ambiguous refs when a tag and branch share a name | Kept | [§5 git](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |

## Reporting and alerts

| # | Record | Status | Where |
|---|---|---|---|
| 1, 18 | Actionable push errors; log the commits replayed | Changed | [§3.1](design.md#31-data-shapes-first) |
| 97 | Slack Block Kit, log links, rich PR bodies | Changed | [exit codes](cli-design.md#exit-codes-and-outcomes) |
| 112 | **Open.** Slack notification policies | Changed | [exit codes](cli-design.md#exit-codes-and-outcomes) |

## ART coordination, auth and workspace

| # | Record | Status | Where |
|---|---|---|---|
| 41, 45 | Cherry-pick the open ART image PR | Changed | [Included PRs](cli-design.md#4-repo-configuration), [retaining original inputs](design.md#published-sessions) |
| 27, 79, 80, 82 | In-memory credentials, scoped to remotes; workspace reuse | Changed | [§5 credentials](design.md#5-a-fresh-general-purpose-rebasebot-in-go) |
| 36 | Working directories not removed | Not needed | [Saved progress](cli-design.md#saved-progress) |
| 71, 76, 88 | **#71 open.** Python dependencies | Not needed | |

## Maintenance and onboarding

| # | Record | Status | Where |
|---|---|---|---|
| 105 | **Open.** Align CLI terms with a glossary; its `GLOSSARY.md` is the starting point | Changed | [CLI](cli-design.md#2-shape) |
| 111 | **Open.** README, onboarding and tag syntax | Changed | [First local run](cli-design.md#first-local-run), [repository policy](design.md#33-what-a-repo-declares) |
| 28, 35 | Git fixture tests | Changed | [§5 invariants](design.md#invariants-come-before-code) |
| 10, 19, 20, 24, 47, 50, 87 | OWNERS updates | Not needed | |
| 12, 25, 26, 63, 72, 86, 96 | Python tooling, AGENTS.md, macOS notes | Not needed | |

## Summary

| Status | Records |
|---|---|
| Kept | 25 |
| Changed | 62 |
| Not needed | 20 |
| Rejected | 5 |

Each record is counted once, under its main row. #35 and #103 also appear in a second row for the part they added.
