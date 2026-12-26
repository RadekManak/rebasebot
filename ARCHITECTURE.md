# Architecture

This page maps the packages as they are now. The [design](docs/design/design.md) explains why, and also describes parts that do not exist yet.

## Packages

`TestArchitecture` fails when a package has no row here or a row has no package. Test files and the packages that only they import do not count as dependencies.

| Package | Responsibility |
|---|---|
| `cmd/rebasebot` | The CLI. Parses flags, calls one `engine` function per command, prints the report as text or JSON, runs the `--notify` commands and picks the exit status. |
| `cmd/rebasebot-convert` | The CLI of `internal/convert`. |
| `cmd/rebasebot-notify-slack` | Reads a report on standard input and posts it to a Slack webhook. |
| `hack/archive` | Writes the release archives. `hack/release.sh` runs it. |
| `hack/testreport` | Summarizes `go test -json` for `hack/check.sh`. |
| `internal/convert` | Turns a Python rebasebot configuration into a `.rebasebot.yaml` and a `sync` command. Never runs what it reads. |
| `internal/engine` | Runs the commands. Orders plan, replay, preparation, checks and publication, and owns sessions, locks, repair worktrees and refs under `refs/rebasebot/`. |
| `internal/forge` | PRs, the record hidden in a PR body and the rebasebot check, for any forge. Decides what to change on the forge. |
| `internal/forge/github` | The forge on GitHub, and its credentials. |
| `internal/forge/github/githubtest` | An in-memory GitHub API. Only tests import it. |
| `internal/forge/local` | The forge over a bare local repository, for tests and offline runs. |
| `internal/git` | Starts Git processes and returns their output. Knows nothing about merges or checks. |
| `internal/pathmatch` | The one matcher for policy path patterns. |
| `internal/plan` | Decides which fork commits are carries, and their order. |
| `internal/policy` | Reads `.rebasebot.yaml` from the destination commit. Runs its commands and merge drivers. |
| `internal/replay` | Replays carries on a new base with `git merge-tree` and writes the commits. |
| `internal/report` | The typed result of every command, its text and JSON forms. The saved session is the same value. |
| `internal/verify` | Checks a result against the original carries and upstream, from Git objects alone. |
| `internal/version` | The version text of each program. |

## How a sync flows

`cmd/rebasebot` calls `engine.Sync`, which passes one `report.Report` through these steps:

1. `engine` pins the destination and upstream commits. `policy` loads the policy from the destination commit.
2. `plan` lists the carries. `engine` replays them on the old upstream and compares the tree with the destination. A mismatch stops the sync.
3. `replay` puts each carry on the new upstream and records a result per carry. A conflict does not stop the others. `policy` runs the merge drivers.
4. `policy` runs the `regenerate` and `refresh` commands in a temporary checkout, and `engine` commits what they wrote.
5. `verify` checks each carry and the final tree. `policy` runs the repository's `verify` commands.
6. `engine` saves the report as a session in Git's shared directory.
7. With `--to`, `engine` pushes the commits and `forge` reconciles the PR and its check through `forge/github` or `forge/local`.

Repair commands such as `next` and `continue` load the session, change its decisions and run the later steps again. `publish` starts at step 7. `resume` rebuilds a session from what an earlier publication pushed. `audit` runs the checks of `verify` on commits that already landed.

## Dependency rules

`TestArchitecture` also enforces these rules on direct and indirect imports, for Linux, macOS and Windows:

- `internal/verify` depends on none of `internal/plan`, `internal/replay` and `internal/engine`. The verifier shares no code with what it checks, so one bug cannot both produce a wrong result and hide it.
- `internal/replay` depends on neither `internal/engine` nor `internal/forge`. Replay needs only a local repository.
- Nothing under `internal` depends on `cmd`.
- `internal/git` depends on no other package of this project.

To change a rule, edit `forbidden` in [architecture_test.go](architecture_test.go) and this list together.
