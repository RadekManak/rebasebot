# Working on rebasebot

A sync should leave the fork equal to upstream plus the changes the fork still needs. We call each such change a *carry*. Start with the [package map and sync flow](ARCHITECTURE.md).

## Invariants

- Account for every carry. A clean Git replay can still lose an upstream change or a carry's intent. Surface uncertainty as a finding.
- Keep the verifier independent of planning and replay. When adding a verification rule, show a recorded sync whose result it changes.
- Leave the user's branch, index and working files intact. Repair in a separate worktree. Preserve decisions, edits and published commits across retries, crashes and concurrent updates.
- Read policy and its scripts from the pinned destination. Keep [publishing credentials away from repository commands](README.md#keep-credentials-away-from-repository-commands).
- Treat commit messages, paths, command output and forge text as untrusted. Keep the report, saved session, CLI output and PR consistent.

See the [design invariants](docs/design/design.md#invariants-come-before-code) for examples. When you add a package, add its responsibility to the [package table](ARCHITECTURE.md#packages).

## Verify a change

Run commands from the repository root. Use `hack/check.sh --help` for options.

| When | Command |
|---|---|
| While editing | `hack/check.sh quick` or `go test -count=1 -run '^TestName$' ./internal/engine` with the relevant test and package |
| Before handoff | `hack/check.sh` and the [change checks](README.md#change-checks) against the target branch |
| For sessions, crash recovery, concurrency or publication | `hack/check.sh deep` includes the default checks under the race detector |
| For planning, replay, verification or the historical checker | Also run `hack/check.sh corpus --repos-dir DIR --repo t3code=PATH` with the [local histories](hack/replay-corpus/README.md) |

Stage new Go files before running `hack/lint.sh BASE_REV`. Use the merge base with the target branch for both lint and `hack/budget.sh BASE_REV`. Keep the base fixed while editing. If an existing function exceeds a limit, reduce it or keep it at its current size and complexity.

Use direct Go commands to repeat a seed. For example, run `REBASEBOT_SEED=1 go test -count=1 -run '^TestGeneratedHistories$' ./internal/engine`. Use `TestPublishing` for a publication failure. The profiles clear seed overrides to keep their usual coverage.

## Evidence

- For a bug fix, show the regression test failing before the fix and passing after it.
- Report what you ran, what failed and what you skipped. Include the reason for any missing coverage, such as unavailable corpus clones.
- Keep the historical pins, judgments and optional skips independent of the change under test. Explain any intentional baseline change with evidence from Git.

## Where to look

- Consult the [CLI design](docs/design/cli-design.md) before changing flags, exit codes, policy or report output. Keep help, examples and the README consistent.
- See [packaging](docs/packaging.md) for image builds and releases.
- Check [remaining work](docs/remaining-work.md) for known gaps and the [work log](docs/work-log.tsv) for past experiments.
