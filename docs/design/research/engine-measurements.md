# Engine measurements

Measurements behind the replay engine and the choice of a fresh tool in [design.md](../design.md). Evidence labels are defined in [research-note.md](../research-note.md). **[measured, local]** marks a local run whose output is stored nowhere else. Paths such as `prototype/rust-spike` and `prototype/seam` point into the research workspace, which is not in this repository. The language comparison, gitoxide's agreement with git and the Kani attempt are in [language-choice.md](language-choice.md).

## Batch replay

One long-lived `git merge-tree --write-tree --stdin` process, sent one `C^ -- <prev> C` line per carry, against one `git merge-tree` process per carry, on corpus stacks of 35 to 40 carries:

| Engine | Time per stack |
|---|---|
| One `merge-tree --stdin` process | 45 to 97 ms (medians 44.7 and 96.6 ms) |
| One `merge-tree` process per carry | 300 to 470 ms (medians 298.3 and 470.8 ms) |

[measured, `prototype/rust-spike/bench.txt`, shared host] The host was shared, so read the numbers as ratios. The batch process is the fastest replay measured in any language.

## Commit writing

Writing the same 40 commits on a local mirror:

| Method | Time |
|---|---|
| 40 `git commit-tree` calls | 363 to 549 ms over three runs |
| One `git fast-import` stream | 29 ms |

[measured, local] The commit IDs are identical, because both methods take the dates from the inputs.

## Blob-less clone

On a `file://` clone of cloud-provider-aws [measured, local]:

| Clone | Clone time | Size | 40 picks through `merge-tree --stdin` |
|---|---|---|---|
| Full | 5.2 s | 66 MB | 0.4 s |
| `--filter=blob:none` | 0.6 s | 4.5 MB, 15 MB after the picks | 4.0 s, with 17 lazy fetches |

The outputs were identical. Each lazy fetch would need credentials in the replay step.

## Blocking granularity

Marking every later carry that touches a file a pending carry touches flagged 466 of 796 carries [measured, `prototype/seam/REPORT.md`]. That is too coarse to show as pending, so the design blocks only on a pending carry's conflicted paths and re-verifies the rest.

## Intent check granularity

Comparing patch IDs of whole carries sent 192 carries to review and gated 30 of 32 syncs. Most had already been resolved by a declared rule [measured, `prototype/seam/REPORT.md`]. That experiment measured review volume. Two separate probes show the limits of patch equality.

- **Where the edit landed** [tested]. Add `log()` to function `a()` in the original carry. In the proposed replay, add the same line to `b()` in the same file. Upstream changed only a README. Both `git diff -U0` outputs produced the same `git patch-id --verbatim` prefix, `ab2975f0a548`. Replaying the original on the new parent gave a different tree. The verifier needs to check where the edit landed.
- **Whether a change survived** [tested]. A fork carry and an upstream commit both turn an option on. Upstream then reverts it. The prototype matched the historical patch, dropped the carry and reported `publishable` with the option off. Replaying the carry on the selected tip turned it on.

## Preparation and publication

- **Trailing changes** [tested]. After all carry checks passed, a deterministic generator removed a fork option and replaced an upstream option. The prototype produced the same tree twice and returned `publishable`. Repeatability alone cannot protect the [final tree](../design.md#32-pipeline).
- **After landing** [tested]. Merge a one-carry sync, keep upstream fixed and rebuild against the new dest. The synthetic merge and replayed carry produced two new commits with the same final tree as dest. Landing and rebuilding again produced the same pattern. Check [whether a sync is needed](../design.md#when-to-publish) before constructing that merge.

## Exhaustive check of the counting rule

The Rust experiment enumerated 48,228,544 triples of base, upstream and carry sequences of up to five lines each over three line texts. It tested each rule on the clean results of its own diff3 model. For the loss test it removed one upstream-added line whose text the carry never deleted [measured, `prototype/rust-spike/verifier`].

| Rule | Clean model results flagged | Single drops missed out of 1,115,553 |
|---|---:|---:|
| v1, regions bounded by result anchors | 6 | 257,868 (23%) |
| v2, counts over upstream spans (chosen) | 0 | 184,452 (16.5%) |
| v3, exclude matched carry additions | 3,108 | 40,992 (3.7%) |

Repeated text can hide a loss. If both sides added the same line nearby, a surviving copy can satisfy the count. Real files repeat lines such as `}` and `return nil` [inferred].

**A clean Git merge can raise a flag** [tested, Git 2.56.1]. Each digit below denotes one newline-terminated line in the same file.

| Base | Upstream | Carry | Git result | v2 on the Git result |
|---|---|---|---|---|
| `1001` | `11000` | `10100` | `1100100` | 0 lost, 1 resurrected |

Both single and batch `git merge-tree` reported a clean merge. The model's `clean_merge` returned `None`, so the enumerator skipped the triple when checking clean results. The zero flags in the v2 row apply only to the model's clean results. The [invariant suite](../design.md#invariants-come-before-code) also needs real Git outputs.

## Repeated text in generated merges

200,000 small merges draw most of their lines from a few texts, so many files hold the same line more than once. In 153,752 of them the resolution is either correct or has one planted error [measured, `.scratch/loss-fixes/fuzz.sh`]. The columns give the errors that raise no finding, with diffs alone (v2) and with copies also [counted between lines that every version holds once](../design.md#32-pipeline).

| Planted error in repeated text | Merges | Diffs alone | Copies counted |
|---|---:|---:|---:|
| Line of the base dropped | 18,115 | 5,325 | 581 |
| Line the fork added dropped | 13,178 | 500 | 349 |
| Line upstream added dropped | 13,081 | 2,498 | 766 |
| Line the fork deleted put back | 13,159 | 5,182 | 570 |
| Line upstream deleted put back | 10,925 | 4,652 | 822 |

Of the 52,125 errors in lines that do not repeat, 919 went unseen before and 16 do now. Of 33,169 correct merges, 4,769 raised a finding before and 4,229 do now.

Most of the 3,088 errors left cannot be told from a correct merge. The result equals the base with both sides' changes applied, or both sides changed the text and one of the two changes explains the count, or one stretch is short of a line that another has too many of. In about 800 the result has a copy more than either side, which neither side deleted. That is how a resolver's own text looks.

When the correct resolution moves lines to another place, counting raises more findings: 34,765 of 88,659 correct merges against 31,290 before. It misses 4,318 of 80,699 planted errors there, against 10,654.

## Prototype against history

The prototype engine agreed with history on clean against conflicted for 476 of 476 carries, on the rule outcome for 453 of 476, and on upstream-loss counts for 40 of 40 files, over 32 syncs in 4 repos [measured, `prototype/seam/REPORT.md`].

## Why a fresh tool

A prototype replaced the replay engine in a copy of `bot.py` with a pure module of 639 lines. `bot.py` went from 1,568 to 1,045 lines (+77/−600). `run()` changed by one line, and 52 of 73 top-level definitions, 1,647 lines, were untouched. The test suite went from 246 passing to 227, with 2 intended behavior changes and 17 unit cases for deleted internals [measured, `prototype/seam/REPORT.md`].

So swapping the engine in place is cheap. What that seam does not deliver is the design's outcome contract: exit codes, the PR marked as needing a resolver, and the per-carry table in the PR body. Those need `run()`, `pr_body.py` and `RebaseSummary` to change [inferred from the prototype's adapter].

Consumers migrate either way, because removing `auto` and the log contract changes almost every job ([consumers-and-needs.md](consumers-and-needs.md)). The five needs the history ranks highest are not OpenShift-specific ([top five needs](consumers-and-needs.md#top-five-needs-a-redesign-must-serve)). The OpenShift-specific behaviors are ART PR picks, `UPSTREAM:` tag policy, the Prow context and the App ID defaults. The first two fit in each repo's configuration, and the last two belong to the job. A package shaped around one team's Prow jobs is a weak base for a general tool [inferred].
