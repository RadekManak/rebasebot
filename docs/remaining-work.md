# Remaining work for the Go rewrite

The [design](design/design.md) describes the target. The [work log](work-log.tsv) records decisions, experiments and measured results. Paths under `.scratch/` refer to local experiments.

## Next decision

Have a maintainer who knows Git try [the disposable fork](../hack/try-repair.sh) with only the terminal prompts. Record where they hesitate, the first point where they need help and whether they can tell which branch and files changed. Use the result to revise the repair flow before building publication.

The local trial covers a conflict, a dependent commit, a drop and undo, an interrupted edit and two local drafts. The full [acceptance test](design/cli-design.md#acceptance-test) also needs a PR, a new checkout and a stale push lease.

## Local replay and verification

- Reduce review noise on regenerated vendor changes. Use the [historical runner](../hack/replay-corpus/README.md) to track the 16 known losses and the flags on benign and intentional edits separately. Require a test for any exemption that could hide a real loss.
- Report why landed commits have no matching original. Investigate the 43 unpaired landings in the 23 audits. Trace losses through subsequent syncs to the branch tip, including the AWS TLS helper on `main`.
- Test renames, file mode changes, symlinks, submodules, repeated lines, split edits and mixed marker sizes. Check the memory cost of auditing large regenerated trees. Define how to handle octopus merges and unfamiliar release-branch histories.
- Exercise recovery from a crash between Git ref updates and session file writes. Cover concurrent writers on platforms without Unix locks, cleanup of old sessions and interrupted temporary refs, and recovery when the saved report or its checksum is missing. Decide which development session formats to support before wider trials.
- Check the guidance for conflicting edits on a changed parent.
- Finish remaining repository policy in small trials against the [invariants](design/design.md#invariants-come-before-code). Cover merge drivers, preparation commits (`regenerate`, `refresh`), `extends`, `include-prs`, `strategy: merge` and config defaults. Check toolchain requirements and isolate untrusted builds from credentials. (`verify`, `classify`, `subjects` and path rules `owned`, `prefer-fork`, `union` and `generated` are implemented.)
- Evaluate advisory findings, provenance and targeted triage on clean picks. Use independently planted breakages to measure misses and reviewer workload. Keep required repository tests as the readiness gate.

## Publication and migration

- Exercise push, fresh resume and retries against a local bare repository. Test a moved destination, a stale lease and a missing input ref.
- Run shadow reports alongside the Python jobs. Explain differences before enabling writes for a consumer.
- Test the forge integration in designated scratch forks. Confirm access, credentials, required checks and policy with repository owners. Run the full guide-free acceptance test before adopting it in a scheduled job.
- Follow the [migration sequence](design/design.md#6-migration-in-units-that-each-prove-themselves) for consumer trials, resolver evaluation and retirement of the Python image.
