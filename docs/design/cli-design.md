# CLI and feature map

This document specifies the [proposed Go CLI](design.md). A maintainer familiar with Git should be able to repair a sync without a guide. The PR supplies the first command. Each command explains what happened, what remains local and what to do next.

## 1. Today's CLI

The Python CLI has 29 flags, no subcommands and no structured output. Both a conflict and a crash exit 1. See the [CLI audit](research/cli-audit.md).

## 2. Shape

The Git layer works offline on a local repo and pinned inputs. The forge layer fetches those inputs and publishes results to GitHub or the [local forge](design.md#5-a-fresh-general-purpose-rebasebot-in-go). Both use the same saved session.

`rebasebot` shows common commands and examples. `rebasebot help --all` also lists the lower-level commands. Output defaults to readable text. Every command accepts `--json` for a compact, versioned response with the outcome, carry counts, open checks, session, repair, focus and next actions, and the same exit status. `--json --full` adds the plan, every result, final check and decision. `plan --json` keeps the plan, since the plan is its result. Normal use requires no interactive prompts.

```text
Porcelain

  Run a sync (CI, stage 1)
    rebasebot sync       replay, publish and update the PR (--no-publish stops before publishing)

  Resolve (stage 2: agent or human)
    rebasebot resume     rebuild state from a sync PR, or its branch, in any fresh checkout (--onto <new> moves an open PR onto newer upstream, --dest <new> onto a newer destination)
    rebasebot status     show saved progress, local edits and the next safe command
    rebasebot next       open the next unresolved carry in a worktree
    rebasebot show       inspect a carry, its diff, checks and advisory notes
    rebasebot continue   submit the worktree and recheck affected carries
    rebasebot edit       amend any carry or fold a reviewer's fix into it
    rebasebot drop       omit a carry from this sync or undo that decision
    rebasebot accept     record a reason for accepting specific flags
    rebasebot publish    update the remembered PR with a lease

  Onboard
    rebasebot init       write a commented skeleton .rebasebot.yaml (upstream, onto); infers nothing
    rebasebot audit      find past syncs in the branch and check what each one lost or brought back
                         (--sync <merge> checks one past sync of either strategy)

Plumbing

    rebasebot plan       what would be replayed, classified, and which rules apply (--explain for why)
    rebasebot replay     replay every carry without stopping, or the one merge under strategy: merge
                         (--sync <merge> replays a past sync and diffs it against what landed)
    rebasebot verify     rerun the checks (--regenerate reruns regenerate and diffs its output;
                         --pr <url> checks the current head against the published session)
    rebasebot push       write the chain's commits and push (--shape linear omits the synthetic merge)
    rebasebot pr         open or update the PR and its check run from the report
    rebasebot report     render the report as Markdown or JSON
```

`sync` prepares and verifies a result, then runs the publication steps when needed. `publish` uses the saved result, subject to the same checks. `verify --pr` retrieves the [published session](design.md#published-sessions) as `resume` does. It needs read access to the inputs and permission to write the check. `replay --sync` and `audit --sync` take the merge that started a past sync: the synthetic merge with the upstream tree, or the one merge of a [merge sync](#past-merge-syncs).

### First local run

From a downstream checkout with a local upstream ref, try a sync without a config file, credentials or a push. This example has a remote named `rebase` for publishing.

```console
$ rebasebot sync --onto refs/remotes/upstream/main --no-publish
Replayed 3 commits onto upstream/main. All built-in checks passed.
No repository checks configured. Nothing pushed.
Inspect the result with rebasebot report
To publish to the rebase remote, run rebasebot publish --to rebase/main
```

Use the current branch tip as dest. Without `.rebasebot.yaml`, default to replay, keep unclassified commits, and apply the built-in checks. Assume no path ownership or preparation commands. If the upstream is unknown, show available local refs and a command using `--onto`. `init` can write a starter config when the maintainer wants recurring policy. Local runs need a target only at publication.

### Saved progress

Each session has a unique directory under `.git/rebasebot/<sync-id>/`. It holds pinned inputs, the plan, findings, decisions, saved trees, active carry, PR URL, publish target and expected remote head. Two runs can use the same commits with different policies or exclusions. Keep their worktrees separate under `.rebasebot/wt/<sync-id>/<carry>/` and exclude that directory locally.

Save each completed action before printing success. `status` is read-only and works from the checkout or a repair worktree. It shows the current file paths, unsaved worktree changes, decisions that have yet to reach the PR and the next command. Use `status --all` to list sessions. `sync` and `resume` bind the worktree they run in to the session they save, in a `rebasebot-session` file in that worktree's own git directory, so every worktree can work on its own session without `--state-dir` and Git drops the binding with the worktree. Follow-up commands omit `--state-dir` when the worktree is bound to their session. If the choice is ambiguous, print the exact `--state-dir` command for each. Never guess which PR to change.

One publish target keeps one session. When `publish`, `sync --to` or `resume` saves a session that has published to a branch, it removes older sessions for the same repository and branch, such as the session of a replaced PR or the inputs before `resume --onto` or `--dest`. It keeps a session whose repair worktree is open, a record it cannot read, and a session with decisions that were never published and that the new session lacks. It names those decisions, and `resume` brings them in. Their `refs/rebasebot/saved/` and `refs/rebasebot/backup/` refs stay, because carried decisions still name saved trees and backups belong to the maintainer. A dry run removes nothing.

**Interrupted commands.** A command that is killed, or that cannot write because the disk is full, leaves the last saved session valid. Refs under `refs/rebasebot/in-progress/` hold the new commits first, then one rename replaces the record, then the session's refs move. The next command that changes sessions finishes a save that stopped after the rename, and deletes what one that stopped before it left. A repair worktree is removed only after the decision that holds its edits is saved. Rerun the command that was stopped. A killed run can also leave a checkout named `rebasebot-verify-*` in the temporary directory, which can be deleted once no rebasebot command runs.

**Commands at the same time.** A command that changes a session locks the sessions of the repository until it ends. Another one waits up to two minutes, then stops without changing anything. `status`, `show` and `report` never wait. The lock is the file `.git/rebasebot/.lock.held`, which every system that shares the checkout can see. Where the system has file locks, a command holds one as well, which ends with the process, so the next command there takes over what a killed one left. The file appears together with the name of its owner. An empty one comes from a build that writes the name afterwards, or from a loss of power, and a command with the file lock takes it over once it stayed empty for ten seconds. Without file locks a killed command blocks the others. The error then names the process that made the file, and the file to delete. rebasebot never deletes that one itself, because the process may run on another host.

**Damaged sessions.** A record that is edited, truncated or of another version, or that lost its checksum, is refused with the reason and never overwritten. Records have version 1, or version 2 when the plan has a [folded merge](design.md#folded-merges), so a build that does not know those refuses the record. `sync` and `resume` print the command that moves it aside, and then start the session without its decisions. The resolutions it recorded stay under `refs/rebasebot/saved/<sync-id>/`.

A local restart finds the saved session and leaves edits in place. A fresh checkout recovers the last published revision. `resume` remembers the PR's head repo and branch. `publish` reuses that target and refuses to overwrite [work the session did not read](design.md#what-a-publication-may-replace). It keeps local work and prints the exact `resume` command to reconcile it with the updated PR. Without an open PR, as after `push` or a `publish` that stopped before it opened one, that command names the branch: `rebasebot resume origin/rebase/main`.

### Unattended run, in two stages

```sh
# Stage 1 runs on a schedule. The job supplies the optional Slack sender.
rebasebot sync --to rebase/main --json \
    --notify 'rebasebot-notify-slack --webhook-file /secrets/slack --on error,needs-resolver,verification-failed,ready' \
    > report.json
```

Stage 2 starts with the URL in the report. An agent follows the returned actions and exit codes. For example, a single successful repair takes these steps.

```sh
rebasebot resume https://github.com/org/repo/pull/123 --json
rebasebot next --json
# The resolver edits the files in the reported worktree.
rebasebot continue --json
rebasebot publish --json
```

`--onto` overrides the configured selector for this run. An explicit `resume <PR> --onto <new>` rechecks earlier decisions on the new base. `resume <PR> --dest <new>` does the same for a destination that moved during the repair: resolutions carry forward with a 3-way merge, acceptances of flags on paths the move left alone hold, and the rest go stale with their trees kept. `resume` reads the base branch in the same `ls-remote` as the PR and warns, with the `--dest` command, when it moved past or diverged from the session's destination. `status` gives the same warning offline from the base branch as last fetched, or, for a local session, from the branch the caller is on. If the clone lacks the commit that `resume --onto` names, `resume` fetches it from the remotes that match `upstream:` in the policy, or from that address, and then from the repository of the PR's branch. Without `upstream:` it asks every remote. If none has the commit, it saves nothing and prints the `git fetch` that is missing. To replay a release that dest reverted, run `rebasebot sync --force-rebase --onto <release-commit> --to rebase/main`. Moving to an older upstream requires both `--force-rebase` and `--onto`. The [publication rules](design.md#when-to-publish) still protect the PR branch.

With `publish` in a step of its own, [no repository command runs beside the credentials](../../README.md#keep-credentials-away-from-repository-commands). It has the rules of `sync --to` for a branch it never read: one whose PR carries a pause label, or that [holds someone's work](design.md#what-a-publication-may-replace), stays as it is. `resume` reads the PR, and `publish` then updates it. `publish` has no `--notify`; pipe its `--json` output to the sender. With `rebuild-when-dest-moves: false` it waits like `sync --to`. To rebuild the PR anyway, run `resume <PR> --dest <new>` and `publish`.

`publish`, `push` and `pr` go by the last sync. One that finds nothing to do saves no session, and then they report `up-to-date` and exit 0. If the last sync left no session because it failed, they push nothing and exit 1. In both cases they leave out a session from before that sync, say so, and print the command that publishes it with `--state-dir`. After a sync that failed, the second command is a new sync, which can start over without the decisions of that session. A `resume` makes a session the current one again. Other work on it does not, so the commands that `continue` or `drop` then print carry `--state-dir` as well.

To tell them, a sync that finds nothing leaves the file `.git/rebasebot/.nothing-to-publish` with the destination, upstream and reason. The next `sync` removes the file as it starts, and so does every command that saves a session. If the repository has sessions, `sync` marks the one that `publish` would take in that worktree instead. As it starts, it creates the file `set-aside` in the directory of that session, and it writes the same three things into it when it finds nothing. A linked worktree adds its name to that of the file. The mark counts everywhere, also in a copy, except in a worktree that is bound to the session when the one that made the mark is not. The `sync` or `resume` that saves the session next removes it. The files are copied with the sessions, and older builds ignore them. A session that is missing without `.nothing-to-publish` is an error.

### Preflight for pinned releases

For a job such as OADP's Velero sync, check the selected tag before replay or preparation. The job fetches the tag from the expected upstream, resolves it to a commit and compares it with the expected SHA from its release configuration. Abort on a missing tag or mismatch. Pass the verified SHA to `--onto` so a subsequent tag move cannot change the input.

```sh
set -eu
git fetch --no-tags upstream "refs/tags/${tag}"
actual=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
if [ "$actual" != "$expected_sha" ]; then
    printf 'Tag %s resolved to %s, expected %s\n' "$tag" "$actual" "$expected_sha" >&2
    exit 1
fi
rebasebot sync --onto "$actual" --to rebase/main --json
```

### Exit codes and outcomes

`sync` reports an `outcome` and reason on stdout. Its default exit code tells CI whether the job ran successfully. The table describes a publishing run. A local preview shows what would happen without updating the forge.

| Outcome | Exit | Where it shows |
| --- | --- | --- |
| `error`: auth, a failed push or PR update, a required command or merge driver that cannot run | 1 | The CI job goes red, and the notify commands get the reason. If the branch was pushed before the failure, `publish` in the JSON report has the new `head`, and the PR if there is one. Someone fixes the job. |
| `needs-resolver` or `verification-failed` | 0 | A PR marked as needing a resolver, a failing `rebasebot` check, and the notify commands. For [work on the branch that no open PR shows](design.md#what-a-publication-may-replace), only the notify commands |
| `ready` or `up-to-date` | 0 | A ready PR, or nothing to do |

`sync --exit-code` returns 2 when a resolver is needed and 3 when verification fails. Stage 2 and the lower-level replay and verification commands use these codes by default. Exit 0 means success and exit 1 means an operational error. A successful read such as `status` exits 0 even if the session has pending work.

A sync writes its report and runs configured notifications even on exit 1. Notification failure is logged and leaves the exit code unchanged. Read-only inspection and dry runs send no notifications. A dry run also leaves the saved session, repair worktree and remote refs unchanged. Use `sync --no-publish` to keep a local result for later publication.

Slack is a separate sender, `rebasebot-notify-slack`, shipped in the same image. It reads the report on stdin, full as `--notify` sends it or compact as `--json` prints it, and takes a webhook file and an outcome filter as flags. The core then has no chat-service code, and Slack's format can change without a rebasebot release. Text from the report [cannot mention anyone or add a link](design.md#text-the-tool-did-not-write). A sender can be tested by hand on a saved report.

### Merging the PR from a job

Rebasebot never merges a PR and never turns on auto-merge. A job that does can decide by these fields of the `--json` report. Treat a field that is missing as a no.

| Field | What it says |
| --- | --- |
| `outcome` | `ready` when every carry replayed and every check passed |
| `publish.action` | `pushed` or `unchanged` when the PR shows this run's result. With any other value it shows something else, such as a person's repair |
| `publish.kept` | [Commits that people pushed](design.md#kept-commits) to the branch and that neither the PR nor its base branch has. An empty list means that there are none |
| `publish.pr` | The PR into the destination branch after the run, with its `number` and whether it is a `draft` |
| `publish.head` | The commit that was published. Name it in the merge, for example with `gh pr merge --match-head-commit`, so that nothing pushed since is merged |

People can move the PR to another branch or pause it after rebasebot read it, so read its base and its labels right before you turn on auto-merge. Turn it off again whenever a run does not end with a yes. That includes a sync that fails: it may have pushed a head that is not verified. Its report has `outcome: error`, and has `publish` only when the run left the new head on the branch.

### A human going through one carry at a time

A PR that needs attention says which changes need review and prints the exact command to start. This example follows a maintainer from the PR through a failed check to publication.

```console
$ rebasebot resume https://github.com/org/repo/pull/123
Resumed PR #123. The publish target is rebase/main.
41 commits. 37 clean, 2 resolved by rules, 2 pending.
Run rebasebot next to open the first conflict.

$ rebasebot next
Commit 14 of 41 · c89a67e · Add support for dual networking stack services
Two conflicts in pkg/providers/v1/aws.go. Upstream commit cb19f3f1 touched these lines.
Edit .rebasebot/wt/s123/c89a67e/pkg/providers/v1/aws.go
Your main checkout is unchanged. Progress is saved locally.

After editing, run rebasebot continue
To inspect the original change, run rebasebot show
To preview removing this commit, run rebasebot drop --dry-run
To return later, run rebasebot status

$ rebasebot continue
Saved your edit. One flag needs review. Nothing pushed.
pkg/providers/v1/aws.go:2329 lost nlbListenerIPProtocol from upstream cb19f3f1.
Edit .rebasebot/wt/s123/c89a67e/pkg/providers/v1/aws.go and run rebasebot continue
To inspect the flagged change, run rebasebot show
If intentional, run rebasebot accept --check upstream-preserved --reason "explain why"

$ rebasebot status
PR #123 · c89a67e · one unpublished edit and one flag
Repair worktree .rebasebot/wt/s123/c89a67e
After restoring the missing function, run rebasebot continue

$ rebasebot continue
Verified c89a67e. The dependent commit 3f1d2aa now replays cleanly.
All 41 commits resolved. Final tree and repository checks passed.
Preview the update with rebasebot publish --dry-run

$ rebasebot publish --dry-run
Would update rebase/main on PR #123 and mark it ready. Nothing pushed.
Run rebasebot publish to apply this update.

$ rebasebot publish
Updated https://github.com/org/repo/pull/123 at 9ef3112. Waiting for PR checks.
Follow the checks on the PR.
```

`next` opens a registered Git worktree with markers and unmerged index entries where Git provides them. Use any editor or `git mergetool`. Repeating `next` returns to unfinished work. `show`, `continue`, `drop` and `accept` use the active carry. Commands that select a carry also accept its original SHA or unambiguous prefix. `edit <carry>` opens even a clean carry. `replay --stop-at conflicts|all|<carry>` lets a maintainer inspect the replay as it proceeds.

After each repair, print `rebasebot next` if another carry needs work. Offer `rebasebot publish --dry-run` when the last one passes. If a repair makes later conflicts disappear, list the commits that now replay cleanly.

`next --json` returns the worktree path, original diff, subject, body, rationale trailer, upstream commits touching the conflicted lines, verification commands and failing PR checks. People and agents use the same verifier.

### Dropping a carry

If upstream fixed a problem differently, a maintainer can retire the workaround without editing configuration. A bare `drop` previews the active commit, its diff and affected dependents. It prints the command that records the decision.

```console
$ rebasebot drop
Would omit this commit from this sync only.
72e44a5 · Work around the old service API
Original change in pkg/service/client.go
-    client.Connect()
+    client.ConnectLegacy()
One later commit uses the affected file. Nothing changed.
To omit it, run rebasebot drop --reason "explain why"
To keep it, edit the file and run rebasebot continue

$ rebasebot drop --reason "Upstream now handles this case"
Dropped 72e44a5 locally. Replayed and verified the remaining commits.
Undo with rebasebot drop --undo 72e44a5
Preview the PR update with rebasebot publish --dry-run
```

`drop [<carry>] --reason <text>` selects one original commit in this session. Keep its identity, actor, reason and diff. Recompute the suffix of the stack, including preparation and final checks. `drop --undo <carry>` restores its original position and repeats those checks before publication. Keep the decision through local retries and, once published, fresh resumes of this PR. After the PR lands, the next replay starts with the surviving carries. A later commit with the same subject remains eligible.

For a one-run exclusion before replay, `sync --exclude-commits d280039db 7366cf5b6 --reason "Replaced by regeneration"` records a decision for each selected carry. `replay` accepts the same flags. Resolve each SHA or prefix against the original plan. Reject unknown or ambiguous selections and show candidates. Use `classify` for recurring conventions. Merge strategy rejects carry exclusions and directs the maintainer to revert the change in an ordinary PR.

### Accepting flags

`accept --check <name> --reason <text>` applies to a single matching flag on the active carry. When several match, list them with their IDs and show how to preview a selection. Use repeated `--flag` arguments to accept related findings with one reason. Each ID identifies the exact evidence and proposal, including for findings on preparation commits. A finding on a path is scoped by that path's entries: on a carry, in its replayed parent and result; on the final tree, in upstream, the destination and the final tree. Changes to other paths keep the ID, so an acceptance survives an edit to an unrelated earlier carry. A finding with no path is scoped by the whole trees. The one about what upstream did not merge of a dropped carry is scoped by the carry and the missing lines, and its acceptance also holds when fewer of them are missing.

```sh
rebasebot accept --flag f12 --flag f13 --dry-run
rebasebot accept --flag f12 --flag f13 --reason "Both paths use the downstream API"
```

The preview shows every selected path, diff and check. If any ID is stale or points to a failure, reject the whole selection and show how to inspect current findings. Record the actor and reason on each accepted flag. The PR displays them for review. Acceptance cannot clear a pending conflict or a failed check.

An acceptance goes stale when the check no longer reports the finding as it was accepted. If the same check still flags the same file, the report says what changed, and the new finding needs its own decision. If it does not, nothing is left to decide: the report says so, in one line for all such acceptances. While the carry has conflicts its findings are not known yet, so its stale acceptances are not called settled.

### Advisory findings

If the only findings are advisory notes, the PR stays ready. Show the next action before the optional details.

```text
Outcome: ready. All checks passed.
1 optional review note.

Next
  Publish it for review as a PR; your branch main is unchanged
    rebasebot publish --to origin/rebase-main

Optional review notes
cdc0df2 · Show models and cost in the sidebar
  analysis (sibling-set): Do the cost and models slots survive the new outline layout?
  Triage:
    | The new outline renders both slots.
  Inspect the evidence with rebasebot show cdc0df2
```

`show <carry>` works even for a clean commit. It leaves the active repair unchanged. It lists each cited range with the commit its line numbers belong to, its [origin](design.md#advisory-checks-on-clean-picks) and its place in the head, if it has one. `report --json --full` includes every note with the same details. `show` and `next` display advisory notes grouped by carry with what `triage` said, and `next --json` includes the findings and cited ranges for the carry it opens. Compact JSON counts the notes as `review_notes`.

Advisory notes include analyzer notes, line-level `upstream-preserved` and `intent-preserved` findings on files that a `driver` rule settled or `regenerate` rebuilds under every path they had, and `upstream-preserved` findings on `owned` paths; `no-new-markers` on driver output remains a failure, and format-aware checks belong in `verify`. A note alone never schedules a repair. `accept` applies only to flags.

Each note starts with the check it comes from. A note from the analyzer starts with `analysis` and its own name in parentheses, here, in the PR and in annotations.

A line under the outcome says `Analysis deferred` or `Analysis unavailable` with the reason. The PR body and the check summary say so too.

### What `continue` accepts

`continue` reads tracked files from the repair worktree. You can leave text edits unstaged. Stage new files to include them. For a conflict without text markers, `next` shows both versions and the exact `git add` or `git rm` command to confirm the choice. A submodule is not checked out, so for one that both sides moved, `continue` prints a command that takes each side's commit. The tool shows the proposed diff and runs the same checks for all resolutions.

| What the resolver did | `continue` |
|---|---|
| Edited the conflicted files | Accepted and verified. |
| Edited files the carry never touched | List the extra edits and flag changes outside the original intent. If the fix belongs earlier, show the exact `rebasebot edit <carry>` command. |
| Changed an earlier carry under later resolutions | Carry each later resolution forward with a 3-way merge and verify it on its new parent. A resolution the change overlaps goes stale with its tree kept, and the summary names each reopened carry and the overlapping paths. |
| Created new files | Accepted if staged with `git add`. Untracked files are listed and left out. |
| Left conflict markers | Verification fails with exit 3. Text that looks like markers passes where the original carry adds it itself, such as a merge tool's test data. A conflict that a merge of the fork committed fails too, and `rebasebot edit <carry>` opens it. |
| Changed nothing | Show the worktree path. To keep the current files deliberately, run `rebasebot continue --allow-unchanged`. This still checks markers, unresolved paths and intent. |
| Committed in the worktree | Accepted if HEAD descends from where `next` left it. The commits fold into the carry, which keeps its message unless `--message` is given. |
| Checked out another branch, reset to an unrelated commit, or left a rebase, merge or cherry-pick in progress | Refused, with `rebasebot next --reset <carry>`. |
| Deleted the worktree | Refused. `rebasebot next` recreates it. |
| Edited files in the state directory | Refused as a [damaged session](#saved-progress). Records are checksummed. |
| Upstream moved during the session | No effect. The sync is pinned to its `onto` commit, and the resolution reaches the next sync through phase 1. |
| The destination moved during the session | The session stays pinned to its destination. `resume` and `status` warn and offer `rebasebot resume <PR> --dest <new>`, which carries every non-overlapping decision forward. |

If a reviewer pushed a fix-up on top of a replay PR, `resume` preserves it, shows its diff and lists candidate carries. It offers an explicit command such as `rebasebot edit c89a67e --fold-in 16ab03f`. Apply the fix in that carry's worktree, inspect it, then use `continue` to replay and verify the rest. Keep the original PR head intact until publication. Never silently assign or discard an unmapped commit. Block publication until each has a verified mapping.

Not every commit pushed by hand needs a mapping. An empty commit, or a merge of the base branch that adds nothing of its own, has no change to lose. A published commit that was reworded or committed again has its carry already. `resume` and `verify --pr` name what publishing does with each: it leaves an empty one out and brings an old message back, unless `arrange` rewords the carry. A published commit that is missing from the branch comes back as well, so they name it and the `drop` that keeps it out. When a carry already holds the change of an unmapped commit, `--fold-in` says so and publishing stops waiting for it.

For `strategy: merge`, the PR head is the merge commit, with Git's markers in each path no rule settled. `resume` lists a fix pushed on top of it and offers `rebasebot edit <dest> --fold-in <fix>`, which folds the fix into that one merge. A merge pushed in place of rebasebot's is taken as the resolution when its parents are the destination and `onto`, in that order, and the PR branch holds no other merge. `resume` records it as a decision credited to its author and verifies it as one merge. Any other merge is refused, and nothing is resumed. See [stage 2](design.md#32-pipeline) for concurrent pushes.

### Past merge syncs

`audit --sync <merge>` runs the checks of a live sync on a merge that landed and on the last commit of its sync. `replay --sync <merge>` redoes the merge from the same two commits and compares the trees. A conflict people resolved by hand stays open in the replay, which exits 2 and names the paths that differ. The rules are those of the destination commit's own `.rebasebot.yaml`. Neither command runs `verify`, `regenerate`, `refresh` or a merge driver from it.

**Which parent is the destination.** Parent order proves nothing, since a person who resolves the conflict on a branch of upstream makes upstream the first parent. The first of these that decides is used, and the report says which:

1. The upstream branch, from `--onto` or the `onto:` of the checked-out branch's policy, holds exactly one parent.
2. The merge records its upstream range, as rebasebot's own merges do.
3. The branch the PR landed on held exactly one parent before.
4. The merge has the shape of a replay sync: its tree is its second parent's.

When none does, the command stops and asks for `--onto`. It also refuses a squashed or rebased sync, which has one parent and so no record of what upstream brought, a merge that lands a PR or a feature branch, a merge of more than two parents, and a merge with several merge bases.

**Which commits belong to the sync.** A PR's landing merge bounds it: the commits between the sync merge and the PR's head belong, and everything after the landing merge is later work. Each is listed as `regenerate`, `refresh`, `merge` (the PR branch was updated from its destination) or `follow-up`. A second merge of upstream in the same PR starts another sync. Without a landing merge only the commits rebasebot writes after its merge belong, unless `--landed <commit>` names the last one. A finding on the merge is one the sync's last commit still has. A finding a later commit brought in names that commit, and one a later commit settled becomes a note.

**The merge that landed the sync.** Everything between the sync and the branch can lose what the sync kept, so the audit also looks at each merge the sync passed through: the one that landed its PR, and any later one that brought that branch into the one checked out. Git's own merge of the two parents was nobody's decision and passes. All 558 merges that landed a sync in the 910 syncs of the corpus are like that. Any other is somebody's resolution and gets a sync's checks, with what the merge brought in standing where upstream does and what the branch had gained standing where the carry does. The findings appear under `Landing merge <sha>`, or in `landed_by` with `--json --full`. The policy's rules are for merging upstream, so they excuse nothing here. A landing merge with more than two parents, or whose parents have more than two merge bases, is a flag, since what it lost cannot be told. When a PR holds two syncs, the audit of the last one checks the landing.

**Finding syncs.** `audit` without `--sync` walks the history of the checked-out branch, newest first. A merge is a sync when upstream's branch holds exactly one of its parents or when it records its upstream range. A replay sync of an upstream release branch has neither parent there. Such a merge has its second parent's tree, and its parents last met in upstream, or on a release branch that an earlier sync took. The parents of a merge that lands a PR last met in the fork. Upstream's own merges on a release branch are left out. A squashed sync leaves no merge to find.

**Merges of another branch.** The fork may also have merged by hand a branch that `--onto` does not hold, such as an upstream release, or a branch that somebody started from an upstream commit. Its two sides have no commit of the fork in common, which tells it from the merge of a feature branch. History does not say whether the other side is upstream's, so the audit does not check such a merge. It names each one with what Git says about it and the command that checks it, `audit --sync <merge> --onto <commit it brought in>`, and the reason counts them as not checked. One that equals Git's own merge is only counted, because nobody chose what to leave out. In JSON both kinds are in `other_merges`. They do not change the exit code. Of 134 fork branches in the corpus 49 have such a merge. Most of the hand-made ones merge the fork's branch into one that started from upstream, an older way to sync.

It audits every merge sync and the newest 3 replay syncs, since a replay sync takes a check for each carry. `--replays <n>` or `--replays all` changes that number. Older replay syncs are listed as not checked, the reason counts them, and the next action checks them all. It exits 3 when a sync it checked has a finding or cannot be audited.

### Past replay syncs

`audit --sync <merge>` on a replay sync pairs each landed commit with the carry it replays and runs a live sync's checks on the pair. Author email and author date pair them, since a replay, an amended commit and a new subject all keep both. A squash keeps its first commit's. Commits written again for the sync have a new date, so the ones left over pair by subject and author email, in order. The flags that ask a person to review what a merge of the fork changed itself are left out, because they are for the time before the sync lands and say nothing of a loss.

A commit with no partner gets an `inventory` check whose `kind` says why. The audit gives a reason only when Git proves it, and a wrong pair would hide a loss, so what it cannot prove stays a flag.

| Kind | The commit | Result |
|---|---|---|
| `classified-drop` | an original the destination's own policy drops | note |
| `already-upstream` | an original whose change the new upstream already has, unless the landed tree has a line again that it deletes | note |
| `folded` | an original whose change another landed commit brings in, which `commit` names | note |
| `undone` | an original whose change the destination had already reversed | note |
| `superseded` | an original of which the destination had nothing left | note |
| `unexplained` | an original whose change is missing, with the files that lack it in `paths` and the lines that are back in `lines`, or a landed commit with nothing to go on | flag |
| `squash` | a landed commit that holds the whole change of other originals, which it names | note when it is paired, else flag |
| `upstream-pick` | a landed commit whose subject names an upstream PR | flag |
| `modules` | a landed commit that changes only `go.mod`, `go.sum` and vendored files | flag |
| `new` | a landed commit written after the destination's last commit | flag |

A landed commit with no partner stays a flag even when its kind is known, because its content was compared with nothing. The merge that landed the sync is checked as for a merge sync, against the last landed commit.

### Findings on vendored files

When a sync moves a Go module to another version, every vendored file of it differs from upstream's copy or from the original's. An audit reports those files as one open `vendored-modules` flag for each vendor directory and commit. Its `lines` name each module, the version in each tree and the number of files, and its `paths` list every file. The flag says how to check the files, since the audit runs no command: `go mod vendor` on the result changes nothing when they match the published modules. That cannot show a patch the fork had and the result lost, because the files then match too. The audit looks for such a patch in the fork's own commits.

A file joins the group only when what the trees record accounts for the difference. In every tree the audit compared, `go.mod`, or `go.work` and its modules, must agree with `vendor/modules.txt` on the file's module, and one of these must hold:

- The trees name different versions or replacements of the module, and each tree at one version holds the same content.
- A tree lacks the file and does not vendor the package it belongs to.
- `go.mod` replaces the module with a directory of the repository, and the file is a copy of the one there.

The versions prove nothing about a file that the fork patched. When the fork, upstream and the result each have another version, a lost patch looks like one more difference between versions. So the audit reads the fork's commits since the old upstream. A commit that changes a vendored file and leaves its module at the same version is a patch, unless the file came or went whole and the module's packages in use changed, which `go mod vendor` does. If the destination still has a line of the patch that the result lacks, or the result has a line back that the patch removed, the file keeps its own findings with those lines. A patch made in the same commit that moved the module cannot be told from the module's own changes without the published module, and the flag says so.

Every other file keeps its own findings: a file outside a vendor directory, `vendor/modules.txt` itself, one that belongs to no listed module, a patched file, and one that is missing while its package is still vendored. A path under `vendor/` proves nothing by itself.

### Help

Each subcommand ends its help with runnable examples. Running `rebasebot` alone shows a scheduled run and a human repair. At each step, print the recommended next command first, followed by relevant alternatives. Fill in known URLs, paths and commit IDs. State when the task is complete. For errors, explain what was preserved and print a concrete recovery command.

```console
$ rebasebot publish
PR #123 changed since this session last read it (5f91726c1600, now 8512fcdc8ae4). Nothing pushed. Local edits are saved.
Inspect the new head and reapply matching decisions with
  rebasebot resume https://github.com/org/repo/pull/123
```

### Acceptance test

Give a Git user who has never used rebasebot a conflicted test PR and a checkout with the tool installed. Supply no guide or coaching. Starting with the PR text, the user must find the right file, recover from an interrupted edit with `status`, fix a flagged loss, preview and undo a drop, and publish to the original PR. Check that they can tell which changes are local and which reached the PR. Repeat with an intentional drop and a stale lease. The test fails if the user needs external instructions, loses work or updates another branch. Exercise the same decisions through `--json` without a terminal or prompts.

## 3. Features: keep, replace or drop

The [consumer survey](research/consumers-and-needs.md#2-flag-usage) records who uses each Python flag. Jobs [migrate](design.md#6-migration-in-units-that-each-prove-themselves) to subcommands and structured results. A few options retain their names.

`rebasebot-convert`, a separate program, applies this table to an existing job. It reads the job's shell, workflow or ci-operator config without running it, and writes the `.rebasebot.yaml`, the `sync` command and a report. The report starts with the steps no flag stands for, which the first sync fails without: a new image, a new permission and the end of the Python job's branch. It then places every flag under converted exactly, converted with a behaviour difference, or not converted. A value only the running job knows is reported, never guessed. A value that can be a secret is left out, because a report gets pasted into PRs. The core has no code for Python's flags, so the converter can be removed once no job needs it.

| Today | New path | Why |
|---|---|---|
| Synthetic merge with the upstream tree | Keep | It matches OpenShift's `merge -s ours` and the kernel's rule to never rewrite published history. |
| Phase 1: replay the previous sync PR's carries first | Keep | It is the resolution cache, so rerere has nothing to do. |
| Phase 2: `--topo-order` | First-parent merge order, then topo order | [design §3.2](design.md#32-pipeline) step 1 |
| `--conflict-policy auto` (`-Xtheirs`, no check) | Choose per-path `rules` after inspecting replay evidence | `auto` can [lose upstream content](design.md#1-what-the-problem-actually-is). |
| Probe with `--no-commit`, pick with `-Xtheirs`, check line sets (`strict`, `warn`) | Compare proposed changes with the original and the Git replay. Verify the final tree. | Rules and drivers can lose content. |
| `_resolve_conflict` delete-shaped handling | Drop. A modify/delete conflict waits for a resolver unless the path is `owned`. | Deleting a path can erase a carry. |
| `_resolve_rebase_conflicts` recursion | Delete | It recurses while an error persists, and `merge-tree` removes its cause. |
| Stop at the first conflict, with no PR | Publish pending work for repair and list every conflict | A fresh checkout can resume with the PR URL. |
| OADP's dry-run, triage and real-run pipeline | `replay` offline, plus `rules` for the conflicts it expects | The triage step becomes data in the repo. |
| `--update-go-modules`, `--post-rebase-hook` that regenerates files | `regenerate:` commands, committed as one trailing drop commit | Works for any ecosystem, and most hook use is regeneration. |
| `--always-run-hooks` | `refresh:` commands | OADP's hooks pull the velero branch head. Naming that step keeps `regenerate` deterministic and shows external changes. |
| `--pre-rebase-hook` | [Job preflight](#preflight-for-pinned-releases) before replay | Four Velero jobs check that a tag still points to an expected commit. |
| `--pre-push-rebase-branch-hook` | `regenerate` for openperouter, a `verify` check for t3code | One hook point held two jobs. |
| `--pre-carry-commit-hook`, `--pre-create-pr-hook` | Drop | No consumer, and `PRE_CARRY_COMMIT` runs once before the replay, not per carry. |
| `--source-ref-hook` with builtin `latest-stable-release.sh` | `onto:` selectors, or `--onto "$(command)"` | The builtin becomes a selector. Custom logic is shell. |
| `--exclude-commits` | [One-run exclusions or a manual drop](#dropping-a-carry) with a reason | A repair can omit an exact commit without changing future policy. |
| `--bot-emails` squash | Drop. Bot commits replay in place, and generated ones go through `regenerate`. | Squashing moves bot commits to the end of the chain (`bot.py:582-631`), so later carries replay without them. |
| `--force-rebase` | `sync --force-rebase` requests replay even if upstream is already reachable | Recover a reverted release while keeping verification, pause and lease checks. Replay strategy only. |
| `--tag-policy`, `UPSTREAM:` tags | `classify:` rules in the repo's config, checked with `plan --explain` | The tags are the metadata patch-stack practice recommends, and OpenShift's grammar is a few `classify` entries. |
| ART PR cherry-pick | Drop. The PR merges on its own, before or after the sync. | It is one company's convention, and an unmerged PR is not part of the fork. |
| Job log link in the PR body, on Prow | Drop. The PR body holds the sync's report. | The link was there to find out what happened, and it expires with the job's artifacts. |
| `REBASEBOT_GIT_USERNAME`, `REBASEBOT_GIT_EMAIL` for hooks | The checkout's Git identity | A command that commits needs no variable then. |
| The job's whole environment for hooks | A short list of variables, and `export` in the command | The job's variables can hold credentials, and a sync has to give the same result on another machine. |
| `--working-dir` | Run in a checkout and select a saved session with `--state-dir` | A job can reuse a clone and keep sessions separate. |
| `rebase/manual` label | `pause-labels` and `needs-resolver-labels` | Existing holds and agent triggers keep working. |
| `--ignore-manual-label` | `sync --ignore-pause` | The override exists only where the pause applies. |
| Failure reason in Slack only, consumers grep logs | `report.json` with an `outcome`, and `rebasebot-notify-slack` | The PR #97 wording change already broke OADP's grep. A schema'd file can't drift that way. |
| Jobs with no alerting | A marked PR with a failing check, plus a notify command ([onboarding](design.md#33-what-a-repo-declares)) | A red job means the job is broken, and someone still has to listen. |
| `--dry-run` that needs credentials | `plan`, `replay`, `verify` and `status` need none, except `verify --pr`. Every write command has `--dry-run`. | A full local preview with no secrets |
| Hard-coded App ID defaults | Job credentials only ([design §3.3](design.md#33-what-a-repo-declares)): one App, given by `--github-app-id` and `--github-app-key` and installed on both the destination and the rebase repo, or a token. | No team's App is baked into the tool. |
| `--sync-mode merge` | `strategy: merge` | Merge users get the full pipeline ([design §3.4](design.md#34-replay-or-merge)). |
| `--title-prefix`, PR title format | `pr.title` template, with today's format as the default | Jira automation and t3code parse the title. |
| `_check_upstream_content_loss` | Check 4.2, refined and run on every carry | A good invariant, but noisy as written |

## 4. Repo configuration

Recurring policy lives in `.rebasebot.yaml` on dest. This example follows OpenShift's conventions. Path rules apply per conflicted path (first match wins); on paths a `driver` rule settles, `upstream-preserved` and `intent-preserved` findings are advisory notes while `no-new-markers` remains a failure and format-aware guarantees belong in `verify`. Each preparation command declares `run` and the `outputs` it may change. The verifier flags writes outside those paths. Regenerate rebuilds its outputs after the replay or merge, so their `upstream-preserved` and `intent-preserved` checks run once, on the final tree it wrote, while each carry and the merge still check them for markers. A semantic file listed in `outputs`, such as `go.mod`, keeps its normal checks there, so `as: union` followed by `go mod tidy` is judged on the tidied file. Omit either command if the repo does not need it. `verify`, `regenerate`, `refresh`, `analyze` and `triage` commands run as the job's user in an isolated checkout without copied refs or tags and without credentials in their environment, [which does not keep them from the credentials](design.md#credentials-and-repository-commands). They commit under the job's Git name and email, and receive the sync's pinned commit SHAs in `REBASEBOT_ONTO` (upstream), `REBASEBOT_DEST` (dest tip) and `REBASEBOT_BASE` (previous upstream commit the plan reproduced on), each set only when that input exists and verified to resolve in the checkout.

A preparation command's commit holds what it wrote, taken from the files it left, not from its own commits. A file that `.gitignore` matches is in it if `outputs` names it: `vendor/**` takes an ignored `vendor/x/bin/`, as hooks that run `git add --force vendor/` expect. A pattern of wildcards alone, such as `**`, names nothing, so it allows any change without committing build caches. Keep directories that hold caches out of `outputs`. An ignored file that no pattern names stays out. The report and the PR name those that look meant for the repository: files the command added to Git itself, and files in a directory with tracked ones. Whole ignored directories, such as `bin/` or `node_modules/`, are not mentioned.

`strategy: merge` plans one change: the destination's delta since its merge base with `onto`. The sync writes one merge commit with the destination and `onto` as parents, subject `Merge upstream <onto> (<sha>) into <dest branch>`, then the regenerate and refresh commits. Rules, verify, regenerate, refresh, the checks, `accept`, `resolve`, flag IDs and the PR work as under replay. On a conflict no rule settles, the merge commit keeps Git's markers in that path and the PR is marked as needing a resolver. A merge that needs more than one merge base is refused. `classify`, `subjects.recovered`, `--exclude-commits`, `--force-rebase`, `drop`, `arrange` and `--shape linear` are refused, since a merge never picks carries one by one. Revert a downstream commit in an ordinary PR to the destination instead. `next` opens the merge in a worktree based on `onto`, with Git's markers and unmerged entries in each unresolved path. The markers name their sides: upstream, the merge base and downstream. `continue` records the resolution and rewrites the merge commit, and a rerun of the same sync reapplies the saved resolution. `edit <dest>` reopens the merge, and `replay --stop-at conflicts|all|<dest>` opens it as the replay reaches it. The merge's two review commits sit on `onto`: Git's merge with markers, then the resolution, so their diff is the resolver's change. `audit` and `replay --sync` read [past merge syncs](#past-merge-syncs).

A `classify` entry matches a commit by `subject:` (a regular expression) or by `trailer:` (a Git trailer key, matched without regard to case), never both. An `upstream-pr` entry names the PRs a carry adapts: a `subject:` entry through `pr:` groups, a `trailer:` entry through the numbers in the trailer's values; a trailer without a number does not match. The plan finds, offline in `onto`'s history, the PRs upstream merged: a commit whose subject ends in `(#N)`, or a merge commit with two or more parents whose subject starts `Merge pull request #N from`. An `upstream-pr` carry with any listed PR merged there replays in the reproduction check, then is omitted from the sync with its diff and the merging commit in the report, and a flag asks about [what the result lacks of it](design.md#changes-no-carry-shows); the others stay in the replay with a note.

```yaml
upstream: https://github.com/kubernetes/cloud-provider-aws
onto: latest-branch:release-*          # or latest-tag:v*, a ref, or --onto "$(cmd)" at the CLI
strategy: replay                       # or merge
classify:                              # first match wins; unmatched commits are carries
  - {subject: '^UPSTREAM: <drop>:', as: drop}
  - {subject: '^UPSTREAM: (\d+):', as: upstream-pr, pr: $1}
  - {trailer: Upstream-PR, as: upstream-pr}   # PR numbers from the trailer value, as in Upstream-PR: 25069
rules:
  - {paths: [OWNERS, OWNERS_ALIASES, .ci-operator.yaml], as: owned}
  - {paths: [Makefile, "**/Dockerfile*"], as: prefer-fork}
  - {paths: [.gitignore], as: union}
  - {paths: ["vendor/**", go.sum, "openshift/manifests/**"], as: generated}
  - paths: ["apps/web/src/i18n/translations/*.json"]
    as: driver
    driver: ./hack/merge-flat-json %O %A %B   # git's merge-driver protocol
regenerate:
  run: go mod tidy && go mod vendor && make update
  outputs: [go.mod, go.sum, "vendor/**", "openshift/manifests/**"]
# refresh:
#   run: ./hack/update-dependency
#   outputs: [go.mod, go.sum]
verify:
  - make verify
  - go build ./... && go test ./pkg/...
# analyze: ./hack/shared-files         # optional notes for reviewers
# triage: ./hack/triage                # optional explanations beside findings
subjects:                              # commits the tool writes
  regenerate: 'UPSTREAM: <drop>: regenerate'
  refresh: 'UPSTREAM: <drop>: refresh'
  recovered: 'UPSTREAM: <carry>: changes made in merge {{.Merge.Short}}'
pr:
  title: 'UPSTREAM-SYNC: {{.Onto.Short}} into {{.Dest.Branch}}'
  pause-labels: [rebase/manual]
  needs-resolver: [draft, labels]      # default [draft]
  needs-resolver-labels: [do-not-merge/hold, rebase/agent]
  rebuild-when-dest-moves: true        # default
```

### Analyzer input and output

`analyze` receives one JSON object on stdin. Version 1 supplies `version`, `strategy`, `source_old`, `source_new`, `dest_tip`, `head`, `final_tree`, `carries` (pairs of `original_sha` and `replayed_sha` for surviving carries), `regen_commit` and `refresh_commit`. It uses full object IDs and `null` for absent commits. Under merge strategy `carries` holds one pair, the destination tip and the merge. Carries folded into one commit share its `replayed_sha`. The command can read those objects from the local repo. It runs with the same pinned scripts, time limit and environment as `verify`.

Return a JSON object on stdout. Each note names an original carry SHA, or `merge` under merge strategy, and a `check` of up to 40 letters, digits, dots, dashes and underscores. A `check` cannot be a name rebasebot gives its own checks, such as `upstream-preserved`. `evidence` can be empty. Give each location a commit the head contains, a repo-relative path and a one-based line number. An optional `end_line` is inclusive. This example groups two observations from the [sidebar case](research/corpus-replay.md#checking-clean-picks-in-t3code) into one question.

```json
{
  "version": 1,
  "notes": [{
    "target": "cdc0df22bdb5945cd8e322f5cf0284dfe4bcd85c",
    "check": "sibling-set",
    "message": "Do the cost and models slots survive the new outline layout?",
    "evidence": [
      {
        "commit": "98a435d242584e85c1053ce7996f6e0e6ed9f9c8",
        "path": "apps/web/src/components/sidebar/SidebarThreadRow.tsx",
        "line": 1702
      },
      {
        "commit": "e780f7aaa78c188814bcdba297561ed80ba39f9f",
        "path": "apps/web/src/components/sidebar/SidebarThreadRow.tsx",
        "line": 1618,
        "end_line": 1619
      }
    ]
  }]
}
```

Exit zero with `{"version":1,"notes":[]}` for a completed run with no findings. The core assigns finding IDs and checks targets, revisions and locations against the pinned inputs and result. Line breaks, control characters and formatting characters in a message become spaces or are dropped.

The core discards the whole response and reports `Analysis unavailable` with the reason on:

- a timeout, a nonzero exit, or a process that keeps the command's output open after it exits;
- more than 1 MiB of output, 100 notes, 10 locations in a note, 100 lines in a location or 2,000 characters in a message;
- anything other than one JSON object of this shape, including unknown fields and text around it;
- another version, a check name of rebasebot's own, a target that is not a surviving carry, or a commit, path or line that does not exist. Symlinks, binary files and files over 16 MiB have no lines to cite.

Nothing that either advisory command returns changes the sync outcome or exit code. Required checks run even when analysis is unavailable. Like every repository command, both [run as the job's user](design.md#credentials-and-repository-commands), so a hostile one can still damage the clone.

[`docs/examples/shared-files`](../examples/shared-files) is a small analyzer to copy. It notes each carry that edits a file upstream also changed in the range, for either strategy.

### Triage input and output

`triage` receives one JSON object on stdin for each group with findings. Version 1 supplies `version`, `strategy`, `head`, `final_tree`, `group`, `subject` and `findings`. The group is an original carry SHA, `merge`, `regenerate`, `refresh` or `final`. Each finding has `level` (`fail`, `flag` or `note`), `check` and `message`, and where they apply `id`, `kind`, `command`, `path`, `paths`, `line`, `lines`, and `evidence` with the location, `origins` and `head` of each cited range.

Print plain text on stdout, up to 8 KiB. An empty answer adds nothing. All groups of a candidate share one time limit. A timeout, nonzero exit or oversized answer shows `Triage unavailable` with the reason beside that group's findings, which stay as they are.
