# Downstream sync, redesigned from first principles

A sync keeps a downstream fork equal to upstream plus the changes the fork still needs. We call each downstream change a *carry*. A maintainer familiar with Git should be able to resolve and publish a sync using only the PR description and terminal output. [Research notes](research-note.md) explain the evidence behind the design.

## 1. What the problem actually is

A sync has four jobs. It decides which carries still need to exist, replays them onto the new upstream, verifies that the result is upstream plus the carries' intent and builds, and tells the reviewer what happened to each carry.

Replay is mostly solved, and verification is where things go wrong ([corpus](research/corpus-replay.md#replay-is-mostly-solved)). The worst finding is a resolution everyone accepted. The 2026-09-10 sync of openshift/cloud-provider-aws dropped upstream's TLS fix with `-Xtheirs`, a reviewer merged it, and it is still missing on `main`, `release-5.1` and `release-5.2` [measured].

Git, a rule, an agent or a person can propose a resolution. The verifier checks every carry and the final tree, including changes made by repo commands. A reviewer can see what changed, what the tool could verify and which exceptions a resolver accepted.

## 2. The starting hypothesis

The brief proposed a ladder: replay without stopping, resolve known file types mechanically, run one agent per conflicted carry, gate on verification, then hand over to a human. Each verdict sits where the design implements it, in [§3.2](#32-pipeline) steps 2, 4 and 6 and in [§3.3](#33-what-a-repo-declares).

## 3. The design

### 3.1 Data shapes first

```text
SyncInputs
  dest_tip, onto                             # pinned commits
  upstream_refs                              # refs that identify the previous sync
  absorbed: {PR# -> merge_commit}
  policy, script_revisions, committer, merge_options

SyncSession
  id, inputs, publish_target, published_head | none
  active_carry | none
  manual_drops: {original_sha -> (actor, reason)}
  resolutions: {(original_sha, parent_tree) -> tree}   # carried forward by a clean 3-way merge
  acceptances: {finding_id -> (actor, reason)}        # finding_id is scoped to its path's tree entries

SyncPlan
  strategy: replay | merge
  source_old, source_new, dest_tip
  carries: [Carry]                           # in replay order

Carry
  sha, subject, author
  tag:   carry | drop | upstream-pr(numbers) | untagged
  order: (first_parent_merge_index, topo_index)
  folds: [Carry]                             # the changes of a folded merge
  class: semantic | owned-only | generated-only

CarryResult
  carry, replayed_sha | none
  outcome: Clean | Rule(name, paths) | Proposed(resolver, paths) | Dropped(reason) | Empty(evidence) | Pending(conflicts)
  blocked_by: [carry]                        # carries whose conflicted paths this one touches
  conflicts: [Conflict{path, type, base/ours/theirs blobs, upstream_commits_touching}]
  initial_tree, final_tree                   # what the resolver changed, like ort's AUTO_MERGE
  checks: [Check{id, name, result: pass | note | flag | fail, evidence,
                 cites: [Cite{commit, path, line, end_line, origins: [Span{line, end_line, origin, commit}], head: line range | none}]}]

SyncReport
  plan, results, regen_commit | none, refresh_commit | none
  final_tree, final_checks, decisions, outcome, next_actions
  analysis: disabled(reason) | deferred(reason) | complete | unavailable(reason) | none
  triage: [Triage{group, complete(text) | unavailable(reason)}]
```

The CLI, PR body, check run and notifiers all read `SyncReport`. The report identifies the exact tree checked and distinguishes a proposed resolution from an accepted exception. It lists pending paths even for conflicts with no markers.

**Local work and published work have different lifetimes.** Each command saves progress locally. After a successful push, a fresh checkout can recover that revision from the [published session](#published-sessions). A local edit stays local until publication. `status` tells the maintainer which work is unpublished.

**Git notes keep review history.** The job fetches and updates `refs/notes/rebasebot/<dest-branch>` in the rebase repo with a lease. A note records the carry's last conflict, paths, resolutions, pending paths, reviewer, accepted flags and reasons. A drop uses the original SHA because it has no replayed commit. The PR summarizes the [paths needing review](research/corpus-replay.md#conflict-sizes). Notes on published commits survive a merge that preserves their SHAs. A missing note cannot turn a flag into a pass. `audit` can check a hand-replayed carry that landed without a note.

### 3.2 Pipeline

```text
Stage 1 in CI
  Check inputs → plan → replay and apply rules → prepare → verify → update PR if needed

Stage 2 in a fresh checkout
  resume <PR> → next → edit or drop → recheck → preview → publish to the same PR
                  ↑                       │
                  └── more work remains ──┘
```

1. **Plan.** Pin the source and destination commits before replay. A job that checks a release tag against an expected commit must stop on mismatch and pass the verified commit to `--onto`. Phase 1 replays the previous sync PR's carries first. The rest follow first-parent merge order, then topo order within each merge. Topological order alone cannot order sibling commits.

   Every omitted carry has a reason and a diff in the report. The following decisions can remove a carry.

   - A repository convention in `classify` tags it `drop`, or the operator explicitly [excludes it for this sync](cli-design.md#dropping-a-carry).
   - A repo tags a workaround `upstream-pr(N)`. The tag explicitly retires the workaround when `source_new`'s history holds the PR's merge, found offline by a subject ending in `(#N)` or by GitHub's merge commit, even if upstream fixed the problem differently. For `UPSTREAM: 123|456:`, any listed merge on this ancestry qualifies (#91). A merge on another branch, or one the history does not name, leaves the carry in place with a note (#90). So does a merge that upstream has reverted since, unless the PR landed again after that. A revert counts when its message names the merge, one of its commits or the PR, and nothing later takes it back. The files of a dropped carry are checked too, since a revert can go by another message and a pull request can land in part ([below](#changes-no-carry-shows)).
   - All its changes are generated and step 3 can regenerate those paths. Record the obligation and check it before marking the PR ready.

   A matching patch ID in `source_old..source_new` or on dest identifies a possible duplicate. Test the original change on its actual replay parent. Only a clean, unmodified Git replay that leaves the parent tree unchanged establishes `Empty`. Record which change was already present there. If upstream applied and then reverted the patch, replay keeps the live carry. If a driver, rule or resolver produced the empty result, check intent under step 4.3. Never infer absorption from a missing commit or a [rule that erased the change](research/corpus-replay.md#a-rule-that-erases-a-carry).

   The previous sync is the newest merge that took its upstream parent's whole tree and so replaced what its other parent, the old destination, had. Three facts from the commits show it. The upstream parent does not contain the old destination, or the merge would only land a branch. When Git's own merge of the two parents gives the same tree, nothing was replaced, and the merge counts only if its subject is a sync's. The same holds when the two differ only in files where Git's merge has a conflict: a person merged upstream and took its side there, and the carries that lost it need the question that a [folded merge](#folded-merges) asks. Only when all that they lost is back later is it a sync, as when a person merges the fork into upstream with `-s ours` and replays the one carry that conflicts. A person can take upstream's side everywhere too, also where Git has no conflict and under a sync's subject. After a sync the carries come back, so the merge does not count when what it took out is still gone, also when upstream has been force-moved since. Under a sync's subject, one file or line that is back is enough, since people drop carries in a sync too. A line or file that is only gone again shows less, since a later commit can delete the file, rename it or change the same line. So plan follows a file that the fork has renamed since, and counts such a line only when text that the carries had added to the file is back too, or they had added none. So is a commit after the merge with the author and date of one that it took out, since a replay can end with empty copies of the carries. That one can be a merge, because a sync replays what a merge changed as one commit. Without one, at least a quarter of the lines has to be back, and at least two or all of them, because a later commit can have a line of it by chance. In the recorded syncs, all 442 titled merges that took something out had some of it back, at the least 445 lines of 1.1 million, and the 13 untitled ones had 45% or more. And the upstream parent is upstream: it is an ancestor of `source_new`, or, after a move to another release line or a force-push, the subject says so. rebasebot's own subject names both parents, so a merge that has it with the right two counts as it is, also when the sync kept no carry. A person can also land a replay of the carries under such a subject. Plan therefore plans the old destination once more and looks for its carries in that parent, by their effect on its tree and by author, date and subject, which can also be those of the merge that brought them in, since a person can pick that merge as one commit. It counts the carries that `source_new` lacks and that the parent gained after it left `source_new`'s history. When these are most of the carries that `source_new` lacks, or most of the parent's own commits, the parent is a branch of the fork, and its commits are carries. A copy of a carry that `source_new` has too can be on an upstream line as well, so it is not counted among those commits. When `source_new` has the change of every one of them, nothing in the parent is left to carry, and the plan can start after it, as after a sync. The old destination can be one that no plan reads, for instance because it merged three branches at once. Then only authors, dates and subjects are compared, and most commits of one side need a copy on the other. In 463 past syncs, 48 rest on the subject alone and none of them looks like such a branch.

   The plan must reproduce the fork ([§5](#invariants-come-before-code)). A merge commit's own changes break that, as does a wrong carry set or order, the longest-lived bug class in the [history](history-coverage.md). Plan recovers per merge, as draft PR #95 does. It re-merges each merge's parents and compares the result with the merge's tree. A difference becomes a flagged synthetic carry at that merge's position, with the subject `subjects.recovered` gives (OpenShift's is `UPSTREAM: <carry>: changes made in merge <sha>`). When a difference is left after recovery, plan tries three other readings of the history, in this order: a branch of replayed carries that replaced the destination's tree without a sync merge, even if other pull requests landed before it did, a newer upstream that someone merged after the last sync, and [folded merges](#folded-merges). It uses one only if it reproduces the fork exactly. Otherwise the sync stops with `needs-resolver` and the difference as evidence. `plan --explain` shows all of this.
   Any history can be planned or is refused before anything is written. A merge of histories that share no commit is re-merged like any other. A merge of more than two parents is refused under `strategy: replay`, because Git gives no pairwise merge to compare it with. Of 79,228 merges in 65 public forks, 2 had more. The message names the merge and offers one merge per branch, or `strategy: merge`, which reads no carries.

   <a id="folded-merges"></a>
   **A merge whose commits cannot be picked one after the other becomes a single carry.** Two branches that changed the same lines, such as two that each regenerated `go.sum`, have no order that picks cleanly, and only their merge says what the fork made of both. Plan replays the commits in order and sets aside each one that conflicts. The first merge whose history is exactly the commits seen so far has the tree they were to give. The folded carry goes from the tree of the commits that did pick to that tree, so it holds what the others changed and what a person resolved in the merge. Every other commit stays a carry of its own. Plan also replays the merge's two sides in the other order and takes the order that folds the fewest commits, which can be none. Commits can also pick cleanly and give another tree than their merge has, for instance with Git's `union` driver. Then the last commit that changed such a path is folded too. A file and a path below it count as one path here, since no tree holds both. A path that differs although no folded commit changes it is never put into the carry, and the sync stops as before. So it does when a person merged another upstream release line into the fork, because no carry accounts for the commits of that line.

   - *What a person sees.* The carry names the merge, the commit that conflicts, and each commit in it with its author. The plan, `plan --explain`, the report and the PR show this. Each folded carry that stays has one open flag, and so does a carry of a merge's own changes. A person who settled a conflict by keeping one side's file can have lost what the other side changed elsewhere in it. The carry repeats that in every sync as the fork's change, so nothing later shows it. The flag names both sides and lists each line that one of them had added and the merge lacks, or had taken out and the merge has. Plan compares the merge with Git's own merge of its parents and counts the copies of a line, so one lost copy of several shows. A file, its name and its mode count like a line. When one side moved a file and the merge has it under both names, the old name is named. Merges inside the fold are read as well, also one that has no change of its own: in a conflict Git leaves the first side's version of a file without lines, so a merge that takes it equals Git's. What Git had merged without a conflict comes first, and what only the merge has comes last. A line that one side took out and the other only moved is still there, so it is named too. Where both sides had changed the same place, the merge often has the other side's newer line instead of the lost one, as with the versions in `go.mod`, and the flag says to look there. Files that `regenerate` writes are counted and not compared. When neither side lost anything, the flag says so. After a person accepts it and the sync lands, the carry is an ordinary commit and the question does not come back.
   - *Policy.* `classify` decides about each folded commit by itself. The carry goes only when the policy omits all of them and the merge changed nothing itself. When it omits only some, nothing can take those out of the carry, so the carry stays and a flag names them. The merge can also have given up lines of a commit that stays for those of one that the sync omits. The fork would have neither, so that is a flag as well, also in an audit.
   - *Identity.* The carry goes by the merge's ID, and what is folded into a merge depends only on the commits before it. Later work on the destination therefore leaves the carry as it is, with the decisions on it. The replayed commit names the merge in a `Folded-from-merge` trailer, and `audit` pairs the two by that. A carry of one commit, whose merge changed nothing itself, keeps that commit's subject, author, message and trailers, and so its tag. Any other gets the subject of `subjects.recovered` and lists its commits in the message. Once that has landed it is an ordinary commit, and an `upstream-pr` tag of a commit in it retires nothing any more.

   <a id="changes-no-carry-shows"></a>
   **A sync can take changes out of the fork that no carry shows**, and nobody decided on those. Plan compares itself with the syncs before it, and the checks name what goes.

   - *`old-upstream`, a note.* When upstream moved to another release line or was force-moved, a replay takes out the commits that only the old upstream has. That is what such a move means, so all of them are one note: the PR counts them and names the first few, and the full report lists each. Commits that `source_new` has by patch, author and subject or effect are left out, and so are those that are carries. Where the last sync was an ordinary merge instead, the plan starts at the merge base, and such commits are carries like the fork's own.
   - *`fork-change`, a flag.* An earlier sync left a carry out because its upstream had the change, as a merged `upstream-pr` or an `Empty` replay. The new upstream lacks it, because upstream reverted it or the new line never had it. The sync whose upstream takes the change back flags it. A person accepts that it goes, or cherry-picks the commit after the sync, when the destination no longer has the change. When the change conflicts with the new upstream, someone there has worked on it since. It is then judged file by file, and the files that lack it are a review note, because most of them are what upstream moved on from. A file that conflicts by itself is named only when upstream took the change out of it: none of the added lines is there, and all the removed ones are back. That can also have been so at a commit between the old upstream and the new one, before upstream worked on those lines again. A file is followed under the names that the fork and upstream gave it, before the carry or since. A file that the carry adds is followed only when upstream is known to have had the carry, by its author and date or its PR, because one that the fork has removed since can look like others, as licenses do. A file that the fork renamed and then deleted is looked for under the fork's name alone. In a shallow clone only the previous sync's carries are compared.
   - *A merged pull request that upstream took back, the same flag.* Upstream's history has the PR's merge and no revert that names it, but the whole change applies cleanly to `source_new` again, so upstream's files no longer have it. This covers a carry that an earlier sync left out and one that this sync drops. To keep the first, a person commits the change after the sync under a subject that does not name the PR. To keep the second, an entry in `classify` makes it a `carry`. Upstream goes on working on what it merged, so a change that no longer applies is no finding.
   - *A replay that does not last, the same flag.* The old upstream can have had the change of a carry too. When something after the replay writes those files again, such as `regenerate`, the sync loses the change, and no comparison with the old upstream shows it.
   - *What upstream did not merge, a flag.* A carry goes when upstream merged its pull request, also when upstream merged only a part of it. The flag lists the lines that the carry adds and the result lacks, and those that it removes and the result still has, once for every copy. It leaves out what the fork itself has changed since, what upstream took and reworked later, what another carry brings, files that `regenerate` writes, and differences in spacing or punctuation. It names a file as the carry does, also where the fork or upstream has renamed it. A review often rewords a change, so a difference alone shows no loss: of 81 carries that past syncs dropped this way, 12 differed, and 3 of those differences mattered to the fork. Nothing in the commits tells which, so a person looks once. The flag gives the command that lets the rest go, the one that puts it into a carry that stays, and the `classify` entry that keeps the whole carry. An acceptance is for the carry and the missing lines. It holds on a newer upstream while no other line goes missing, and once the sync has landed the carry is gone and nothing asks again. A carry that a person dropped, or that the policy tags `drop`, raises no question. `plan` has no result yet, so it compares with upstream's version and gives a note.
   - *A commit that upstream merged itself, the same two flags.* Somebody can propose one branch to both the fork and upstream. The commit is then in upstream's history, so it is no carry and nothing replays it, whatever upstream made of it. The sync compares it as a dropped carry, with the merge that brought it to upstream's first-parent line. It asks when that merge left a part out, and when upstream has taken the change back since. A person who wants to keep the change commits it on the destination after the sync, under a subject that names no pull request. What the last sync took is upstream's and is not compared, also when it came from a release line that upstream merged later. Otherwise commits cannot show which side wrote them, so a branch from outside that both sides merged is compared too.
   - *What the dropped carry had replaced, a flag.* A carry that goes for a merged pull request can have rewritten lines of an earlier carry, or a merge of the fork can have taken its lines over that carry's. When upstream's version does not touch those lines, the replay of the earlier carry writes them again, and the fork has back what it had given up. The same happens to a file that the carry had moved, which then is there under both names. `fork-change` lists each such line or file that neither the destination nor `source_new` has. A folded carry can go for the policy's sake as well. What its commits had replaced should then come back, so the flag lists only what the merge alone had taken out. When a person dropped the carry, that is a note. Files with an unresolved conflict are left out until they are resolved.

   A carry can also hold upstream's changes instead of the fork's. `carry-origin` flags it, since its replay takes upstream's work out of the new upstream or brings back what upstream has removed:

   - A revert of a merge that brought upstream in, such as a reverted sync. Its message names the merge, or it changes the same files back. A revert that is itself reverted is not flagged.
   - A sync that landed as one commit, known by its subject. A squash under any other title is not recognized, because nothing in the commit tells it from a large carry.
   - A merge that by its subject took upstream into the fork, but of commits that `source_new` lacks, such as another release line or what upstream has force-pushed away since. The plan replays those commits as the fork's, since nothing shows whose they are. The flag lists those whose change the fork has not taken out again, and a person drops them or accepts that the fork keeps them.
   - A commit of upstream's own, with the same author and date as one in `source_new`, whose change `source_new` no longer has. A sync that landed by rebase leaves these. When upstream has worked on the same lines since, the carry usually conflicts and a person looks at it anyway. It then gets a note, which names upstream's commit and the files where that change is gone, since the replay brings those back without a conflict.

   Under `strategy: merge` both checks hold too. Git's merge takes a change out when the last merged upstream had it and the new one does not, even if the fork made the change itself. It also brings a change in that the fork left out on purpose. When the fork took an upstream commit early but without a part of it, the merge adds that part, and a `fork-change` note names the files.
2. **Replay without stopping.** Stopping early hides [later conflicts](research/corpus-replay.md#syncs-that-need-a-resolver). One `git merge-tree --write-tree --stdin` process takes one `C^ -- <prev> C` line per carry. Pin `--attr-source` to dest's tip before the sync. Take files with `merge=union` from a second merge in Git's default conflict style: the style that puts the ancestor between the markers makes that driver write lines twice that both sides have. A merge driver from someone's Git configuration never runs. Its files get Git's text merge, and binary ones a conflict. Keep the unmodified Git result for comparison. Where a custom driver can affect the result, run it as a separate proposal against the same inputs. Read each full response before sending the next request to avoid blocking either pipe. A timeout, hung driver or rejected line is a tool error. See the [batch replay measurements](research/engine-measurements.md#batch-replay).

   The result must not depend on who runs it. Every Git command pins the settings that change a merge, a diff or how either is printed. Only the files of a repair worktree are read with the person's own `core.autocrlf`, because their Git may have written them. Listings include every submodule, whatever its `ignore` setting says.

   Replay passes trees. Each command writes its commits once, through one `git fast-import` stream. Git runs with `gc.auto=0`. Any conflicted path counts: content, directory and file, symlink, submodule or mode. A file name may hold any bytes, but the saved JSON record can name only UTF-8 ones, so a sync that needs a decision on another name is refused before it is saved. The matching rules (§3.3) run on the conflicted paths. An unresolved carry is `Pending`. Commit its tree with markers where possible and keep replaying. If a later carry touches an unresolved path, record the dependency in `blocked_by`. Replay it now and verify it after its dependencies resolve, including indirect ones. Recheck carries that share only conflict-free paths without holding them. Blocking on [every shared path](research/engine-measurements.md#blocking-granularity) would hold most carries. A recorded resolution applies as saved on the parent tree it was made on. When that parent changes, Git merges the change into the saved resolution with `git merge-tree --merge-base=<old parent>`. A clean merge carries the resolution forward, and the carry is verified in full on its new parent. Rule credit stays only for settled paths whose entry the merge left unchanged. An overlapping change makes the resolution stale and keeps its tree. Git then replays the carry fresh, and `continue` names each reopened carry and the overlapping paths ([§5](#invariants-come-before-code)).
3. **Regenerate, then refresh.** Both commands are optional. Each runs in the repo's toolchain and declares its [output paths](cli-design.md#4-repo-configuration). Keep each nonempty diff in a separate trailing commit. Defer commands that need resolved inputs until those inputs are ready.
   - `regenerate` derives files from the tree. Run it on a new tree or when replay relied on regeneration. Stage 2 and `verify --regenerate` rerun it from the same pre-generation tree in a fresh container. A different result fails with the diff.
   - `refresh` pulls external inputs on every scheduled run. Show its diff separately. A refresh alone can open a PR. An empty refresh alone publishes nothing.
   - If replay needs to replace generated content and no command covers it, preserve the original changes for repair. Report the affected paths and `regeneration required` with `needs-resolver`. A repo that needs no regeneration can proceed without a command.

4. **Verify every carry and the final tree.** A [clean pick can still be wrong](research/corpus-replay.md#clean-picks-that-were-not-correct). A check returns `pass`, `note`, `flag` or `fail` with evidence. A note invites review and needs no action. A flag needs a fix or an explicit acceptance. A failure needs a fix.
   1. *No new markers.* Check each commit and the final tree for new conflict markers and jj-style pseudo-paths. Pending conflicts block readiness even if their files have no markers.

      A fork may keep text that looks like conflict markers, such as a merge tool's test data. Allow the marker lines that the original carry itself adds in that file, followed through renames, and no more copies of a line than it adds. As a conflict's labels can read like the text's, each line must also stand where the replay's parent or the original has it, or in a block that one of them holds word for word. A file that is Git's own clean merge of the two sides holds no conflict, so it passes however its lines read. On a folded commit and on the final tree the originals are the carries in it, and under `strategy: merge` the fork's whole delta. A `regenerate` output may repeat the text that the fork has there. A label that only a replay writes, such as `upstream main (<sha>)`, is never the fork's text: someone landed a sync with its conflict unresolved, and every later sync fails until the conflict is gone.

      A conflict that a merge of the fork committed is not the fork's text either, even when its labels read like text that the fork keeps in the same file. So count the marker lines that a merge has beyond those of its parents, for a carry of the merge's own changes, for a merge in a folded carry, and for each merge in the fork's delta under `strategy: merge`. An ordinary commit can add a whole conflict, from the opening marker to the closing one, on purpose or by mistake. Nothing tells which, so it passes, and a note names the commit, the file and the lines.

      Two cases go by the text alone. When a resolution takes the fork's text out and leaves a conflict with the same labels in its exact place, the markers pass, and the intent check flags the fork's missing lines. Marker text that upstream deleted, or that a resolution moves to an unrelated file, fails, because no carry adds it there.
   2. *Upstream preserved.* Check missing upstream lines against deletions in the **original** carry, using the previous reviewed copy in phase 1. A resolver's deletion cannot justify itself. Report findings on `owned` paths, generated changes covered by regeneration, and paths settled by a `driver` rule as advisory notes rather than flags. A file that was renamed gets notes only if the generated or `driver` rule covers every path it had: regeneration does not rebuild what someone wrote by hand at the old path. Check `prefer-fork` and `union` output as flags like any other resolution. On driver output, `no-new-markers` stays a failure, a non-zero driver exit leaves the path to a resolver, and format-aware guarantees belong in `verify`. A [review of historical flags](research/corpus-replay.md#judged-flags) judged 16 of 37 files to contain real upstream losses.

      Check the reverse direction too. Flag lines upstream deleted that the original carry did not add, subject to the same path exceptions. Both `prefer-fork` and `union` can [restore deleted lines](research/corpus-replay.md#resurrected-lines). Compare each carry with its own parent so an earlier accepted override is charged only once. Moving one block past another reads as moving either, so a diff can show a line as the carry's addition although the carry added no copy. A line that the old parent and the original each hold once is therefore upstream's to delete, wherever the original has it: flag it when upstream has none and the result has one, with either line ending, even where Git merged both changes cleanly.

      Check a renamed file once, under its new name, through every carry that renamed or copied it. When another file has taken one of the names, check each path by itself. When the result keeps a file under the old name too, also check both names together: otherwise lines that one side replaced there can stay under the new name unnoticed. When one side copied the file it renamed, follow a name that the result still has, and report each other name that is gone. A file that upstream moved without changing it is upstream's under its new name, so flag it when the original carry kept the file and the result has nothing there. A file that changed so much over the range that Git does not pair it with its old name counts as a new file, as it does in Git's own merge, so its text stays even where the other side deleted the old file. Compare file modes, types, submodule commits and whether the file exists, because these have no lines to miss. On each carry, flag also what neither side changed and the resolution dropped. On the final tree, a kept carry's own edit explains a line missing or back even when the whole delta hides it, because upstream may have taken an earlier carry that a later one rewrites. It explains the line only where the carries together left something of their own in that place. Where they cancel out, as a carry and its revert do, upstream's text must stay, and a flag names each line that did not. Within one block that the carries still change, a line that one of them removed cannot be told from a line they rewrote.

      A clean merge needs these checks too. When one side renames a file to a name the other side added, Git may keep only one of the two files.

      Under `merge=union` Git keeps both sides of a conflict and calls the merge clean, so a line that a later carry replaced comes back beside its replacement. When the two sides of such a file conflict in a plain file merge, check it like a person's resolution. A carry can replay to nothing there because the parent has its lines beside others. Compare such a file by line. What the parent lacks of the carry's change, or still has of what the carry deleted, is a flag that a person can accept. The other attributes need no check of their own: `-merge` and `binary` end in a conflict, and a driver that Git does not know in its text merge.

      Count lines as a multiset within each upstream hunk's region. A file-wide set misses a loss when identical text survives elsewhere. The [bounded model and real Git disagree](research/engine-measurements.md#exhaustive-check-of-the-counting-rule) on some clean merges. Show the region and both versions so the resolver can judge a flag. Annotate lines introduced by neither side.

      Where text repeats, a diff pairs copies as it likes, so an added line can stand in for a lost one and half of a deleted block can come back unseen. In each file whose content a resolution decided, split the four versions at the lines that each holds exactly once, and count the copies of every line in each stretch between them. A stretch must hold what both sides' changes leave there. Flag the copies it is short of or has too many of, and name the lines around the stretch. Leave out copies that belong to a block of which another finding already names a line. Counting cannot tell these apart, so they pass:

      - A stretch that equals the base with both sides' changes applied, wherever the resolver took the copies from.
      - One or two copies of text that both sides added in the same stretch, or that both deleted there.
      - A stretch that is one copy short while another is one over, which reads as a moved line.
      - A repeated line that the original moved and upstream deleted, which reads as the original's own addition.
      - One copy more than either side has when neither side deleted one, which reads as the resolver's own text.

      Git's own merge of a file is not counted, apart from what its union driver made of a conflict. That driver can also repeat a line that stands between two conflicts, so flag there what the result has more often than both sides together. The final tree is not counted either, where the carries' separate resolutions no longer show. A file judged only there, as an output of `regenerate`, is not counted either.
   3. *Intent preserved.* Compare the original change with the replayed change, including rule output. On paths settled by a `driver` rule and generated paths that regeneration covers, per-path findings are advisory notes under the same condition as in the upstream check. On `owned` paths they stay flags: the rule keeps the fork's file whole, so a result that loses the fork's own edits there breaks the rule. Judge presence by how many copies of each line the base, original, parent and result hold, so a rewrite that two diffs pair differently does not read as a loss. Repeated lines are counted between unique ones as in the upstream check. Other upstream edits to the same file can change those counts and hide that upstream made the carry's edit too, so a block whose lines include some that are unique in the file is judged by those: an added block is kept when it sits whole in its place, and a deleted one is gone when none of its unique lines is left. A resolution can also change all line endings of a file, as `git add` does once upstream sets `text` for it. Then the file is flagged for each line it had, and nothing names a deleted line that the resolution put back. If an independent replay without custom drivers or resolution rules is clean, compare the proposal to that result on the same parent. Flag unexplained differences. For conflicts, match the edit to its original region using surrounding unchanged lines and rename information. Flag ambiguous matches, moved edits and changes lost during resolution. An empty result after a conflict still needs a decision. A [zero-context patch ID](research/engine-measurements.md#intent-check-granularity) can match an edit in another function. Use patch IDs to find candidates and `git range-diff` to show evidence. Neither alone proves intent.
   4. *Final tree.* Diff each preparation commit against its own parent, including additions, deletions, both sides of renames and mode changes. Flag every change outside that command's declared outputs. Compare the final tree with the verified replay or merge and account for every difference. A declared output permits the command to touch a path. Semantic files such as `go.mod` still need preservation checks. A dropped carry's changes are not expected in the final tree, so compare with the destination rebuilt without them. Lines that a kept carry changed too cannot be told apart, so take them as the kept carry left them, and give all of them one flag that names the paths and lists the lines missing or back there. A loss anywhere else in such a file keeps its own flag. Judge preservation of `regenerate`'s outputs only here, on the tree it rebuilt; each carry and the merge still check them for markers. An output that `regenerate` did not write still has what a resolution left there, so flag in it also what neither side changed and the result lacks. When the old upstream has a carry's change too, because upstream took it and then took it back, the fork's whole delta shows nothing in that file. Then compare what `regenerate` wrote with what the replay had made of upstream's file. Rerun marker and preservation checks on the final result, retaining earlier decisions only for identical evidence. Bind the report to that tree. A later change invalidates verification.
   5. *Repo checks.* Run the repo's required `verify` commands on the final tree even if every pick was clean. Put lint, builds and tests here. A repo can opt into bisecting failures, rerunning `regenerate` at each probe so vendored repos can build. The optional [analysis command](#advisory-checks-on-clean-picks) can point out interactions that deserve review.
   6. *PR checks.* Stage 2 reads CI results for the current PR head through the forge.

   Only `accept` records an exception. The resolver can [preview related flags and give them one reason](cli-design.md#accepting-flags). Record each flag's check, subject, affected paths, evidence, actor identity, actor kind (`person` or `agent`) and reason. A change to the input, proposal or evidence invalidates that acceptance. [What upstream did not merge](#changes-no-carry-shows) of a dropped carry is accepted for that carry and those lines, whatever else changes. Accepted flags remain visible for PR review. The repo's ordinary approval rules apply.

   Group findings by carry, or the merge, then by preparation step, with the rest of the final tree as the last group. Once the candidate is complete, call the optional [`triage` command](cli-design.md#triage-input-and-output) once per group with its failures, flags and advisory notes on stdin, including notes on clean carries. Show its explanation beside the findings. Skip empty groups. Triage cannot change a verdict, record an acceptance or trigger another round of triage. If it fails, the findings stay as they are.

   **Each sync checks only what changed since the previous one**, because the previous carries were verified and reviewed. A resolver who removes upstream content on purpose says so in that PR, and the removal becomes part of the carry. Syncs made with `auto` were never checked, so their losses sit in the baseline ([example](research/corpus-replay.md#losses-carried-in-the-baseline)). `rebasebot audit --sync` runs the check over a past sync against its own upstream range. Under `strategy: merge` it checks the [landed merge and the commits its PR added](cli-design.md#past-merge-syncs), and `audit` alone finds those merges in the branch's history. Both kinds of audit also check [the merge that landed the sync](cli-design.md#past-merge-syncs) where it is not Git's own, and `audit` names the merges of other branches that it did not check.
5. **Publish when there is work.** A changed sync gets a PR even when it needs a resolver. Tool errors, pauses, local runs and [unchanged inputs](#when-to-publish) have separate outcomes. For replay, the synthetic merge has dest and source as parents and the source tree. The carries follow it.
   - A verified chain gets a ready PR. Otherwise the PR stays marked as needing a resolver. Use a draft by default, the repo's `needs-resolver-labels`, or both. The check fails for unresolved work. A repo can require it to prevent accidental merges.
   - The note and the PR body list pending paths. A binary conflict commits the fork's version and lists both blob IDs, unless a declared rule settles it. Check 4.2 counts a binary blob as one line, so it flags the missing upstream version.
   - When dest moves, stage 1 rebuilds an open PR that holds no resolver work, because new dest commits are carries to verify. Pushes reset approvals, so `rebuild-when-dest-moves: false` waits for upstream or refresh changes.
   - The PR opens with what needs attention and the exact `rebasebot resume <PR-URL>` command for that PR. Show accepted flags and explicit drops with their reasons, then per-carry outcomes, checks, the rule or resolver behind each path, and upstream's delta on `owned` paths. Distinguish fresh conflicts from earlier resolutions. Count a carry as unchanged only after checking its edit and location.
   - Each carry that a rule, a resolver or an accepted flag changed gets two review commits under `refs/rebasebot/review/<dest-branch>/` in the rebase repo, rebuilt at every `publish`. `conflicts: <subject>` is git's merge of the original carry onto its published predecessor, markers included. `resolution: <subject>` puts the published tree on top, so GitHub's commit page shows each resolution. Under `strategy: merge` the merge's pair sits on `onto`. The PR body links one row per carry and inlines diffs only while it stays under GitHub's 65,536-character limit.
   - The publishing run posts the `rebasebot` check run ([§5](#the-check-run)).
   - Pause labels are optional, named by the repo, with no default. A pause stops only `sync`, so a person's `resume` and `publish` on a paused PR go ahead. `sync --ignore-pause` overrides it.
   - The synthetic merge's message names the upstream range, links the compare view and lists accepted flags and manual drops with actors and reasons. These decisions reach dest's history even when the carry has no new commit.
6. **Resolve in stage 2.** A person or an optional agent runs `resume <PR>`, works through the carries in order, then runs `publish`. The [CLI walkthrough](cli-design.md#a-human-going-through-one-carry-at-a-time) covers editing, dropping a carry and returning after an interruption. If a job uses agents, run one per sync because later carries can depend on earlier resolutions. Independent repos can run in parallel.
   - `next --json` returns the same evidence a person sees. `continue` takes the worktree's files and rechecks the affected chain. A manual drop also replays later carries. A changed parent invalidates a saved resolution.
   - `publish` uses the PR target and [replaces only what the session read](#what-a-publication-may-replace). If someone published or pushed meanwhile, keep local work and print the exact command to resume the updated PR. Reapply only decisions that still match. The [published session](#published-sessions) distinguishes a dropped carry from a missing one.
   - Stage 1 [leaves resolver work alone](#what-a-publication-may-replace), including work published by stage 2 and a person's merge commit, with or without a PR. Report upstream and destination movement. `resume <PR> --onto <new>` and `--dest <new>` move the PR deliberately and recheck its decisions. The report counts attempts. The job decides when an agent hands work to a person.

   Stage 1 uses no structured merge tool. Of [45 clean Mergiraf results](research/corpus-replay.md#mergiraf), 30 differed from what landed. Either result could be wrong. A resolver may use any tool under the same checks. [Migration step 5](#6-migration-in-units-that-each-prove-themselves) describes the comparison.

### Advisory checks on clean picks

A clean replay can keep every line of a carry and still break it. For example, an upstream return can bypass the code the fork added. In a [local TypeScript experiment](research/corpus-replay.md#checking-clean-picks-in-t3code), 31 possible interactions affected ten carries across five syncs. Requiring a decision on each would add work even when the code is correct.

Run the optional `analyze` command once per completed candidate after preparation. Start it at the root of an isolated checkout of the final head. It sees all surviving carries together, even when a required test fails. Defer it while conflicts, unmapped commits or an unfinished preparation command prevent a complete candidate. Disable it when no carry survives. Run it again when the inputs, analyzer or candidate change. Discard stale findings. Inspection, `verify` and publication reuse a complete answer to the same question. An unavailable one is asked again at the next check. A session that audits or replays a past sync never runs `analyze` or `triage`.

The [command contract](cli-design.md#analyzer-input-and-output) lets a language-specific tool attach a `note` to `CarryResult.checks`, even when the replay outcome is `Clean`. Under `strategy: merge` the target is the merge. A note appears in the [CLI report](cli-design.md#advisory-findings) and PR, separate from required repairs. It never affects readiness, exit codes, labels, publication decisions or the `next` queue. Other notes or triage text on an unchanged candidate update the PR text and check without a push. An optional agent can inspect the same grouped evidence. A repo that needs to enforce a rule uses `verify`.

**Text from either command is untrusted.** Keep each message on one line and show it by the rule for [text the tool did not write](#text-the-tool-did-not-write). Wherever a note is shown, say that the analysis wrote it, and refuse one that takes the name of a core check. In the terminal give triage's lines a mark of their own. Bound the notes' share of the PR body and count what is left out. Check-run annotations for notes come after those for required findings.

**Line provenance.** Supply the pinned upstream range, candidate head, preparation commits and original-to-replayed mapping. Analyzers can query Git for the paths they need. The core records origins only for cited text ranges. Keep each location tied to its commit. A line number on the upstream tip may identify different code on the PR head.

Use Git blame on the cited revision and group adjacent lines with the same origin. Map replayed commits back to the original carry. Distinguish upstream changes in range, older history, merge resolutions and preparation commits. Under `strategy: merge`, which plans no carries, name the downstream commit itself. Report `unknown` when the evidence is ambiguous or unavailable, such as past the edge of a shallow clone. Blame identifies a last edit, which may differ from the carry affected by it.

A cited range has a head location when all its lines are unchanged and together in the head's file of the same path, and the unchanged lines around them fit in only one place there. Otherwise it has none, since repeated text could match elsewhere. Annotate the PR head only at a verified head location. Link other evidence to its own revision.

### 3.3 What a repo declares

`.rebasebot.yaml` in dest holds recurring policy. A maintainer can [try a local sync without a config](cli-design.md#first-local-run). A decision about one carry belongs to that sync.

| In `.rebasebot.yaml` | In the job (CI config, flags or environment) |
|---|---|
| upstream URL and `onto` selector | schedule |
| `strategy`, `classify` | the fork to push to and any one-run exclusions |
| `rules`, `regenerate`, `refresh`, `verify`, `analyze`, `triage`, `subjects` | GitHub App ID and key, or a token |
| PR title template and labels | git identity for commits |
| | notification targets and their secrets |

Credentials are configured only in the job's flags or environment, for the forge layer. The tool has no default App. A shared OpenShift App can be a CI step that mounts its secret. Wiring the job into a company's CI stays the user's.

**The policy comes from dest.** The tool reads `.rebasebot.yaml`, drivers and scripts from dest's tip before the sync, never from the PR branch or a carry. A carry or resolution that changes them is flagged and applies from the next sync. Otherwise a carry, or a stage-2 agent, could declare a path `owned` and exempt its own loss.

The file holds the whole policy, so reading one file at one commit shows every rule a sync applied. A convention such as `UPSTREAM: <drop>:` can classify a recurring kind of change. For an individual repair, use `drop` or the job's `--exclude-commits` for this sync. Neither writes repository policy or excludes a later commit with the same subject.

A script a command names is a file in dest, read at the same tip and recorded with its blob ID, so a changed script is an input change the report names. A script another repo owns is committed to dest.

`verify`, `regenerate`, `refresh`, `analyze` and `triage` commands run in an isolated checkout of the candidate that borrows the repository's objects without copying its refs or tags. When each input exists, the environment sets `REBASEBOT_ONTO` (the pinned upstream commit), `REBASEBOT_DEST` (the destination tip) and `REBASEBOT_BASE` (the previous upstream commit the plan reproduced on) to full commit SHAs that resolve in that checkout. The checkout has the job's Git name and email, so a command can commit there. The environment holds no credentials, which stops accidents and nothing more: the command [runs as the job's user](#credentials-and-repository-commands).

Commits the tool writes take their subjects from `subjects` templates. The defaults are neutral (`rebasebot: regenerate`), with matching `classify` entries after the repo's. `recovered` names the changes that a merge commit made itself and the carry of a folded merge. The plan must classify regenerate and refresh commits as drops and recovered merge changes as carries, so `plan` refuses templates that would not.

A path is generated because the policy says so. Only paths covered by a `generated` rule and a matching output declaration can rely on regeneration.

**Ownership is per path, and the repo picks the rule.** "Fork wins" is three rules, and each fits different files ([measurements](research/corpus-replay.md#ownership-rules)). The repo declares rules, and rerere is dropped, because phase 1 already replays resolved carries and conflicts almost never recur ([measured](research/corpus-replay.md#rerere)).
- `owned` takes the fork's file whole, for files only the fork writes, including one upstream deleted. The report shows the upstream delta for review.
- `prefer-fork` resolves colliding hunks toward the fork, for shared files the fork extends. It is a proposal, checked like any resolver.
- `union`, `generated` (take upstream, then regenerate) and `driver` (git's merge-driver protocol) serve the files they fit. On paths a `driver` rule settles, `upstream-preserved` and `intent-preserved` findings are advisory notes rather than flags, `no-new-markers` remains a failure, a non-zero driver exit leaves the path to a resolver, and format-aware checks belong in `verify`.
- No rule means a normal conflict, which waits for a resolver. That includes modify/delete, since either side's answer can erase work. No path is owned unless declared.

**Onboarding starts with a local preview.** A maintainer can inspect the plan, replay and audit history before writing a config. `init` provides a starting file. Add rules only for conflicts the replay demonstrates. Use `plan --explain`, `audit` and `replay --sync` to check the choices. Include past losses in the onboarding PR for review. Configure a build in `verify` and arrange notifications for unattended jobs. An agent can help with any of these steps. A human reviews the policy.

### 3.4 Replay or merge

A repo picks `strategy: replay`, the default, or `strategy: merge` ([users](research/consumers-and-needs.md#2-flag-usage)). Merge exists because replay re-commits every carry on every sync. Neither strategy rewrites dest. Replay lands through the synthetic merge, so old carries stay in history under the new copies. Merge lands one merge commit and leaves every downstream commit as it was.

| | replay | merge |
|---|---|---|
| Unit of work | each carry | the one merge of downstream and upstream |
| `onto`, `rules`, `regenerate`, `refresh`, `verify`, `analyze`, `triage`, labels, report | yes | yes. Rules are per path, so they apply to one merge as to one carry. |
| `classify`, manual drops, exclusions and phase 1 | yes | no. Revert a downstream commit in an ordinary PR. |
| Upstream preserved | per carry and on the final tree | upstream's delta since the merge base, per hunk and on the final tree |
| Downstream preserved | original edits and their locations, then the final tree | downstream's delta since the merge base, per hunk and on the final tree |
| Stage 1 on conflict | pending carries committed with markers, PR marked as needing a resolver | the merge committed with markers in each unresolved path, PR marked as needing a resolver. A clean merge that fails verification is marked the same way. |
| Stage 2 | `next` and `continue` per carry | `next` opens the conflicted merge on `onto`, and `continue` records the resolution and rewrites the merge commit. A fix a person pushes on top of the merge folds into it, as a fix-up folds into a carry. A merge a person pushes in its place, with the destination and `onto` as parents, is taken as the resolution and verified. |
| Published shape | synthetic merge, carries, regenerate and refresh commits | one merge commit, regenerate and refresh commits |

**Rewriting dest is the repo's call.** A fork that wants linear history can publish the chain without the synthetic merge (`publish --shape linear`) and force-push it over its branch itself. Its carries are then the commits since the merge base, so phase 1 is not needed. Every clone and open PR then has to rebase, and branch protection usually forbids the push. The tool never force-pushes a dest branch. It force-pushes only its own PR branch, with a lease.

## 4. Keep, delete, change

Every flag and behavior of today's tool, with its replacement and the reason, is in the [feature map](cli-design.md#3-features-keep-replace-or-drop).

## 5. A fresh, general-purpose rebasebot in Go

The tool keeps the name `rebasebot` and replaces the Python implementation. Its job is general: keep any fork equal to upstream plus its carries, for any forge and ecosystem. OpenShift is one user. Swapping the engine inside the Python tool would be cheap, so the case for a fresh tool rests on that goal ([seam prototype](research/engine-measurements.md#why-a-fresh-tool)).

**Why Go.** Every candidate language shells out to git, because only gitoxide merges in process and it does not match git. Go's libraries fit, it ships one static binary, and rebasebot's users write Go ([language-choice.md](research/language-choice.md)). Rust is the runner-up, for a tool that cannot bring its own git.

**The core stays small.** It has four parts:
- `plan`, `replay`, `verify` and `report`, as functions over a local repo that return data. The verifier shares no code with replay or the rules and stays small enough for one person to review, so a bug that produces a wrong result cannot also hide it. CI fails if `verify` imports `plan` or `replay`. One path matcher serves rules and checks, so they agree on which paths are `owned`, `generated` and `driver`.
- a state directory that makes every session resumable.
- repository policy and commands, including `classify`, rules, merge drivers, `regenerate`, `refresh`, `verify`, `analyze`, `triage` and `notify`.
- a forge layer, GitHub first, behind an interface for PRs, labels and checks.

The core knows no ecosystem, forge convention or company. Anything specific to Go, Kubernetes or OpenShift is configuration. Repo commands run in the job's image, so a repo's toolchain is not tied to rebasebot releases.

**Git.** The image pins a Git version. Every command refuses a Git older than 2.49, whose `merge-tree --stdin` holds its answers until its input ends and so hangs a replay. Use fully qualified refs and NUL-delimited plumbing for paths and records. Explicitly fetch the notes and [session refs](#published-sessions) that Git's default refspec skips. Use full history and blobs for the required refs. Merge bases and phase 1 need history back to the previous sync. In a shallow clone that ends earlier, upstream's commits look like the fork's, so plan refuses it and prints the `git fetch` that deepens it. A clone deep enough for the previous sync works. When only the content can show that a merge was a sync, the clone also has to reach the commit where the two sides of that merge parted. A [blob-less clone](research/engine-measurements.md#blob-less-clone) would need credentials during replay. CI can reuse an existing clone.

<a id="credentials-and-repository-commands"></a>
**Each step holds only the credentials it needs.** Repo commands, drivers and the agent run code the tool did not write, and an App key can mint tokens for every repo the App is installed on. Credentials stay scoped per remote (#82). `verify`, `regenerate`, `refresh`, `analyze` and `triage` receive only an allowlisted tool environment and the sync's pinned commit SHAs (`REBASEBOT_ONTO`, `REBASEBOT_DEST`, `REBASEBOT_BASE`, each set only when present), in an isolated checkout with no copied refs or tags.

That is no separation from the credentials. A command runs as the same user as rebasebot, so it can read the environment of the shell or CI step that started it, key files and a token in `.git/config`. Hiding rebasebot's own process would leave all of those. Only a step without credentials separates them. The job picks the separation, with the same commands:
- One container with every credential. Every repo command can read them.
- `sync --no-publish` with no secrets, then `publish` with forge credentials and no repo commands, [each in its own container and clone](../../README.md#keep-credentials-away-from-repository-commands). The second clone matters: a repo command can write to the first one's `.git/config`, where `core.sshCommand` or a `url.<base>.pushInsteadOf` with an `ext::` address names a program that Git runs in the publishing step. `publish` runs no repo command, takes the saved session as data, and leaves alone a PR that a person paused or repaired since. A stage-2 agent step holds only the model key.
- In Prow, where steps cannot hand a replayed tree on, an earlier step that runs no repo code mints two one-hour tokens. One pushes only to the rebase repo, and one is limited to dest's PRs and checks. Repo commands can read both, but not the key that minted them.

**GitHub first, with a forge interface from the start.** Every dest is on GitHub today, so a second real forge would be speculative. Some choices cost little now and a rewrite later:
- Git retains the published inputs and decisions. The forge supplies the PR's identity, target, current head and checks.
- Findings are forge-neutral: path, line, level and message. A forge with no line-level API puts them in the PR description.
- Draft PRs, labels and annotations are optional. A commit status and a PR description are the minimum.
- The PR must land without rewriting its commits, because notes and phase 1 key on carry SHAs. The report warns when dest does not allow merge commits.
- A `local` forge over a bare repo writes the PR and its check to files. Tests and every `--dry-run` use it, so dry runs need no credentials.

### Published sessions

A fresh `resume` or `verify --pr` starts with the PR URL, or `resume` with the branch when no PR is open. Look up the head repo, branch and base. Fetch the branch and its session record at `refs/rebasebot/heads/<head-branch>` from the head repo. The record identifies the sync ID and publication revision to fetch along with the notes. Check that the manifest names the same target. The manifest for a publication records the published head, pinned inputs, original-to-replayed commit mapping, dropped and pending carries, decisions, checks and target. A hand push is a change to that recorded head. Show any unmapped commits for [explicit repair](cli-design.md#what-continue-accepts).

Keep the manifest and original inputs under `refs/rebasebot/sync/<sync-id>/`. Use distinct revisions for each publication. Pin required commits outside the published ancestry with real refs. Snapshot the policy and the scripts it names. A [SHA in note text](research/git-builtins-and-jj.md#8-other-git-mechanisms-worth-using) cannot keep a commit reachable. Retain the inputs while the PR can be resumed. Never substitute today's branch tip, policy or script for a missing input.

Write the immutable inputs and manifest before updating the branch. Advance the branch and its session record together under leases, atomically where supported. Otherwise reconcile a partial push by matching the observed head to its prepared revision before proceeding. A failed lease preserves local work. If the publication cannot be identified or an input is missing, stop with the missing ref and recovery instructions. A retry can restore a ref from a verified local copy. No check passes on incomplete evidence.

### What a publication may replace

Replacing what a branch holds must lose nobody's work. This rule covers every command that writes a published branch, and it goes by the branch and its session record on the remote. The PR body can be behind both, since it is written last.

- *Nobody waits for the branch.* It is gone, or what rebasebot last published there is over: it landed, or a PR that showed it was merged or closed. Anyone may replace it.
- *It is rebasebot's own output.* Its head is the published one and its session holds no active decision of a person or agent. Anyone may replace it. This is how scheduled runs keep a PR current without help. Once the branch had a PR and none is open, commits that people pushed do not change this, because they [stay on a ref](#kept-commits).
- *It holds someone's work.* A command that runs unattended leaves it as it is, exits 0 and prints the command that continues that work. That is `sync --to`, and `publish` from a session that never read the branch and has no decisions of its own. No flag changes this.
- *A session with decisions of its own* may also replace exactly the head and the record it last read, because it then holds their decisions. A session that never read the branch may do so only if it holds every decision published there and nobody pushed since. Otherwise `publish` pushes nothing and prints the `resume` command that brings the missing work in.

A branch that rebasebot never published is refused, whoever asks.

<a id="kept-commits"></a>
**A publication never takes the last ref from a commit that somebody pushed.** If it left the branch of a closed PR alone, every later sync would stop there, and the job would stay green. If it replaced the branch as it is, a commit pushed there would be gone. So before it replaces a head that rebasebot did not publish, it gives that head a ref.

- When all that people pushed there has landed, the head joins the pinned heads under `refs/rebasebot/sync/<sync-id>/heads/`.
- Otherwise the head goes to `refs/rebasebot/kept/<branch>/<commit>`, in the same atomic push that replaces the branch, so if it cannot be saved, nothing is replaced. The ref is a tag object whose message names the PR and lists the commits. This holds for commits that were folded into a carry too, because a person can take a fold back or close the PR that has it.

The list has every commit that the head reaches and that somebody else made, also one that arrived through a merge of another branch. It leaves out what rebasebot published in any revision, what is in upstream, in the destination or in a merged PR of the branch, and commits that change nothing. A merge changes nothing when it is what Git makes of its parents, or takes one of them as it is.

Each publication reads the kept refs of its branch and asks of every commit on them whether the change is in the PR or in its base branch. It is there in one of three cases:

- the commit landed, as it is or as a copy;
- Git finds nothing to add when it applies the change to the published tree, or to the tree of the base branch;
- a decision that applies folds it into a carry, or did when that carry landed, and the carry still holds some of the change. The session's decisions say so while the PR is open, and the review notes on the landed commits afterwards. A later edit of a carry inherits the list of what was folded into it, so the list alone does not show that a person took the change out again.

The output, the JSON report (`publish.kept`) and the PR name the commits that are in none of them, with their number and their ref. A commit that is folded in is no longer named, and it is named again when the fold is undone. When rebasebot cannot tell, it names the commit. `publish.kept` belongs to a run that published or that found its publication unchanged, so read it together with `publish.action`.

rebasebot never deletes a kept ref. `git ls-remote <remote> 'refs/rebasebot/kept/*'` lists them all, also those whose commits are back in a PR.

This needs no permission beyond those for the session refs and the branch. A kept ref is not under `refs/heads/` or `refs/tags/`. So it cannot be the head of a PR, and it starts no GitHub workflow, whose `push` and `create` events are for branches and tags.

Two checkouts number their decisions independently, so rebasebot compares what was decided and never the ID. When `resume` finds local decisions that the branch lacks, it applies both. One that either side undid stays undone. Where both resolved the same carry, it says which resolution applies and where the other one is kept. A publication that no longer applies a published decision names it, together with the revision that still holds it.

### Whether a PR may merge on its own

rebasebot decides and a workflow obeys. rebasebot merges no PR and turns auto-merge neither on nor off, so how a PR merges stays with the repository. The outcome of a run cannot stand in for the decision, because it is about the run's own attempt. When the run leaves a PR alone, the PR holds something else. So each command that publishes, or that leaves a branch as it is, answers for the open PR itself.

Some reasons hold a PR under any policy:

- no PR is open (`no-pr`);
- its session is not `ready`, or a commit on its branch is in no carry (`not-ready`);
- it carries a pause label (`paused`), or it is a draft although its session is ready (`draft`);
- its head is not the one that rebasebot published (`pushed`), because nobody checked that one;
- rebasebot cannot tell (`unknown`): the PR has no record, its session cannot be read, or the command failed.

`pr.hold-auto-merge` lists the others. A list replaces the default, and an empty one holds for none of them.

- `kept-commits`, the default: the PR [lacks commits that people pushed](#kept-commits).
- `resolutions`: a person or an agent resolved or edited a carry, or the merge.
- `accepted-findings`: a person or an agent accepted a finding.
- `dropped-carries`: a person or an agent dropped a carry, also with `--exclude-commits`. Carries that the plan leaves out are not meant, such as those that `classify` tags or that upstream has.

The last three go by the decisions that apply in the session, so one that was undone or went stale holds nothing. Regrouped commits are not a condition, because the result is checked like any other.

For a PR that a run wrote, the session is its own. For one that it left alone, it reads the session published on the branch and the kept refs, and takes the policy from the destination as it is now. The PR text is as old as the last publication, so a workflow goes by the run and not by the text.

Auto-merge that an earlier run turned on stays on when a new head is pushed. The workflow therefore has to turn it off when the answer is no, also after a failed run, because the push can come before the failure. Until that step runs, GitHub still waits for the required checks of the new head.

### When to publish

Decide whether a sync is needed **before** constructing a synthetic merge. Its first parent changes when the previous PR lands, so even an identical stack would acquire new commit IDs.

- For an open PR, compare pinned inputs with its [record](#the-pr-record). With unchanged inputs and no refresh, avoid fetching objects if the refs and forge record suffice. Still reconcile managed fields. If the effective plan changes, update the head even when the tree is identical. Removing a dependency carry can leave the same files after regeneration (#107).
- With no open PR, recognize the last landed sync by its history and recorded inputs. Compare the selected upstream, effective ordered carries, policy and script revisions with what landed. Normalize replayed SHAs through the recorded mapping. A landing merge alone creates no work. If these inputs match and refresh has no delta, return `up-to-date`. If the record is unavailable, inspect history and the effective plan before deciding.
- Explicit exclusions, a changed plan or an explicit `sync --force-rebase` can require replay even when upstream is already an ancestor. This covers a reverted release (#110). To move to an older upstream commit, require both `--force-rebase` and an explicit `--onto`. Save that choice with the pinned input for a later `publish`. Normal verification, pause and lease rules still apply. A forced replay never authorizes a push to dest.

### The check run

The publisher posts the `rebasebot` check for the exact head verified. It passes only if all required inputs are available, no work is pending, no check failed and every flag is fixed or accepted. Count accepted flags by actor. Annotate lost, resurrected and conflicted lines and accepted flags, then analyzer notes at their head locations, up to 50 annotations per request. Quote a lost line at its former location. A finding about several paths gets an annotation on each, with its first lines. The summary lists every open finding with its paths, evidence and first lines, because an annotation needs a path and a failed command or an empty carry has none. The PR body has the same list, since a commit status holds 140 characters. A carry that waits for another and the final tree of a pending sync are left out of the list, because settling the conflict changes them. Tide counts check runs [source: kubernetes-sigs/prow `checkRunToContext`]. A hand-pushed head needs `publish` or a presubmit running `rebasebot verify --pr <url>`. Without Checks write, post a commit status with the summary.

### The PR record

A hidden comment in the managed PR body section records the labels the tool added, title, body section, check run, published head, sync ID, session revision, inputs and whether a resolver contributed. Reconcile only the fields the tool owns. Report other drift. Once the PR verifies, remove only the tool's own labels so a person's hold stays. On a PR without a record, replace the title only if it equals the template's. A Jira key a person added survives (#38).

### Text the tool did not write

Carry subjects, author names, reasons, paths, ref names and command output come from commits, repo commands and forges. Show each as written. None may notify anyone, link anywhere or change the page around it.

- **PR body and check.** Put it in a code span, where GitHub reads no Markdown, HTML, mention or reference. Escape `|` in a table cell. Use a fence longer than any run of backticks inside. A reason made only of plain words may stay prose. A zero-width joiner splits `<!--` and `-->`, so no text can form the markers of the managed section or the hidden record.
- **Commit messages the tool writes.** Git hosts link and notify from these too, and they have no code spans. A zero-width joiner after `@`, `#`, `GH-` and `://` keeps the text readable and inert. Replayed carries keep their own messages exactly.
- **Slack.** Escape `&`, `<` and `>`, and show the text as code unless it is only plain words.
- **Terminal.** Keep tabs, drop colour codes and show every other control or invisible formatting character as an escape such as `\x1b`. A report is written line by line, so a line break inside a file name or a message shows as `\n` and cannot start a line of its own. A suggested command writes such a name as a `$'...'` word, which bash and zsh read as the same name. The printer does this in one place. Errors keep their line breaks, because Git's own messages have them. `--json` stays exact.

`pr.title` is the repo's own text and stays exact, because jobs parse it.

### The forge layer reconciles on every run

Each rule fixes a bug in today's tool and gets a test against the `local` forge and a GitHub fake:
- Find the PR by head branch whether or not the run pushed, create it if missing, and restore drifted fields the record names (#30, #53).
- After a push, wait with a bounded retry until the forge reports the new head (#44).
- Name the head repo by owner and name (#51, #52).
- Never reopen a closed PR. While a run would publish the head a person closed, it reports `up-to-date`. New inputs open a new PR that links the closed one (#53).
- Every outcome has an exact report entry, with no PR URL when no PR exists (#74).

Gerrit is out of scope. It reviews one change per commit, so the PR-as-state design does not carry over.

### Invariants come before code

Build the suite before the engine. Exercise small histories with the pinned Git binary and compare them with the [bounded model](research/language-choice.md#2b-corpus-spike-gix-against-batch-git). Each case has an observable outcome.

- *Upstream preserved.* Check missing and resurrected lines, including repeated text, known misses and the [clean Git counterexample](research/engine-measurements.md#exhaustive-check-of-the-counting-rule). Record where the model and Git differ. Add a carry, revert it, let upstream add the same text, and require the text to stay or a flag to name it. Move a patched file into a generated directory and require a flag for the patch.
- *Intent preserved.* Keep a live carry after upstream applied and reverted it. Flag an edit moved from one function to another despite an equal patch ID. Flag a rule that empties a nonempty carry. Under `strategy: merge`, check downstream's delta per hunk.
- *Clean replay, broken behavior.* Plant an early return that skips a carry, a change to the meaning of a field it reads and a new list missing a fork entry. Require a clean Git replay in each case. Run a focused test that passes before the change, fails on the broken result and passes after repair. A failing test blocks readiness even when analysis returns no findings.
- *Advisory findings.* Give a clean carry two notes. Check that the PR shows both under the right original commit, triage runs once and `next` skips it. Shift a cited line during replay and check the annotation against the head. An unavailable analyzer leaves a visible diagnostic, and hostile text from either command stays text in the PR body, the check, the hidden record and the terminal. With no findings, make no triage calls.
- *Final tree verified.* A repeatable generator or refresh that erases a protected change must block readiness. A repo without generated content needs no regeneration command.
- *Determinism.* The same pinned inputs produce the same unsigned commits, including dates and regenerated output. Isolate changes from external refresh inputs in a separate commit.
- *The plan reproduces the fork.* Before applying new drops, replay the original inventory with recovered merge changes onto `source_old`. Account separately for generated paths and previous preparation output. Compare with dest and require evidence for each subsequent omission. Generate histories in which people land syncs in unusual ways: a replay branch under a sync's title, a squash, a rebase, a revert, a move to another release line. Let branches of the fork change the same lines. Each commit of the fork must be a carry, be in the new upstream or be named by a check.
- *The published branch reproduces the plan.* Planning a landed sync returns its surviving carries in order. Preparation commits are drops. A manual drop survives a retry and fresh resume, can be undone before publication and leaves no rule matching a later commit.
- *Fresh resume.* Move or delete the upstream branch the sync read, then resume and verify from a clean clone. The original diff must remain available. Removing a required input ref must block verification.
- *Resolutions are scoped.* An unchanged parent permits reuse only for the same original carry. Change the parent tree on other lines and require the resolution, merged forward, to pass every check on the new parent. Change it on the resolved lines and require a new decision. Change a flagged path and require a new acceptance. Changes elsewhere keep the acceptance.
- *Every open finding is shown.* Drop a carry whose lines a kept one changed too. The check must annotate every path that an open finding is about, and its text must name each finding.
- *An audit says what it did not check.* Land a sync with a merge that somebody resolved and drop one of its lines there. The audit of the sync must name the line. Merge an upstream release by hand into the fork. An audit against upstream's main branch must list that merge as not checked, with the command that checks it.
- *Publication converges.* Run twice, merge the PR and poll twice more. No duplicate PR or push occurs. A history-only exclusion still updates an open PR. A stale lease leaves both the remote head and local repair intact.
- *Published work survives.* Two people and a scheduled job work on one branch in a random order, while PRs close, merge, reopen or never open, people push to their branches, merge other branches into them, fold commits in and take them out again, and any push or request fails. No active published decision disappears unless the person whose command removed it was told. Every pushed commit stays on a ref, and a publication names exactly those whose change neither its PR nor the base branch has. The job replaces its own untouched output and the branch of a PR that is over, and nothing else (`TestPublishing`).

What landed is not proof of what is correct, so metamorphic tests check how two runs relate. Swapping two carries that touch no common path leaves the final tree unchanged. An upstream commit that touches no carried path changes no carry's checks.

## 6. Migration, in units that each prove themselves

The Python tool is not changed. Consumers migrate either way, because removing `auto` changes 61 of 62 release jobs. Behavior carries over, not code: the Python tests, #89's tests and #95's histories become acceptance cases.

**The converter carries the old flags, not the core.** The core has no switch that restores Python behavior. `rebasebot-convert`, a separate program that imports the core's policy parser and that nothing in the core imports, reads a job's Python configuration without running it. It writes the `.rebasebot.yaml`, the `sync` command, and a report. The report starts with what the job needs before its first run: the new image, write access to checks or commit statuses, and the end of the Python job's PR branch, which the first sync would refuse to overwrite. It then puts each flag in one of three groups:

- converted exactly;
- converted with a behavior difference, which it states. The most common is `--conflict-policy auto`: a sync that Python finished with `-Xtheirs` now stops for a person;
- not converted, with the reason and what a person should do. Examples are a hook script held in another repo, a second App for the rebase repo, `--exclude-commits` and a source ref the job computes in a way the converter cannot follow.

It emits a rule only where a flag's documented behavior implies one, and lists anything else as a suggestion. It is removed with the Python implementation.

1. **Invariants suite.** *Check:* it fails for the right reasons against a stub replay.
2. **Engine and report, offline**, run against the corpus. *Check:* the suite passes, per-carry outcomes reproduce the research harness, the TLS case and the 16 judged losses are flagged, and `audit` finds the TLS loss on `main`.
3. **Shadow reports.** Run `audit` and `replay` after the Python run in existing jobs, attaching `report.json`. Nothing is published. *Check:* each job's next run produces a report that matches or explains every difference.
4. **Stage 1 and stage 2.** Replay the TLS sync and a conflicted mcp-lifecycle-operator merge into scratch forks. Resume each from a fresh checkout and republish as ready. Run the [guide-free repair test](cli-design.md#acceptance-test) with a maintainer unfamiliar with rebasebot.
5. **Measure resolvers before recommending one.** Freeze all cases that need attention after running the actual stage 1 policy. Include conflicts, flags and failed checks. Select cases before trying either resolver. Run the same cases with an agent alone and with Mergiraf's proposal in the packet. Score verification, builds and differences from what landed. Report unmatched carries separately. The [historical counts](research/corpus-replay.md#syncs-that-need-a-resolver) illustrate how selection changes the sample. Publish scores with any recommendation.

   Evaluate advisory checks separately on clean replays. Freeze a held-out set of new breaks and harmless changes before tuning checks. Include cases from another fork. Compare required checks alone, checks with analysis and analysis with focused agent review. Count additional confirmed breaks, missed breaks, incorrect warnings and the carries sent for review. Record runtime and model cost per sync. Keep the [three development cases](research/corpus-replay.md#checking-clean-picks-in-t3code) out of the held-out results.
6. **Keep the Python image** until no job uses it. Convert each job with `rebasebot-convert`, replay its past syncs under the generated policy, settle the items it could not convert, and move the job's output handling by hand. Check the Python suite's behaviors against the new tool and explain intentional differences.
7. **Move consumers in order of readiness.** Start with t3code and its stage 2 agent. For OADP, preserve [pre-replay tag verification](cli-design.md#preflight-for-pinned-releases) before mapping preparation hooks to `regenerate` and `refresh`, and commit the shared hook scripts to each destination that uses them. Test that a moved tag aborts before replay. The two merge-strategy jobs can move early. Move the remaining release jobs one repo at a time with human review of any config. Check the human time spent on each repo's next sync.
8. **Retire the Python implementation**, and the converter with it, once no job calls it.

## 7. Risks

- **`auto` keeps losing upstream content until each repo moves.** Shadow reports show each loss from the first run.
- **`owned` hides upstream changes on its paths by design.** It is opt-in per path, and the PR body always shows upstream's delta there.
- **The ground truth is partly circular.** What landed was often the bot's own output, so the automation numbers are upper bounds ([caveat](research/corpus-replay.md#ground-truth)).
- **Repo code runs near credentials.** In one container, upstream code and the agent can read the forge key, as hooks do today. A narrowed token expires after an hour, so a longer stage-2 run publishes from a later step.
- **A fresh tool can regress behavior the old one handled quietly.** The old suite is the acceptance spec, and shadow reports run before any job moves.
- **Private consumers are invisible to the survey.** The Python image stays published, and a deprecation notice in its output names the replacement.
