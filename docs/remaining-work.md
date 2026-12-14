# Remaining work for the Go rewrite

The [design](design/design.md) describes the target. The [work log](work-log.tsv) records decisions and check results. Paths under `.scratch/` refer to local experiments.

## Offline replay

- Recover the earlier autoscaler sync landed as `c4973f812`. Its replay branch merged the destination back in. Require both the CLI and the runner to reproduce the nine carries that rebuild the fork before `7cf35a36de`.
- Check that the history runner refuses a work directory nested in a source checkout. Reject duplicate results and require evidence of an upstream loss for each known loss.
- Check marker lengths without allocating memory in proportion to the configured size. Test renames, mode-only conflicts, symlinks, and submodules.
- Keep saved decisions and their session ref consistent across concurrent updates and interruptions.
- Expand the real-history checks beyond the AWS TLS case and the initial t3code samples. Check carry order, replay trees, unresolved paths, and the final result against Git.
- Audit the landed versions of the [16 known losses](design/research/corpus-replay.md#judged-flags), including the AWS TLS helper. List unmatched carries separately.
- Interrupt a repair, resume it, drop a carry, and undo the drop. Check that changing the parent tree invalidates the saved resolution.
- Verify that a failing repository test blocks a clean pick.
- Check repository policy, preparation commits, advisory findings, and merge strategy against the [invariants](design/design.md#invariants-come-before-code). Separate regenerated vendor output from changes that require a decision in the AWS audit.

## Publication and migration

- Exercise publication, fresh resume and retries against a local bare repository. Test a moved destination, a stale lease and a missing input ref.
- Run the [guide-free repair test](design/cli-design.md#acceptance-test) with a maintainer who has never used the tool. Record the first point where they need help.
- Run shadow reports alongside the Python jobs. Explain differences before enabling writes for a consumer.
- Test the GitHub integration in designated scratch forks before adopting it in a scheduled job. Confirm access, credentials, required checks and policy with the repository owners.
- Follow the [migration sequence](design/design.md#6-migration-in-units-that-each-prove-themselves) for consumer trials, resolver evaluation and retirement of the Python image.
