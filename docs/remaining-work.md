# Remaining work for the Go rewrite

The [design](design/design.md) describes the target. The [work log](work-log.tsv) records decisions and check results. Paths under `.scratch/` refer to local experiments.

## Offline replay

- Block new conflict markers even when Git replays a carry cleanly. Keep the fork's binary in a pending commit and report both versions.
- Reject ambiguous edit locations when two functions share surrounding lines. Keep the control case with the edit in the intended function.
- Keep ambient Git drivers out of plain replay and verification. Pin attributes to the destination for planning and audit too.
- Reject edited session records. Require a session selection when several match, and keep concurrent saves independent.
- Expand the real-history checks beyond the AWS TLS case and the initial t3code samples. Check carry order, replay trees, unresolved paths, and the final result against Git.
- Audit the landed versions of the [16 known losses](design/research/corpus-replay.md#judged-flags), including the AWS TLS helper. List unmatched carries separately.
- Interrupt a repair, resume it, drop a carry, and undo the drop. Check that changing the parent tree invalidates the saved resolution.
- Verify that a failing repository test blocks a clean pick.
- Check repository policy, preparation commits, advisory findings, and merge strategy against the [invariants](design/design.md#invariants-come-before-code).

## Publication and migration

- Exercise publication, fresh resume and retries against a local bare repository. Test a moved destination, a stale lease and a missing input ref.
- Run the [guide-free repair test](design/cli-design.md#acceptance-test) with a maintainer who has never used the tool. Record the first point where they need help.
- Run shadow reports alongside the Python jobs. Explain differences before enabling writes for a consumer.
- Test the GitHub integration in designated scratch forks before adopting it in a scheduled job. Confirm access, credentials, required checks and policy with the repository owners.
- Follow the [migration sequence](design/design.md#6-migration-in-units-that-each-prove-themselves) for consumer trials, resolver evaluation and retirement of the Python image.
