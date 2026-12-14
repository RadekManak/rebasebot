# Remaining work for the Go rewrite

The [design](design/design.md) describes the target. The [work log](work-log.tsv) records decisions, experiments and measured results. Paths under `.scratch/` refer to local experiments.

## Next decision

Stage-1/PR/CI completeness is in place on `go-rewrite` (`verify --pr`, `refs/rebasebot/review/<base>/<carry>` review refs with PR body resolution links and `owned` upstream deltas, enriched synthetic merge messages, standalone `rebasebot pr`, `.rebasebot.yaml` `onto:` selectors, `sync --notify` + `cmd/rebasebot-notify-slack`, and external PR CI checks surfaced in `resume`/`status`/`next`). Remaining tracks:
- **Policy & OpenShift parity:** `upstream-pr` auto-retirement via forge, `strategy: merge`, `extends:` + `git:<url>@<ref>:<path>` external scripts, `include-prs:`, built-in `delete-shaped` handling and `linguist-generated` hints.
- **Advisory & triage:** `analyze:` with git-blame line provenance and `triage:`.
- **Hardening & packaging:** 43 unpaired landings investigation and vendor-noise reduction (preserving 16/16 judged real losses), crash/lock/edge-case hardening, and container/release packaging alongside shadow runs.

## Local replay and verification

- Reduce review noise on regenerated vendor changes. Use the [historical runner](../hack/replay-corpus/README.md) to track the 16 known losses and the flags on benign and intentional edits separately. Require a test for any exemption that could hide a real loss.
- Report why landed commits have no matching original. Investigate the 43 unpaired landings in the 23 audits. Trace losses through subsequent syncs to the branch tip, including the AWS TLS helper on `main`.
- Test renames, file mode changes, symlinks, submodules, repeated lines, split edits and mixed marker sizes. Check the memory cost of auditing large regenerated trees. Define how to handle octopus merges and unfamiliar release-branch histories.
- Exercise recovery from a crash between Git ref updates and session file writes. Cover concurrent writers on platforms without Unix locks, cleanup of old sessions and interrupted temporary refs, and recovery when the saved report or its checksum is missing. Decide which development session formats to support before wider trials.
- Check the guidance for conflicting edits on a changed parent.
- Finish remaining repository policy in small trials against the [invariants](design/design.md#invariants-come-before-code). Cover `upstream-pr` auto-retirement via forge, `extends` (including `git:<url>@<ref>:<path>`), `include-prs`, `strategy: merge`, and built-in `delete-shaped` / `linguist-generated` hints. Check toolchain requirements and isolate untrusted builds from credentials. (`verify`, `onto`, `upstream`, `classify`, `subjects`, path rules `owned`/`prefer-fork`/`union`/`generated`/`driver`, `regenerate`, `refresh`, and `pr` are implemented.)
- Evaluate advisory findings, provenance and targeted triage on clean picks. Use independently planted breakages to measure misses and reviewer workload. Keep required repository tests as the readiness gate.

## Publication and migration

- Run shadow reports alongside the Python jobs. Explain differences before enabling writes for a consumer. (The GitHub forge, forge-neutral PR layer, offline `local` forge, `publish`, `resume`, `push`, `pr`, `sync --to`, `sync --notify` + `cmd/rebasebot-notify-slack`, `verify --pr`, `pr:` policy, `--ignore-pause`, review notes, review-commit refs and PR review links, external PR CI checks, lease checks and unmapped-commit folding are implemented.)
- Test the forge integration in designated scratch forks. Confirm access, credentials, required checks and policy with repository owners. Run the full guide-free acceptance test before adopting it in a scheduled job.
- Follow the [migration sequence](design/design.md#6-migration-in-units-that-each-prove-themselves) for consumer trials, resolver evaluation and retirement of the Python image.
