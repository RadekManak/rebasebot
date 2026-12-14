# rebasebot

Rebasebot replays a fork's commits onto a new upstream commit. It checks which upstream changes survived and whether each fork change still applies. A fork commit that needs to survive the sync is called a *carry*.

This Go build works locally. It writes candidate commits and a session under Git's shared directory. It leaves the checked-out branch, index and working files alone. It never pushes or opens a pull request.

## Try a conflict

Run this from the source checkout with Go 1.26 or later and Git. The local trials used Git 2.56.1.

```sh
hack/try-repair.sh
```

The script builds rebasebot and prints two commands to start a local sync in a disposable fork. Every run creates a separate directory under `.scratch/try-repair/repo/`. The fork has no remote. Its first carry conflicts with an upstream timeout change. A second carry touches the same file.

## Inspect a fork

Build the binary and put it on your path.

```sh
go build -o .scratch/bin/rebasebot ./cmd/rebasebot
export PATH="$PWD/.scratch/bin:$PATH"
```

In the fork, check out the destination branch. Choose an upstream ref or commit already present in the repository. These commands use `upstream/main`.

```sh
rebasebot plan --onto upstream/main --explain
rebasebot sync --onto upstream/main --no-publish
```

The plan checks that replaying the original carries onto the previous upstream tree reproduces the destination. A mismatch stops the sync. Otherwise, rebasebot tries every carry and records which later changes depend on unresolved files.

If the destination already contains the upstream commit, a routine sync stops without writing a session. Add `--force-rebase` to `sync` to rebuild the carries anyway.

Run `rebasebot report` to see the saved result and `rebasebot verify` to check the candidate commits again. If several sessions match, use one of the printed `--state-dir` commands.

For automation, add `--json --exit-code` to `sync`. Exit 0 means ready or already up to date. Exit 1 means the command could not run, 2 means a resolver is needed, and 3 means a check needs attention. Without `--exit-code`, a completed sync returns 0 even when it needs attention.

A clean Git merge can still break behavior. This build cannot run repository checks yet. It blocks readiness if the destination contains `.rebasebot.yaml`.

## Investigate a past sync

Find the synthetic merge that started the sync. Its first parent is the old fork tip. Its second parent is the upstream commit, and the merge has that commit's tree. The later pull request merge includes the replayed carries.

For example, the September 2026 sync in `openshift/cloud-provider-aws` started at `f69bf03ad`. In a clone containing that history, run both checks.

```sh
rebasebot replay --sync f69bf03ad
rebasebot audit --sync f69bf03ad
```

`replay` builds a new candidate and compares it with what landed. `audit` checks the landed commits on their actual parents. If Git history does not identify the landing, add `--landed <last-commit-of-the-sync-branch>`. A matching tree alone cannot prove a resolution preserved upstream code.

## Development

Run `go test ./...` for the local Git fixtures. Set `REBASEBOT_AWS_REPO` to a local clone of `openshift/cloud-provider-aws` containing sync `f69bf03ad` to include the TLS regression.

The [design](docs/design/design.md) describes the target workflow. See [remaining work](docs/remaining-work.md) for missing features and the [work log](docs/work-log.tsv) for test results.
