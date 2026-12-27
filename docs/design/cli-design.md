# CLI contract

Use the [README](../../README.md#inspect-a-fork) for a first sync, `rebasebot help --all` for the supported flags and [the design](design.md) for the guarantees behind each operation. A maintainer starting from a PR should be able to finish a repair using the commands printed by the tool.

## 1. Running a job

A scheduled job fetches the destination and upstream, resolves the upstream input and runs `sync`. The [credential boundary](../../README.md#keep-credentials-away-from-repository-commands) determines whether to publish in a separate checkout. Use `--no-publish` to save a local result. A dry run previews an operation without saving decisions or publishing.

### Preflight for pinned releases

When a job pins both a release tag and an expected commit, validate the tag before replay or preparation. Fetch from the expected upstream, resolve annotated tags to commits and pass the verified SHA to the tool. A later tag move cannot change the run.

```sh
set -eu
git fetch --no-tags upstream "refs/tags/${tag}"
actual=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
if [ "$actual" != "$expected_sha" ]; then
    printf 'Tag %s resolved to %s, expected %s\n' "$tag" "$actual" "$expected_sha" >&2
    exit 1
fi
rebasebot sync --onto "$actual" --no-publish --json --exit-code
```

### Exit codes and outcomes

A wrapper should read the JSON outcome. A successful command can leave work for a resolver.

| Outcome | `sync` | `sync --exit-code` | Job action |
|---|---:|---:|---|
| `ready` | 0 | 0 | Check what was published before acting on the PR. |
| `up-to-date` | 0 | 0 | No new sync to merge. |
| `paused` | 0 | 0 | Respect the pause label and leave the open PR alone. |
| `needs-resolver` | 0 | 2 | Hand off the PR or local session. |
| `verification-failed` | 0 | 3 | Inspect open flags and failed checks. |
| `error` | 1 | 1 | Fix the job. Inspect `publish` in case a push succeeded before the error. |

`continue`, a recorded `drop` or `accept`, and an applied `arrange` return the resulting session's code. A 2 or 3 can mean the edit was saved successfully. `replay --stop-at` also returns 2 at a requested stop. Read-only inspection such as `status` and `report` exits 0 on success. A stale publication lease exits 1.

`--json` gives a compact report. Add `--full` for the plan, results, findings and decisions. A sync sends the full report on standard input to each `--notify` command, including on operational failure. Dry runs send nothing. A sender failure is logged separately and leaves the outcome unchanged. Use `rebasebot-notify-slack` with a webhook file and `--on` to suppress routine no-op messages.

### Merging the PR from a job

Rebasebot leaves merging to the caller. Before enabling automatic merge, require a `ready` result, `publish.action` of `pushed` or `unchanged`, an explicitly empty `publish.kept` list and a non-draft `publish.pr` for the intended destination. Read the current base, labels, head and required checks again. Bind the merge to `publish.head`. If a later run fails or these checks no longer hold, disable automatic merge.

## 2. Repairing a session

`sync` and `resume` bind the calling worktree to a session. Use `status --all` to list sessions and a printed `--state-dir` command to disambiguate. A local restart keeps unsaved edits. A fresh clone needs the PR or branch and can recover the [published revision](design.md#published-sessions).

```sh
rebasebot resume https://github.com/org/repo/pull/123
rebasebot status
rebasebot next
rebasebot show
```

Work in the directory printed by `next`. After each repair, inspect the result of `continue` and follow its next action. Use `publish --dry-run` to preview the update and `publish` to send it to the original target. If a push succeeded before PR creation failed, resume the branch directly, for example `rebasebot resume origin/rebase/main`.

### What `continue` accepts

| Worktree state | Result |
|---|---|
| Edits to tracked files | Saves the edits. Changes outside the original intent can raise flags. |
| New files | Includes staged files. Lists and leaves out untracked files. |
| Conflict without markers | Follow the printed commands to stage a side, remove the file or choose a submodule commit. |
| No change | Requires an explicit `--allow-unchanged`. Unresolved paths and new conflict markers still block readiness. |
| Commits descended from the repair starting point | Folds the edits into the carry. Use `arrange` to change the message or order. |
| Unrelated checkout or unfinished Git operation | Refuses the repair. Preserve any edits before using the suggested reset command. |
| Missing worktree | Run `next` to recreate it. |

To change an earlier carry, run `edit <carry>`. Replaying the suffix can reopen a later resolution that overlaps the edit. Review the named paths. A moved remote branch does not change pinned inputs. Use `resume <PR> --dest <new>` or `resume <PR> --onto <new>` for an explicit move.

When a reviewer pushes a fix, inspect it before using `edit <carry> --fold-in <commit>`. Check the diff and run `continue`. Never silently discard an unmapped change. For merge strategy the repair target is the destination commit. See [what publication may replace](design.md#what-a-publication-may-replace).

### Dropping a carry

`drop` previews the active carry and affected dependents. Record the omission with `drop <carry> --reason <text>`. Restore its position with `drop --undo <carry>`. Recheck the affected suffix, preparation and final tree after either operation.

For a one-run exclusion, `sync` and `replay` accept `--exclude-commits <sha>,<sha> --reason <text>`. Each prefix must select one original carry. A routine sync with nothing to replay refuses exclusions. Rebuilding an already reachable release requires `sync --force-rebase --onto <commit>`. A later commit with the same subject remains eligible. Use repository policy for recurring conventions.

### Accepting flags

- **Notes** invite inspection and leave readiness unchanged. Compact JSON counts them as `review_notes`.
- **Flags** require repair or an explicit acceptance. Preview with `accept --flag <id>`. Repeat `--flag` to select related findings or use `--check` for a single match on the active carry. Record a reason for the whole selection. A stale or invalid selection must leave every flag untouched.
- **Failures and pending conflicts** require a fix. Acceptance cannot clear them.

The recorded actor and reason belong to the finding's evidence. A path-specific acceptance can survive an unrelated edit. A changed proposal on that path generally requires another decision. A final-tree flag covered by accepted findings of the same check and path needs no further decision only when every line is covered. For a dropped workaround, an acceptance can still apply when fewer of the same lines are missing.

## 3. Investigating history

Use [audit and historical replay](../../README.md#investigate-a-past-sync) to distinguish what landed from what Git would do today. Historical runs use the old destination's policy without executing its commands or custom drivers.

- **Merge syncs.** Parent order alone is ambiguous. Use upstream ancestry, the recorded range, destination history or the synthetic merge's tree to identify the sides. Supply `--onto` when needed. A squash cannot recover the two inputs. The PR landing bounds follow-up commits. Use `--landed` to identify the last commit when that boundary is missing.
- **Replay syncs.** Audit pairs originals with landed commits by author email and date, then by subject and author email in order. Examine `inventory` findings for missing or unexpected commits. A squash or an edit already present can explain a missing partner.
- **Vendored modules.** Audit groups changes under `vendored-modules` only when module metadata and file contents explain the transition. A version bump alone cannot explain a lost fork patch. An unlisted file, a locally patched file or a missing file in a package still vendored needs individual review.

## 4. Repo configuration

Commit `.rebasebot.yaml` to the destination. `rebasebot init` writes a commented skeleton. Unknown or duplicate keys, aliases and values of the wrong type stop the run. The example uses replay and OpenShift-style subjects. Adapt paths, scripts and labels to the fork.

```yaml
upstream: https://github.com/kubernetes/cloud-provider-aws
onto: latest-branch:release-*          # or latest-tag:v*, a ref, or --onto "$(cmd)" at the CLI
strategy: replay                       # or merge
classify:                              # first matching entry wins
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

### Selecting commits and paths

`upstream` names the repository. `onto` selects a fetched ref, a branch matching `latest-branch:<glob>` or a tag matching `latest-tag:<glob>`. An explicit `--onto` overrides it for one run.

The default `strategy: replay` applies the first matching `classify` entry to each commit. Choose a subject expression or a case-insensitive trailer key. Unmatched commits remain carries. A `drop` still participates in reproducing the destination. An `upstream-pr` rule retires a workaround only when the selected upstream history contains the merge of at least one listed PR. The plan recognizes merge subjects beginning with `Merge pull request #N from` and squash subjects ending in `(#N)`. A trailer without a number cannot match that rule. Check the result with `plan --explain`.

With `strategy: merge` the downstream changes form one unit. Omit `classify` and `subjects.recovered`. This strategy rejects individual exclusions, forced replay, `drop`, `arrange` and linear publication. Revert an unwanted fork change through a separate PR.

The first matching path rule proposes a resolution for a conflict. An unsupported conflict stays open.

| Rule | What to review |
|---|---|
| `owned` | Takes the fork's whole version, including a deletion. Review the upstream delta. Upstream loss is advisory here. |
| `prefer-fork` | Favors the fork in colliding text hunks. The usual loss and intent checks still apply. |
| `union` | Keeps lines from both sides. Check for duplicate declarations or obsolete entries. |
| `generated` | Requires matching `regenerate.outputs` to rebuild the path. Review the prepared tree. |
| `driver` | Reads the base, upstream and carry versions as `%O`, `%A` and `%B`. Write the result to `%A`. Exit 1 leaves the conflict open. |

Line-level loss and intent findings can be advisory on driver results and regenerated files. New conflict markers still fail verification. A path in `outputs` alone keeps its ordinary checks. For example, check a union of `go.mod` after `go mod tidy`. Use [required repository checks](../../README.md#required-checks) to test semantics.

### Preparation and publication

`regenerate` derives files from the candidate. `refresh` can pull in external changes even when upstream has not moved. Each command declares the paths it may write. Name ignored files explicitly or under a directory such as `vendor/**`. A wildcard alone such as `**` allows broad changes without adding every ignored cache. Custom preparation commit subjects need a matching `drop` classification so the next replay rebuilds those outputs.

Keep job-specific title conventions in `pr.title`. A pause label stops a scheduled `sync --to` unless the operator supplies `--ignore-pause`. It also stops publication from a session that never read that PR. A resolver can resume the PR and publish a repair. Keep pause labels separate from labels the tool adds to request a resolver.

## Acceptance test

Give a maintainer unfamiliar with rebasebot a conflicted test PR and a checkout with the tool installed. Starting with the PR text alone, can they find the file, recover an interrupted edit with `status`, fix a flagged loss, preview and undo a drop, and publish to the original PR? Ask them to identify which changes are local and which reached the PR. Repeat with an intentional drop and a stale lease. Exercise the same decisions through JSON without prompts. Needing outside instructions, losing work or updating another branch fails the test.
