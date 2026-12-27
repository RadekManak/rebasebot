# Architecture

This map describes the current implementation. The [design](docs/design/design.md) explains why the sync and publication checks work this way.

## Packages

`TestArchitecture` fails when a package has no row here or a row has no package. The table covers packages with at least one non-test Go file. Dependency rules ignore imports in test files.

| Package | Responsibility |
|---|---|
| `cmd/rebasebot` | The CLI. Parses flags, calls `engine`, prints the report as text or JSON, runs the `--notify` commands and picks the exit status. |
| `cmd/rebasebot-convert` | The CLI of `internal/convert`. |
| `cmd/rebasebot-notify-slack` | Reads a report on standard input and posts it to a Slack webhook. |
| `hack/archive` | Writes the release archives. `hack/release.sh` runs it. |
| `hack/budget` | Compares Go file size, function size, complexity and nesting against a base commit. |
| `hack/testreport` | Summarizes `go test -json` for `hack/check.sh`. |
| `internal/convert` | Turns a Python rebasebot configuration into a `.rebasebot.yaml` and a `sync` command. Never runs what it reads. |
| `internal/engine` | Runs the commands. Orders plan, replay, preparation, checks and publication, and owns sessions, locks, repair worktrees and refs under `refs/rebasebot/`. |
| `internal/forge` | PRs, the record hidden in a PR body and the rebasebot check, for any forge. Decides what to change on the forge. |
| `internal/forge/github` | The forge on GitHub, and its credentials. |
| `internal/forge/github/githubtest` | An in-memory GitHub API. Only tests import it. |
| `internal/forge/local` | The forge over a bare local repository, for tests and offline runs. |
| `internal/git` | Starts Git processes and returns their output. |
| `internal/pathmatch` | The one matcher for policy path patterns. |
| `internal/plan` | Decides which fork commits are carries, and their order. |
| `internal/policy` | Reads `.rebasebot.yaml` from the destination commit. Runs its commands and merge drivers. |
| `internal/replay` | Replays carries on a new base with `git merge-tree` and writes the commits. |
| `internal/report` | The typed result of every command, its text and JSON forms. The saved session is the same value. |
| `internal/verify` | Checks a result against the original carries and upstream, from Git objects alone. |
| `internal/version` | The version text of each program. |

## How a sync flows

For a replay sync, `cmd/rebasebot` calls `engine.Sync`. The engine records each step in a `report.Report`.

1. `engine` pins the destination and upstream commits. `policy` loads the policy from the destination commit.
2. `plan` lists the carries. `engine` replays them on the old upstream and compares the tree with the destination. A mismatch stops the sync.
3. `replay` puts each carry on the new upstream and records a result per carry. `policy` runs the merge drivers.
4. `engine` collects checks for each carry. Once the candidate is complete, `policy` runs the configured `regenerate` and `refresh` commands in a temporary checkout. The engine commits their changes.
5. `verify` checks the prepared tree. The repository's `verify` commands check the candidate in a temporary checkout.
6. `engine` saves the report as a session in Git's shared directory.
7. With `--to`, `engine` pushes the commits and `forge` reconciles the PR and its check through `forge/github` or `forge/local`.

With `strategy: merge`, the engine treats the downstream side as one carry.

`next` opens a repair worktree. `continue` records a resolution and rechecks the candidate. `publish` uses the saved session. `resume` recovers a session from the published refs. `audit` checks commits that already landed.

## Dependency rules

Run `go test -count=1 .` to check the table and dependency rules. `TestArchitecture` reads direct and indirect dependencies with `go list` for Linux, macOS and Windows on amd64.

- Keep `internal/plan`, `internal/replay` and `internal/engine` out of `internal/verify`. The verifier must judge a result independently of the algorithm that produced it.
- `internal/replay` depends on neither `internal/engine` nor `internal/forge`. Replay needs only a local repository.
- Nothing under `internal` depends on `cmd`.
- `internal/git` depends on no other package of this project.

To change a rule, edit `forbiddenDeps` in [architecture_test.go](architecture_test.go) and this list together.
