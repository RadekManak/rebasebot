# Remaining work for the Go rewrite

The [design](design/design.md) describes the target. The [work log](work-log.tsv) records decisions, experiments and measured results. Paths under `.scratch/` refer to local experiments.

## Next decision

Stage 1 and the stage 2 repair loop run on `go-rewrite` against RadekManak/t3code. Stage 1 covers `verify --pr`, review refs, `pr`, `onto:` selectors, `sync --notify` and external PR CI checks. The repair loop covers resolution carry-forward across replays, path-scoped flag IDs, per-worktree sessions, superseded-session pruning, leftover repair worktree cleanup, moved-destination detection with `resume --dest`, compact `--json` and dropping absorbed `upstream-pr` carries. `strategy: merge` plans, syncs, checks and publishes one merge commit, with Git's markers in unresolved paths. Its repair runs through `next`, `edit`, `continue` and `replay --stop-at`, and `resume` takes a pushed fix-up or replacement merge. Remaining tracks:
- **Live repair checks:** confirm on the next t3code repair that saved resolutions carry forward to reopened carries (`ab940e2`), that leftover repair worktrees are reclaimed after a replay (`b98272c`), and that pruning a superseded session cleans its worktrees (`4e2ee80`). Confirm that t3code's `{trailer: Upstream-PR, as: upstream-pr}` entry drops the environment-filter carry once upstream PR 25069 merges (`7fae8c3`).
- **`strategy: merge` history:** `audit` and `replay --sync` over past merge syncs.
- **Policy and OpenShift parity:** `include-prs:`, `extends:` with `git:<url>@<ref>:<path>` scripts, forge lookup for upstream PRs that land without a `(#N)` subject or merge commit, built-in `delete-shaped` handling and `linguist-generated` hints.
- **Advisory and triage:** `analyze:` with git-blame line provenance, and `triage:`.
- **Hardening and packaging:** the 43 unpaired landings, vendor-noise reduction that keeps all 16 judged real losses, crash, lock and edge-case hardening, then container and release packaging alongside shadow runs.

## Local replay and verification

- Reduce review noise on regenerated vendor changes. Use the [historical runner](../hack/replay-corpus/README.md) to track the 16 known losses and the flags on benign and intentional edits separately. Require a test for any exemption that could hide a real loss.
- Report why landed commits have no matching original. Investigate the 43 unpaired landings in the 23 audits. Trace losses through subsequent syncs to the branch tip, including the AWS TLS helper on `main`.
- Test renames, file mode changes, symlinks, submodules, repeated lines, split edits and mixed marker sizes. Check the memory cost of auditing large regenerated trees. Define how to handle octopus merges and unfamiliar release-branch histories.
- Exercise recovery from a crash between Git ref updates and session file writes. Cover concurrent writers on platforms without Unix locks, cleanup of interrupted temporary refs, and recovery when the saved report or its checksum is missing. Decide which development session formats to support before wider trials. (Superseded sessions on the same publish target are pruned, with their leftover repair worktrees removed or backed up, and `status --all` lists orphaned repair worktrees.)
- Check the guidance for conflicting edits on a changed parent.
- Finish remaining repository policy in small trials against the [invariants](design/design.md#invariants-come-before-code). Cover `include-prs`, `extends` (including `git:<url>@<ref>:<path>`), forge lookup for upstream PRs whose merge `onto`'s history does not name, and built-in `delete-shaped` / `linguist-generated` hints. Check toolchain requirements and isolate untrusted builds from credentials. (`verify`, `onto`, `upstream`, `strategy` with `merge`, `classify` with `subject:` or `trailer:` entries, offline dropping of `upstream-pr` carries whose PR merged in `onto`, `subjects`, path rules `owned`/`prefer-fork`/`union`/`generated`/`driver`, `regenerate`, `refresh`, and `pr` are implemented.)
- Evaluate advisory findings, provenance and targeted triage on clean picks. Use independently planted breakages to measure misses and reviewer workload. Keep required repository tests as the readiness gate.

## Publication and migration

- Run shadow reports alongside the Python jobs. Explain differences before enabling writes for a consumer. (The GitHub forge, forge-neutral PR layer, offline `local` forge, `publish`, `resume` including `--dest`, `push`, `pr`, `sync --to`, `sync --notify` + `cmd/rebasebot-notify-slack`, `verify --pr`, `pr:` policy, `--ignore-pause`, review notes, review-commit refs and PR review links, external PR CI checks with `details_url`, lease checks and unmapped-commit folding are implemented.)
- Test the forge integration in designated scratch forks. Confirm access, credentials, required checks and policy with repository owners. Run the full guide-free acceptance test before adopting it in a scheduled job.
- Follow the [migration sequence](design/design.md#6-migration-in-units-that-each-prove-themselves) for consumer trials, resolver evaluation and retirement of the Python image. The two merge-strategy jobs (mcp-lifecycle-operator and openperouter) can move to `strategy: merge`.
