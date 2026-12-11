# Today's CLI against the agent-CLI checklist

The Python tool's CLI, read from `rebasebot/cli.py` and `rebasebot/bot.py` at `fc1edb4` [measured]. The new CLI is in [cli-design.md](../cli-design.md).

| Check | Today | Effect |
|---|---|---|
| Every input is a flag | Yes. 29 flags, no prompts. | Good for CI. |
| Layered help | No. One flat command with 29 flags, no subcommands. | An agent reads every flag to do anything. |
| Examples in `--help` | None. | Users copy job configs from openshift/release instead. |
| Structured output | None. Logs only. | The t3code workflow greps for `Manual intervention is needed` to decide hold or fail. |
| Exit codes | 0 success, 1 any failure, 2 bad auth flags. A conflict and a crash both exit 1. | Callers can't tell "needs a human" from "broken". |
| Actionable errors | The auth error names the flags but gives no example invocation. The conflict reason goes to Slack only. | The person on call opens Slack, then the job log, then reruns locally. |
| Dry run | Stops before push and PR, but still needs GitHub credentials and clones with them. | No credential-free local preview. |
| Idempotency | Mostly. `_is_push_required` and `_equivalent_prepared_merge` avoid duplicate pushes. | Good. Keep. |
| Stepping through carries | None. On conflict the run stops and the human redoes the rebase by hand in a fresh clone. | The tool's own state is thrown away at the moment a human needs it. |
| Defaults | GitHub App IDs `137509` and `137497` are hard-coded defaults. | OpenShift-only assumptions in a general flag. |

## Repair in the research prototype

The Python prototype in `prototype/seam` exercises a local session. On a two-carry fixture, dropping a conflicted workaround with a reason rechecked the surviving carry. Repeating the replay with the same saved state returned the same head. Starting over before merge without that state brought the conflict back. After the simulated PR merge, the next plan contained only the surviving carry. A new commit reusing the old subject remained eligible [tested].

The prototype's `status` printed JSON with a verdict and pending list. It gave no next command in the completed demo session [tested]. The [human walkthrough](../cli-design.md#a-human-going-through-one-carry-at-a-time) specifies the proposed interaction. The [acceptance test](../cli-design.md#acceptance-test) requires a first-time user to complete the repair with the PR and terminal output alone.
