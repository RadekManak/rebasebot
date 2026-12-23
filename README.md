# rebasebot

Rebasebot replays a fork's commits onto a new upstream commit. It checks which upstream changes survived and whether each fork change still applies. A fork commit that needs to survive the sync is called a *carry*.

It saves candidate commits and decisions in Git's shared directory. Repairs use a separate worktree. The original branch, index and working files stay in place. Nothing leaves the checkout until `sync --to`, `publish` or `push`.

## Install

No release or image is published yet, so build from a clone. The programs need Git 2.49 or later at run time.

```sh
go build -o ~/.local/bin/ ./cmd/...   # rebasebot, rebasebot-notify-slack and rebasebot-convert
rebasebot version
```

`rebasebot version` prints the release, commit and Go version. For jobs, build the container image. It holds `rebasebot`, `rebasebot-notify-slack` and the Git, Go, make, jq and Python that a repository's commands usually call.

```sh
podman build -t localhost/rebasebot -f packaging/Containerfile .
hack/try-image.sh localhost/rebasebot   # a whole sync, offline, as a random user
```

`hack/release.sh <empty dir>` builds reproducible static binaries for Linux and macOS. [Packaging](docs/packaging.md) covers the image's contents, how to extend it and what publishing has to do.

## Try a conflict

Run this from the source checkout with Go 1.26 or later and Git 2.49 or later.

```sh
hack/try-repair.sh
```

The script builds rebasebot and prints two commands to start a local sync in a disposable fork. Every run creates a separate directory under `.scratch/try-repair/repo/`. The fork has no remote. Its first carry conflicts with an upstream timeout change. A second carry touches the same file.

## Inspect a fork

[Install](#install) rebasebot. In the fork, check out the destination branch. Choose an upstream ref or commit already present in the repository. These commands use `upstream/main`.

**Use trusted repositories.** A sync can run the destination's [required checks](#required-checks) on code from both branches with your local permissions. Use an isolated environment without credentials for unfamiliar code.

```sh
rebasebot plan --onto upstream/main --explain
rebasebot sync --onto upstream/main --no-publish
```

The plan checks that replaying the original carries onto the previous upstream tree reproduces the destination. A mismatch stops the sync. Otherwise, rebasebot tries every carry and records which later changes depend on unresolved files.

If the destination already contains the upstream commit, a routine sync stops without writing a session. Add `--force-rebase` to `sync` to rebuild the carries anyway.

Run `rebasebot status` for the next step, `rebasebot report` for the saved result and `rebasebot verify` to check the candidate again. Sessions are shared by every worktree of the repository, but `sync` and `resume` bind the worktree they run in to the session they save, so later commands there need no `--state-dir`. In a worktree bound to no session, if several sessions match, use one of the printed `--state-dir` commands. Publishing or resuming a newer session for a PR branch removes older sessions for the same branch, except one with an open repair worktree; their saved resolutions and backups stay under `refs/rebasebot/`. If the PR's base branch moves while you work, `resume` and `status` warn; `rebasebot resume <PR> --dest <new>` moves the session onto it and keeps every decision the move does not overlap.

For automation, add `--json --exit-code` to `sync`. `--json` prints a compact report with the outcome, carry counts, open checks, session and next actions; add `--full` for the plan, every result, check and decision. `--notify` commands always get the full report. Exit 0 means ready or already up to date. Exit 1 means the command could not run, 2 means a resolver is needed, and 3 means a check needs attention. Without `--exit-code`, a completed sync returns 0 even when it needs attention.

If someone pushes to the branch of a PR that is merged or closed, the next sync with `--to` replaces the branch, saves their commits on the remote under `refs/rebasebot/kept/<branch>/` and opens a new PR. The output, `publish.kept` in the JSON report and every PR from that branch name the commits that the PR lacks. To bring one back, fold it into its carry with `rebasebot edit <carry> --fold-in <commit>` or open a PR of its own. If nobody needs them, delete the ref.

## Repair a sync

`rebasebot next` opens the first carry that needs work. Edit the files it names under `.rebasebot/wt/`. Run `rebasebot show` for the original change and its checks. Returning to `next` keeps your edits. Git ignores the repair directory through a local entry in `info/exclude`.

`rebasebot continue` saves edits to tracked files. Stage new files in the repair worktree to include them. Rebasebot replays dependent carries and checks the result. A saved resolution applies only to the parent tree it was made against. To revisit any carry, use `rebasebot edit <commit>`.

If upstream made a carry unnecessary, `rebasebot drop` previews the omission. Supply `--reason` to record it for this sync. Restore the carry with `rebasebot drop --undo <commit>`. A drop needs no repository configuration. To keep a flagged change intentionally, preview the decision with `rebasebot accept --flag <id>`. Recording it requires a reason. Failures and pending conflicts must be resolved.

## Required checks

A clean Git merge can still break behavior. Commit a `.rebasebot.yaml` on the destination branch to run the fork's own tests. For example, a Go project can use

```yaml
verify:
  - go test ./...
```

Rebasebot reads this file from the destination commit at the start of the sync. Changes in the candidate are flagged. This build applies `verify`, `strategy`, `upstream`, `onto`, `classify`, `rules`, `subjects`, `regenerate`, `refresh`, `analyze`, `triage` and `pr`. The [CLI design](docs/design/cli-design.md#4-repo-configuration) describes each and shows an example. Any other setting stops the run.

`onto` picks the upstream ref from those already fetched, so `plan`, `sync` and `replay` need no `--onto` when it is set. The flag overrides it for one run. `upstream` is the address of the upstream repository. With it, `rebasebot resume <PR> --onto <commit>` also works in a clone that never fetched upstream.

A complete sync, a repair that rebuilds the candidate and `verify` run the commands in a temporary checkout. A failed, blocked or timed-out command prevents readiness. Each command has a 30-minute limit. Set `REBASEBOT_VERIFY_TIMEOUT` to a duration such as `45m` to change it. `replay --onto` defers these commands to `verify`. Historical sessions never run them.

`verify`, `regenerate`, `refresh`, `analyze` and `triage` commands receive the sync's pinned commit SHAs in the environment when each input exists: `REBASEBOT_ONTO` (the pinned upstream commit), `REBASEBOT_DEST` (the destination tip) and `REBASEBOT_BASE` (the previous upstream commit the plan reproduced on; omitted when nothing was replayed). Those commits resolve in the temporary checkout, which has none of your refs or tags. A command can commit there, under the Git name and email rebasebot itself uses.

Two optional commands add notes for reviewers. Nothing they return changes the outcome, the exit code or what is published. `analyze` reads the finished candidate and returns notes about carries, each citing the lines it means. Rebasebot checks every citation and says whether each line came from upstream, a carry or a preparation commit. `triage` explains the findings of one carry at a time. Their text appears in `show`, `next`, `report`, the PR body and the check. If either fails, the report says why and the sync goes on. Both run as rebasebot's user, as every repository command does, so a hostile one can still leave a lock file in your clone's `.git` that stops the sync. Copy [`docs/examples/shared-files`](docs/examples/shared-files) to start; the [CLI design](docs/design/cli-design.md#analyzer-input-and-output) has the input and output of both.

`regenerate` and `refresh` commit what they write under their `outputs`, including files that `.gitignore` matches. If a command writes ignored files that no `outputs` pattern names, next to files Git tracks or by adding them with `git add --force`, the report and the PR say that they are left out.

The checkout isolates file changes, but a command can still read your home directory and use the network. The candidate supplies build files, imports and test code. Treat the whole candidate as executable code.

## Let a PR merge on its own

Rebasebot never merges a PR and never turns auto-merge on or off. `sync --to`, `publish` and `pr` say whether the open PR may merge on its own and, if not, every reason. They do so for a PR they leave alone as well. The answer is in the output, in the PR, in the JSON report as `publish.auto_merge` and, in GitHub Actions, in the job summary and the outputs of the step. A step after it obeys:

```yaml
- id: sync
  run: rebasebot sync --to origin/rebase/main
- if: ${{ !cancelled() && steps.sync.outputs.auto-merge-pr != '' }}
  env:
    GH_TOKEN: ${{ steps.app.outputs.token }}
    GH_REPO: ${{ github.repository }}
    NUMBER: ${{ steps.sync.outputs.auto-merge-pr }}
    ALLOWED: ${{ steps.sync.outputs.auto-merge }}
  run: |
    if [ "$ALLOWED" = true ]; then
      gh pr merge "$NUMBER" --auto --merge
      exit
    fi
    by_bot=$(gh pr view "$NUMBER" --json autoMergeRequest --jq '.autoMergeRequest.enabledBy.is_bot')
    if [ "$by_bot" = true ]; then
      gh pr merge "$NUMBER" --disable-auto
    fi
```

The second half turns off what an earlier run turned on, and leaves alone what a person turned on. If the job uses a person's token, GitHub cannot tell the two apart, so turn it off whenever `autoMergeRequest` is set. The step also runs after a failed sync, which can have changed the PR before it failed.

A PR that is not ready, that is a draft, that carries a pause label or that someone pushed to is always held. `pr.hold-auto-merge` in `.rebasebot.yaml` lists what else holds a PR. This is the longest list:

```yaml
pr:
  hold-auto-merge: [kept-commits, resolutions, accepted-findings, dropped-carries]
```

- `kept-commits`: the PR lacks commits that people pushed to its branch. This is the default.
- `resolutions`: a person or an agent resolved a conflict or edited a carry.
- `accepted-findings`: a person or an agent accepted a finding.
- `dropped-carries`: a person or an agent dropped a carry.

## Keep credentials away from repository commands

Repository commands run as the same user as rebasebot. Variables such as `GITHUB_TOKEN` are left out of their environment, but they can read that user's key files, a token in the clone's `.git/config`, and the environment of the shell or CI step that started rebasebot.

To keep credentials out of their reach, sync and publish in two steps. Give each step its own container and its own clone, with one directory that both can read. The first step holds no credentials and runs the commands:

```sh
git clone https://github.com/<org>/<repo> /shared/synced
cd /shared/synced
git fetch --no-tags https://github.com/<upstream-org>/<repo> main:refs/remotes/upstream/main
rebasebot sync --onto upstream/main --no-publish
```

The second holds the GitHub credentials and runs none of them:

```sh
git clone https://github.com/<org>/<repo> publish
cd publish
git fetch /shared/synced 'refs/rebasebot/*:refs/rebasebot/*'
cp -r /shared/synced/.git/rebasebot .git/
rebasebot publish --to origin/rebase/main
```

Never publish from the first clone. A command can change its Git settings, and Git runs programs that settings name. If the first clone needs a token, take it out of `.git/config` before the sync; `actions/checkout` leaves one there unless `persist-credentials` is `false`.

If the fork already has everything from upstream, the first step saves no session, and the second prints `Nothing to publish` and exits 0. If the first step failed or its files were not copied, the second exits 1. It never publishes a session that an earlier sync left in the first clone.

The second step publishes the commits and check results that the first one saved, so a hostile command can still put anything into the PR. It cannot reach the credentials. As with `sync --to`, a PR that someone paused or repaired since stays as it is.

## Investigate a past sync

List the past syncs in the current branch and what each one lost or brought back:

```sh
rebasebot audit --onto upstream/main
rebasebot audit --sync <merge> --onto upstream/main
rebasebot replay --sync <merge> --onto upstream/main
```

`--onto` names the upstream branch, which tells a sync from other merges and upstream's side of it from the fork's. The first command audits every merge sync and the newest 3 replay syncs in the current branch, and `--replays all` audits every one. It also names the merges of any other branch, such as an upstream release, that somebody made by hand, with the command that checks each. The second shows one sync in full, with the commits its PR added after the merge and what the merge that landed the PR lost. The third redoes the merge and compares it with what landed. A squashed sync leaves no merge and cannot be audited.

If the fork replays its commits, a sync starts at a synthetic merge. Its first parent is the old fork tip. Its second parent is the upstream commit, and the merge has that commit's tree. The later pull request merge includes the replayed carries.

For example, the September 2026 sync in `openshift/cloud-provider-aws` started at `f69bf03ad`. In a clone containing that history, run both checks.

```sh
rebasebot replay --sync f69bf03ad
rebasebot audit --sync f69bf03ad
```

`replay` builds a new candidate and compares it with what landed. `audit` checks the landed commits on their actual parents. If Git history does not identify the landing, add `--landed <last-commit-of-the-sync-branch>`. A matching tree alone cannot prove a resolution preserved upstream code. `audit` also lists each carry that did not land and each landed commit that replays none, with the reason when Git shows one.

## Convert a Python configuration

`rebasebot-convert` turns a job of the Python rebasebot into a `.rebasebot.yaml` and the matching `rebasebot sync` command. It reads ci-operator configs, GitHub Actions workflows, OADP `rebase-configs/*.env.sh` files, shell code and plain command lines, and never runs what it reads.

```sh
rebasebot-convert ci-operator/config/openshift/foo/openshift-foo-main__periodics.yaml
rebasebot-convert --policy job.sh > .rebasebot.yaml
```

The report starts with what the job needs before its first run: an image with the Go CLI, write access to checks or commit statuses, and the Python job's old branch out of the way. Then come the policy and the job's new commands. Every flag follows in one of three groups: converted exactly, converted with a behaviour difference, or not converted, with what to do instead. The report also names what Python did without a flag, and the Go and proxy settings the job exports, because [repository commands](#keep-credentials-away-from-repository-commands) do not get the job's variables.

The converter leaves out values that can be a secret. It prints the value of a token, key or webhook flag only when it is a path or a variable, and never the value of a flag it does not know.

Exit 0 means every setting was converted, 2 means at least one needs a person, and 1 means an input could not be read. `--json` prints the same as one document.

## Development

Run `go test ./...` for the local Git fixtures. Set `REBASEBOT_AWS_REPO` to a local clone of `openshift/cloud-provider-aws` containing sync `f69bf03ad` to include the TLS regression. The [historical replay runner](hack/replay-corpus/README.md) checks 36 cases against local Git history.

The [design](docs/design/design.md) describes the target workflow. See [remaining work](docs/remaining-work.md) for missing features and the [work log](docs/work-log.tsv) for test results.
