# Corpus replay

Findings from replaying historical rebasebot syncs, behind the decisions in [design.md](../design.md). Evidence labels are defined in [research-note.md](../research-note.md). **[second-model review]** marks a judgment by a second model, spot-checked by hand. Script and data paths such as `harness/`, `results/*.jsonl` and `interrogate/repro/06` point into the research workspace, which is not in this repository.

## Method

The harness (`harness/replay_ladder.py`, `harness/analyze.py`) pairs original and landed commits by subject and author email, taking the first remaining match in history order. It replays each matched carry with `merge-tree` onto its landed counterpart's parent. That parent already includes earlier resolutions. The harness compares candidate resolutions with what landed. For file comparisons it trims trailing whitespace and outer blank space.

The saved rows cover 175 syncs in 10 public OpenShift forks, with recorded dates from 2019 to 2026 [measured]. The harness skipped the first sync in each fork because it had no previous sync. The t3code fork adds 15 syncs and 55 picks outside these totals.

| OpenShift commit inventory | Count [measured] |
|---|---:|
| Original commits considered | 4,028 |
| Paired and replayed | 2,465 |
| Originals with no landed match | 1,563 |
| Landed commits with no original match | 229 |

The pick rates below describe matched pairs. An unpaired original may reflect a deliberate drop, a squash, a changed subject or a missed carry. For example, sync `315033863d` in kubernetes-autoscaler paired none of 43 originals with its five landed commits. A sync with no matched conflicts therefore needs a separate inventory check before it can count as a successful end-to-end replay.

## Ground truth

These repos mostly ran `--conflict-policy auto`, so what landed is often the bot's own `-Xtheirs` output, approved by a reviewer. Agreement with what landed shows that people accepted a result, not that it was correct. The automation numbers below are upper bounds. The TLS regression shows the gap.

## Replay is mostly solved

| Measure | Result [measured] |
|---|---|
| Clean carry picks | 2,150 of 2,465 (87%) |
| Conflicted carry picks | 315 of 2,465 (12.8%) |
| Syncs with at least one conflicted carry | 148 of 175 (85%) |
| Carries classified as delete-shaped by the harness | 79 (25%) |
| Carries assigned to regeneration by path (79) or module update subject (12) | 91 (29%) |
| Carries in those two groups | 170 (54%) |
| Remaining carries where Mergiraf matched what landed | 9 (3%) |
| Residual carries after crediting those matches | 136 (43%) |
| Residual carries touching only fork-maintained paths (OWNERS, Dockerfiles, CI config, Makefile, `.gitignore`, `openshift-hack/`) | 78 of 136 |
| Syncs with no residual conflict after delete-shaped handling and regeneration alone | 95 of 175 (54%) |
| … plus matching fork resolutions for OWNERS, OWNERS_ALIASES and `.ci-operator.yaml` | 119 (68%) |
| … plus every fork-maintained path where the resolution matched what landed | 134 (77%) |

The last three rows count syncs without crediting Mergiraf. Crediting its nine matches changes the number of unresolved carries, but all nine were in syncs with other outstanding conflicts.

## Syncs that need a resolver

The following counts vary the classification of the same saved conflicts [measured]. Start with the harness's delete-shaped and generated paths and its specially named Go module update carry. For fork-maintained files, credit the fork-side resolution only when the harness says it matched what landed. Count each carry with at least one remaining conflict once. Group by repo and sync.

| Assumptions | Syncs | Carries | Syncs with one carry | Carries hidden by stopping at the first |
|---|---:|---:|---:|---:|
| Credit Mergiraf matches and treat `go.mod` as generated | 41 | 74 | 27 | 33 |
| Omit Mergiraf and keep the same generated paths | 41 | 83 | 24 | 42 |
| Also treat root `go.mod` content conflicts as semantic | 82 | 138 | 59 | 56 |

In the first row, 27 singletons and 47 carries across 14 other syncs account for all 74. In six of those 14 syncs, residual carries share files. The second row restores the nine cases where Mergiraf matched the landed carry. The third follows the [Go module guidance](patch-stacks-and-generated-files.md#4-generated-files-regenerate-dont-merge) for root `go.mod` while retaining the special module update carry exemption.

All three rows use knowledge of what landed. They also omit flags on clean picks and failures during preparation and verification. For the [resolver comparison](../design.md#6-migration-in-units-that-each-prove-themselves), run stage 1 with the repo's declared rules and freeze its unresolved cases before looking at either resolver's output.

## Rerere

1 of 3,033 conflict hunks recurred in a later sync [measured]. Phase 1 already replays the previous sync's resolved carries, so the history is the resolution cache.

## Conflict sizes

Conflicted carries touch a median of 2 paths. The largest touch up to 1,533 paths (the top five touch 1,293 to 1,533), all generated or delete-shaped. No carry has more than 12 conflicted paths outside those two groups [measured, `results/*.jsonl`, t3code included].

## Clean picks that were not correct

160 of 2,150 clean picks were changed before landing: 103 by regeneration and 57 by hand, some of them test fixes after a clean pick [measured]. The literature puts build or test failures after clean merges at 2 to 35% ([structured-and-ai-merge.md](structured-and-ai-merge.md)).

## The TLS regression

openshift/cloud-provider-aws `main`, `release-5.1` and `release-5.2` lack upstream commit `cb19f3f1` (2026-09-03, `TLS listener → tcp IpProtocol`) [measured]. The 2026-09-10 sync dropped it with `-Xtheirs` on the carry `UPSTREAM: 1313: Add support for dual networking stack services`, and a reviewer merged it. Strict mode's content-loss check would have flagged it, and Mergiraf kept it. Upstream's unit test for the fix survived, so `go vet ./pkg/providers/v1/` fails on all three branches with `aws_test.go:4590: undefined: nlbListenerIPProtocol` [measured, output not stored]. A build gate on the sync PR would have stopped it.

`-Xtheirs` matched what landed while today's content-loss check fired on 97 files, which are false alarms or accepted losses. It differed from what landed with no content-loss signal on 6 files [measured]. One of them is a non-compiling duplicate declaration in cloud-provider-gcp, and one is whitespace only.

## Losses carried in the baseline

The 2026-10-19 cloud-provider-aws sync replayed the 2026-09-10 copy of the carry, which still deletes upstream's `nlbListenerIPProtocol` [measured: 746d75b3, 7e456ce3]. A check that compares each sync only with the previous one never flags the TLS loss again. `rebasebot audit` exists for this case.

## Upstream-preserved alarms

Alarms on landed results over the 191 content-conflicted files [measured, `intent_check.txt`]:

| Rule | Files flagged |
|---|---|
| Today's `_check_upstream_content_loss`: any missing upstream line | 150 |
| Exempt lines the original carry deleted | 116 |
| Also exempt OWNERS, `.ci-operator.yaml` and generated paths | 63 |
| Also exempt every fork-maintained path (the extra 26 are Makefiles, `.gitignore`, Dockerfiles and manifests) | 37 |

Most of the noise reduction comes from ownership, not from intent [inferred].

## Judged flags

A second model reviewed the 37 files flagged after the broad exemption [second-model review, `judge-lost-upstream`]:

| Verdict | Files |
|---|---|
| Real upstream loss | 16 |
| Intended override | 6 |
| Benign move or reformat | 15 |

The real losses include the TLS fix, upstream tests and docs replaced by carry versions, a dropped empty-zone guard and firewall configuration path in cloud-provider-gcp (both later restored by hand), and SDK exclusions in the autoscaler's `verify-gofmt.sh`. Six losses are still present: the cloud-provider-aws TLS fix, its ALPN listener tests and its external-management docs, and the autoscaler's exclusions for four vendored cloud SDKs. The autoscaler losses are latent. Verify now scans 934 SDK files that upstream skips, and `gofmt -s -l` flags none of them today.

## Resurrected lines

In 52 of the 192 non-generated conflicted files, keeping the fork side restores lines upstream deleted [measured, `interrogate/scripts/resurrect_scan.py`].

## Repeated lines

An exhaustive check of today's `_check_upstream_content_loss` found that 10 of 24 generated histories publish a lost upstream line, because the same text survives elsewhere in the file [measured, `.agents/skills/verify-upstream-content-loss` in the Python repository]. The counting rule the design chose is in [engine-measurements.md](engine-measurements.md#exhaustive-check-of-the-counting-rule).

## A rule that erases a carry

`interrogate/repro/06` [measured]. The fork backported upstream PR 77 as carry A, which adds `pkg/metrics/server.go`. Carry B switches that file to TLS on port 8443. Upstream merges PR 77 at `internal/metrics/server.go` instead. Plan drops A as absorbed, B hits modify/delete, and the delete-shaped rule deletes the file. B is empty, and TLS is gone from the tree. An intent check that compares only paths no rule touched has nothing to compare, and the loss passes.

## Binary conflicts

2 of 11,031 conflicted file entries are binary conflicts, both on a generated `.binpb` file [measured, `results/*.jsonl`, t3code included].

## Ownership rules

The 96 fork-maintained files with a residual conflict, by rule [measured]. `prefer-fork` compares each carry with its landed counterpart. `owned` compares the sync's final file with the fork's file before the sync.

| Files | n | `prefer-fork` matched | `owned` matched | What the misses were |
|---|---|---|---|---|
| OWNERS | 58 | 46 | 48 | 8 were new edits during the sync (reviewers changed, a stale file deleted). No rule produces those. |
| `.ci-operator.yaml` | 4 | 3 | 4 | |
| Makefile | 8 | 7 | 0 | The fork adds targets to upstream's file. One miss took upstream's change on a colliding hunk. |
| Dockerfiles | 6 | 5 | 4 | One carry was restructured by hand. |
| `.gitignore` | 10 | 6 | 2 | The misses kept upstream's new ignores too. `union` matched 2 of the 4. |
| `openshift*/` manifests | 10 | 8 | 4 | The misses were regenerated, so these are `generated`, not owned. |

## Mergiraf

Of Mergiraf's 45 clean outputs on the 191 content-conflicted files, 15 match what landed and 30 differ [measured]. Some differing outputs are more correct than what landed (one kept the TLS fix). One kept a duplicated Go test function and does not compile. Nothing in rebasebot can tell which is which, so Mergiraf is useful only behind a build gate.

## The t3code fork

2 conflicted carries in 15 syncs [measured, `t3code.jsonl`]. The fork's catalog merge driver matched what landed byte for byte on 11 of 11 catalog files [measured, `catalog_check.txt`]. Mergiraf matched `en.json`, the 824 KB catalog, but took 169 s, and at its default timeout it falls back to a conflict [measured, not rechecked].

The fork's one agent repair that worked had a verification brief: replay in first-parent order, verify with scripted checks, and compare patch-id and range-diff per carry [source: the fork-sync workflow prompt].

### Checking clean picks in t3code

A separate local experiment asked whether an upstream change could break code that a carry still contains. It used the 14 entries in `fork-sync/risk/cases.tsv` whose upstream tags differed, plus three variants of case 29. Each occurrence of a carry in a sync counts once. The figures below come from local files outside this repository [measured, local].

**Syntax checks.** The TypeScript command `facts/facts.mjs` collects three kinds of evidence across a sync. The first uses Git blame on files changed by both sides. The other two compare syntax across revisions. Names can refer to unrelated values.

| Check | What the command looks for | Findings on real syncs | Planted change in `mutations.py` |
|---|---|---:|---|
| `early-exit` | A new return or throw, or a changed guard, before carry code in the same function | 7 | Completing a root turn bypasses compaction in carry 6. |
| `producer` | A changed write, declaration or comment for an existing field a carry reads | 3 | Input tokens now exclude cache reads. Carries 9 and 11 still subtract them. |
| `sibling-set` | A list, union or switch omits a name whose peers share a collection or call argument position | 21 | A new list of blocking tools omits the advisor from carry 10. |

The 14 real syncs produced 31 findings on 10 of 83 carry occurrences. Nine syncs had none. One carry had 11. The analyzer made no model calls [measured, local, `results/facts/`]. Grouping notes by carry would give a reviewer ten groups across five syncs. A missing note says nothing about untested behavior [inferred].

Git replayed all 12 carries cleanly on each of the three variants. Each of the 36 trees matched the saved history. Rerunning the analyzer from the repo root on case 29 and all three variants reproduced their saved JSON byte for byte. Each variant added the expected check on the expected carries. The token change also raised a finding on carry 6 [measured, local, `facts/score-facts.sh`]. The author designed the checks with these examples in hand. Recall on unseen breaks and precision on the real syncs remain unknown.

**Locations move.** In case 28, upstream moved `pullRequest` and `agents` to the end of an outline row. The analyzer asked whether the fork's `cost` and `models` slots might disappear. In `SidebarThreadRow.tsx`, the list on upstream line 1702 at `98a435d2425` appears on line 1706 at the reviewed head `e780f7aaa78`. Blame identifies `c1ce18597c2` at both positions [measured, local]. The [analyzer example](../cli-design.md#analyzer-input-and-output) keeps the upstream and carry locations separate.

**Checking the warning.** The layout removes `pullRequest` and `agents` before appending them. It keeps `cost` and `models` in the ordinary flow. A focused test ran the layout logic from `e780f7aaa78` with content available for every slot. It placed the title, cost and models independently on the top, middle or bottom line for each of the folder, multiline folder and outline variants. Both slots appeared exactly once in all 81 combinations. Deliberately filtering them out made all 81 checks fail [measured, local]. The test covered token placement only. It did not render the UI.

In case 29, 12 of 8,753 TypeScript paths at the head appeared in both the upstream diff and at least one carry diff, before filtering tests [measured, local]. Only the early-exit check queried blame. This supports [line provenance for cited ranges](../design.md#advisory-checks-on-clean-picks) while letting other analyzers choose their own inputs [inferred].

**Model review.** Each of two runs sent 41 selected carry occurrences from the real syncs to a model. The saved responses report $5.85 and $7.22 for those calls. Including the three planted cases brings the totals to $9.06 and $10.98. A separate $0.055 selection call on case 28 skipped carry 4, whose compatibility script violated upstream lint rules [measured, local, `results/v1/`, `results/v2/`, `results/v3/28/`]. These figures describe the recorded runs. They exclude machine time and do not predict the cost of a new run.

The local review identified lint problems on three carries in case 28. The fixes between `e780f7aaa78` and `cb75e90af28` affected the compatibility script, release handling and a compaction test [measured, local]. Run the repo's lint unconditionally. Treat the syntax checks as leads for review and compare their additional value on [held-out cases](../design.md#6-migration-in-units-that-each-prove-themselves) [inferred].
