# Historical replay corpus

`replaycheck.py` drives a built `rebasebot` over pinned historical syncs and checks every report against facts it derives from Git on its own. A landed sync can itself contain a regression. The checker runs offline with the Python 3 standard library and Git 2.49 or later.

## Run

```sh
go build -o /tmp/rebasebot ./cmd/rebasebot
hack/replay-corpus/replaycheck.py --repos-dir CORPUS --repo t3code=T3CODE_CLONE run --bin /tmp/rebasebot
hack/replay-corpus/replaycheck.py --repos-dir CORPUS --repo t3code=T3CODE_CLONE run --bin /tmp/rebasebot tls t3-clean
```

`CORPUS` holds the OpenShift fork repositories as `NAME.git`, and `--repo NAME=PATH` points at any other repository. The tool only reads them. Every Git write goes to a scratch repository under `--work` (default `.scratch/replay-corpus`) that reaches the originals through alternates. The runner claims `--work` only when it is new or empty, and marks it with a token in `.replaycheck-work`. It removes or resets only repositories that hold that token, follows no symlink under the work root, accepts plain names for repositories and case ids, and refuses a source that overlaps the work root in either direction, including a work root anywhere in a source's work tree. Any of these stops the run before the first write. Copy `facts/` from an older work root to reuse its cache. Each run leaves `runs/<case>/{stdout.json,stderr.txt,exit.txt,verdict.json}`. A run that ends without a report, such as one that times out, leaves only the verdict, so `run --recheck` never reads the report of the run before it. Each run gets a new checkout in `runs/<case>/checkout` with every path marked skip-worktree, so no files are written. The CLI works from Git objects: on two t3code syncs, one clean and one conflicted, its report was identical with and without files, and the checkout took 0.2 seconds instead of 40. `run --recheck` verifies the saved reports again without running a CLI, which helps after a checker change.

Select cases by id or tag. Exit status is 0 only when every selected case passes.

| Tag | Cases |
|---|---|
| `t3-clean` | six t3code syncs where Git replays every carry cleanly and the result equals what landed |
| `t3-resync` | a t3code re-sync onto an upstream dest already had: `sync` must say `up-to-date`, `replay --sync` replays cleanly though people changed the result before landing |
| `t3-conflicted` | a t3code sync with catalog and source conflicts |
| `tls` | the cloud-provider-aws 2026-09-10 sync that lost upstream's TLS fix, as `sync`, `replay --sync` and `audit --sync` |
| `openshift-clean`, `openshift-conflicted` | other cloud-provider-aws syncs |
| `judged`, `judged-<repo>` | `audit --sync` over every sync in `judged.tsv` |

## Regression cases

Use [the pinned cases](cases.json) to judge a change. The earlier survey paired 2,465 carries across 175 OpenShift syncs by subject and author email. Replaying each carry on its landed counterpart's parent gave 2,150 clean picks. Even so, 148 syncs had at least one conflict. The survey left 1,563 originals and 229 landed commits unmatched. Always report missing partners separately. A high success rate on paired commits can hide an entire missing stack.

| Risk | Evidence to look for |
|---|---|
| A reviewed resolution can lose upstream code. | In the AWS sync `f69bf03ad`, the resolution of `c89a67e2` landed as `746d75b3`. It removed the upstream helper `nlbListenerIPProtocol` that maps TLS to TCP but kept its test. The next sync inherited that loss. Use the `tls` cases to compare the original, replay and landed result. |
| A rule can erase a dependent carry. | A backport adds `pkg/metrics/server.go`, then another carry enables TLS there. Upstream lands the first change under `internal/metrics/`. Dropping the backport and choosing deletion on the second conflict removes TLS. Inspect the now-empty carry. |
| Equal patches can mean different things. | Insert the same call into two different functions in separate versions of a patch. With zero lines of context the two patches can have the same patch ID. Also try applying a patch upstream and reverting it before the selected tip. Compare the actual trees. |
| Repeated text can hide a loss. | With one digit per line, use base `1001`, upstream `11000` and carry `10100`. Git 2.56.1 merges cleanly to `1100100`. A bounded merge model excluded this triple from its clean results. Keep real Git fixtures alongside generated histories. |
| Preparation can invalidate every earlier check. | Let a deterministic generator delete a fork option and replace an upstream one. Running it twice gives identical output. Verify the resulting tree against both inputs. |
| A clean replay can change behavior. | Plant an early return before a carry, change the meaning of a field it reads or omit a fork entry from a new list. Require a focused test that fails on the broken result and passes after repair. |

[The judged files](judged.tsv) record a second model's assessment of 37 flagged files. It classified 16 as real losses, 6 as intentional overrides and 15 as benign changes. Compare detection of real losses and review volume on the other two groups separately. Keep the original judgments fixed while tuning checks.

### Comparing replay performance

Build each revision and run the same case IDs with the same Git version, source clones and machine. Use separate work directories and record whether caches were warm. For example, with `CORPUS` set to the directory of OpenShift mirrors, run this once per binary and work directory.

```sh
hack/replay-corpus/replaycheck.py --repos-dir "$CORPUS" --work "$work" \
    run --bin "$binary" tls
```

Use absolute paths for `binary` and `work`. Compare the verdict, carry inventory, resulting trees and findings before comparing `counts.seconds` in each `verdict.json`. This measures the CLI subprocess, including Git calls. Checkout setup and independent checking happen outside that interval. A recheck reads stored reports and cannot measure CLI performance.

For commit-writing changes, compare a batch of 40 commits through `git commit-tree` and `git fast-import` with identical trees, parents, messages, identities and timestamps. Require identical commit IDs. For clone changes, measure clone time, replay time, bytes and lazy fetches together. In one local AWS trial, a blobless clone saved 4.6 seconds during setup but 40 picks took 4.0 seconds instead of 0.4 and triggered 17 fetches. A credential-free replay must have the needed objects locally.

## What a case checks

`sync` cases run `rebasebot sync --onto <upstream> --no-publish --exit-code --json --full` in a checkout whose branch is at the old destination. `replay` cases run `replay --sync <synthetic merge> --json --full`, and `audit` cases run `audit --sync <synthetic merge> --json --full`, both with the branch at the merge that landed the sync.

For replay reports the checker
- requires one JSON object on stdout, the report fields and full object IDs, and the exit code for the outcome,
- matches `plan.dest_tip`, `source_new` and `source_old` with Git's,
- compares the plan and results with the carries Git finds, in the design's order, and counts every missing, extra or repeated carry as unmatched,
- reruns `git merge-tree` for each pick on the parent tree the CLI actually used. `Clean` must equal Git's tree. `Empty` must leave the parent unchanged. `Pending`, `Rule` and `Proposed` must be real conflicts, differ from Git only on conflicted paths and keep no markers on resolved paths,
- sorts each line that vanished from a resolved path, where the original carry removed no copy of it, by its count in the original's parent and in the replay parent. A line the replay parent holds more often is an upstream addition. It needs an `upstream-preserved` flag or failure, as required by the [upstream preservation check](../../docs/design/design.md#4-verify). A line that was already as frequent in the original's parent is preexisting text removed beyond the original's own change. Any finding on its path will do, an intent flag included, and a path with none fails as `unreviewed_deletion`. Only kind `lost` counts. Kind `resurrected` reports deleted upstream lines that came back, a different defect, so it never stands in for a lost line. A file that upstream or the original renamed is one file: its lines are compared across both names, and the finding belongs on the name it has in the result. A marker, intent or inventory finding on the same path counts toward `review_paths`, not as loss evidence,
- counts the copies of each line that did not vanish. A line is miscounted when the result has fewer copies than the replay parent though the original carry removed none, or when a copy that the original removed is there again and upstream still has as many as before. A finding on its path must quote the line, or the case fails as `miscounted_copies`. The 36 cases have 247 such lines on 30 paths,
- follows the commits: each replayed commit is new, has the reported tree and sits on the previous one, the first sits on a synthetic merge of dest and upstream with upstream's tree, and `head` is the last replayed commit with the final tree, so no unreported commit can follow it,
- checks `blocked_by` against the paths each carry touches and the paths still pending before it,
- rejects `ready` with pending work or an open flag, `verification-failed` with no flag or failure, and any `Dropped` result.

For audit reports the checker matches the landed carries in order, checks each reported tree, requires `head` to be the last landed commit and the last one reported, applies the same outcome rules, and, when Git's carries rebuild dest, checks the plan inputs and carry order like a replay. It requires loss evidence on every landed path that lost upstream lines, and a finding that quotes each miscounted line, by the same rules, and on each `REAL_LOSS` in `judged.tsv`. The run summary counts judged rows by verdict and by what flagged them: loss evidence, another finding only, or nothing. Loss flags on `INTENDED` and `BENIGN` rows are counted, not failed. A result may name the landed commit as its carry, or name the original as its carry and the landed commit as `replayed_sha`. Such a pairing must name an original carry with the same author email and either the same author date or the same subject, and no original may stand behind two results. When some original has the landed commit's subject, author and date, only that one will do. The same subject, author and date also match older copies of a carry, so each `REAL_LOSS` row must pair with its judged original SHA. That is the original the report names, or the one the checker infers when the report names none. A mismatch fails as `judged_original`. For each such loss, the checker reads the original and landed files and their parents. It takes all distinct nonblank lines that disappeared in the landing, removes lines the original also deleted and checks that the lost-line findings cite every remaining line verbatim. Missing or unrelated text fails as `judged_text`. Originals that did not land may appear as `Dropped` or `Empty` with no `replayed_sha`, but not also be paired with a landed commit. The audit needs an `inventory` finding on each of them, and one it leaves out or lists without a finding fails as `inventory`. A note fails as `inventory`, unless Git's own pick of the original changes nothing on some landed commit, or on the parent of the first. A landed commit that replays no original needs an `inventory` flag.

A `vendored-modules` flag stands for the findings on every file it lists, so a lost line on one of them counts as found only when the checker confirms the file belongs there. It reads `go.mod`, `go.work` and `vendor/modules.txt` in each tree itself, and requires different versions of the file's module, a package the tree without the file does not vendor, or a copy of the directory that replaces the module. Any other file fails as `grouped`.

When Git's carries do not rebuild dest, no mode can pair originals or check the plan, so the case fails as unverified.

A case also fails when Git's facts no longer match its `pinned` block (`pins` lists the drift and `pins --update` rewrites it), when the CLI times out, or when the checker cannot verify a result.

## Controls

```sh
hack/replay-corpus/replaycheck.py --repos-dir CORPUS --repo t3code=T3CODE_CLONE controls
```

`controls safety` plants unsafe layouts on a throwaway repository: an unrelated directory or repository where a checkout goes, an unmarked work root, a symlink out of it, a source inside the work root, a work root inside a source's `.git` or work tree, and an escaping name. Each must be refused. Every planted file must still exist afterwards, even when its directory was removed, and the source's work tree must gain nothing.

`controls attribution` builds one file on a throwaway repository and checks both kinds of vanished line. A preexisting line removed only by the landed commit passes with an intent flag and fails with no finding. An upstream addition removed fails with only an intent flag and passes with a lost-line flag. A copy of a repeated line that goes or comes back needs a finding that quotes the line, and one that moves needs none.

`controls runner` runs the checker on a throwaway fork whose last sync lost a carry and brought a new commit. An audit that is silent about either must fail, also when the new commit has the subject and author of a carry that landed or that the audit reports as dropped. After a correct audit, a CLI that hangs, one that prints no JSON and a case with drifted facts must each replace the saved report and its verdict, and a checkout that fails must remove both. `discover` and `pin` must take a branch name and give full object IDs, and each `judged-<repo>` tag must select every judged sync of its repository.

`controls witness` checks that the pinned witness rebuilds dest, and that wrong witnesses are refused: two real merges from the same history (the 1.23 legacy PR and the 1.24 bridge), a root commit, and a copy of the landing with the same parents and tree that is not on dest's first-parent line.

`fakebot.py` stands in for the CLI. Unchanged, it must pass. `FAKEBOT_MUTATION` plants one wrong result, such as the TLS sync resolved with `-Xtheirs` and called clean, a skipped or reordered carry, a false `Empty`, a wrong parent or tree, a lying exit code or an audit that misses the TLS file. The simulated audits omit the finding on `aws.go`, report an unrelated problem, cite unrelated text in a lost-line finding, or report only resurrected lines. Another audit pairs the TLS landed commit with an older copy of its original that has the same subject and author. Over a stack that repeats a subject and lost a carry, further audits swap the originals of the two commits with that subject, or only note the lost carry, list it with no finding or leave it out. One lists the TLS file among vendored files. Each must fail with the reason listed in `CONTROLS` in `replaycheck.py`.

## Growing the corpus

```sh
replaycheck.py --repos-dir CORPUS discover cloud-provider-gcp --tip main --limit 30
replaycheck.py --repos-dir CORPUS pin cloud-provider-gcp --tip main --modes sync,audit --tag gcp --pin-pending <sync>...
```

A sync merge is a merge whose subject starts with `merge upstream/` and whose tree equals its second parent's. The previous sync is the newest such merge in dest but not in upstream, so forks that switch upstream release branches still resolve. The facts cache is keyed by Git version and `ORACLE_VERSION`. Bump it when the oracle changes.

The autoscaler 1.24 sync landed through a legacy rebase PR with no sync merge, so the 1.25 case names that PR's landing merge in `legacy_sync`. The oracle accepts the witness only if Git shows the whole shape. The witness must be a two-parent merge on dest's first-parent line. Its second parent must be a bridge that merges the landing's first parent into a linear replay without changing its tree. The replay tip must have one merge base with upstream, the same one dest has, and that base must be absent from the old destination. The carries are then the linear replay followed by dest's carries after the landing, and they must rebuild dest.

`discover` lists each synthetic sync merge with its carry count, fresh conflicts, whether replaying the carries onto the old upstream rebuilds dest (`reproduces`) and whether a clean replay equals what landed. Prefer syncs that reproduce and have no merges with their own changes. `pin` prints entries to add to `cases.json`. Lists and maps longer than 200 entries are pinned by count and digest. Cases that differ only in mode share the `pinned` block of the first. An entry's `expect` block holds the outcome, `final_equals_landed` for clean stacks that landed unchanged, and with `--pin-pending` the first content conflict. Add `preserve` by hand.

## Limits

- The loss rules compare whole files, so they are a lower bound on the [regional count check](../../docs/design/design.md#4-verify). They cannot see a line that vanished in one place when a copy was added in another. A line that came back counts only when the original removed it and upstream has as many copies as before.
- The checker follows the [plan order](../../docs/design/design.md#1-plan), with the previous sync's carries first and then first-parent merge order. A merge with its own changes would add a recovered carry, so the current cases have none.
- Conflict marker text is the CLI's choice, so trees after a pending carry are compared only outside conflicted paths.
- Authorship changes are counted (`author_changed`), not failed.
- Audit pairing by subject and author email can pick the wrong original when a stack repeats a subject and the landed commits were written again with new dates.
- Sync detection follows the subject convention. A sync that landed through a legacy rebase PR without it needs a `legacy_sync` witness.
