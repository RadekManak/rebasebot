# Working on rebasebot

Rebasebot keeps a fork equal to upstream plus its carries. A sync that loses a change without saying so is the worst bug it can have.

## Invariants

- Every upstream and fork change survives, or a finding names it. Report what is uncertain as a finding, never as a pass.
- `internal/verify` stays independent of the code it checks. [ARCHITECTURE.md](ARCHITECTURE.md) has the package map and dependency rules. Read it before you add a package or an import between packages.
- The user's branch, index and working files stay as they are. Repairs happen in their own worktree.
- Policy and scripts come from the pinned destination commit, never from the candidate.
- The same pinned inputs give the same commits.
- Text from commits, commands and forges is untrusted wherever it is shown.
- A new check needs a recorded sync whose result it changes. Read [the full invariants](docs/design/design.md#invariants-come-before-code) before you change replay, verification, sessions or publication.

## Verify

Run the narrowest profile while you work, and the one that covers the change before you hand it over. `hack/check.sh --help` has the details.

| Change | Profile |
|---|---|
| Any edit, while iterating | `hack/check.sh quick` |
| Every change, before handing it over | `hack/check.sh` |
| Sessions, crash recovery, locks, publication, concurrency | `hack/check.sh deep` |
| Plan, replay, verify or the corpus checker | `hack/check.sh corpus --repos-dir DIR --repo NAME=PATH` |

`corpus` needs local clones of the forks that [the corpus README](hack/replay-corpus/README.md) lists. If you lack them, say that it did not run.

## Evidence

- Report the command, the commit, its result and every line of the skip list. A profile that did not run or did not finish is not a pass.
- Show that a regression test fails without the fix.
- Fix the cause of a failure. Leave thresholds, `cases.json` pins, `judged.tsv` and the optional skips in `hack/check.sh` alone unless the task is to change them.
- Add a skip only for something the machine cannot provide, and give the reason in `t.Skip`. A skip fails the profile until `hack/check.sh` lists it as optional.

## Where to look

- [CLI design](docs/design/cli-design.md): read before changing a command, flag, exit status or policy setting. Update it and the README with the change.
- [Packaging](docs/packaging.md): read before changing the image, release scripts or version text.
- [Remaining work](docs/remaining-work.md): known gaps. Check it before reporting one.
- [Work log](docs/work-log.tsv): past decisions and measurements. Search it before reopening one.
