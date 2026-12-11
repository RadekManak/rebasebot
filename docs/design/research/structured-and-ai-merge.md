# Structured, semistructured and AI merge: what is known about correctness

Scope: prior art for a bot that replays downstream carry commits onto a new upstream ref (Go/Kubernetes repos plus one TypeScript monorepo), runs unattended, and opens a PR.
The merge survey dates from 2026-12-09. The change impact sources were checked on 2026-12-12.

Source tags used throughout:
- **[P]** number or claim taken from the cited paper or official doc.
- **[V]** vendor or project self-report (not peer reviewed).
- **[L]** checked locally in this session (source read or binary run).
- **[I]** my inference. Not a measured result.

Vocabulary. A *false positive (FP)* is a reported conflict that did not need a human. A *false negative (FN)*, also called an *incorrect merge*, is a clean merge that is wrong (does not build, fails tests, or changes behavior). For an unattended bot the FN rate matters most, because a FN reaches the PR looking green.

---

## 0. Bottom line for the redesign

1. **More structure trades conflicts for silent errors.** This is the most consistently replicated finding. Every study that measured both found that semistructured and structured tools cut conflicts and add FNs: Cavalcanti 2017, Cavalcanti 2019, Seibt 2021, Schesch 2024 and MergirafSemi 2026 [P]. The size of the FN increase varies a lot by tool. Spork had 11% incorrect merges vs 3% for git in Schesch 2024 [P]. JDime added only about 0.1 to 0.2 points of build/test failures in Seibt 2021 [P].
2. **A clean textual merge is not evidence of correctness.** Among merges with no textual conflict, 2.1–14.7% failed the build and 5.6–35% failed tests (Kasi & Sarma 2013) [P]. Even the merge commits developers actually pushed failed to build 2.42% of the time in Seibt 2021 [P]. The bot must build and test every replay whether or not git reported conflicts [I].
3. **Mergiraf is the only structured tool that fits this stack today.** It handles Go, go.mod, go.sum, TypeScript, JSON and YAML, is actively maintained (v0.20.0, 2026-09-26), and its safety design is conservative. It runs line merge first, falls back to line merge on parse error or timeout, and discards any structured result that does not re-parse to an isomorphic tree [L]. It also flags clean git merges that introduce duplicate declarations; a local test caught a duplicate Go `func` that git merged cleanly [L]. Still, it adds FNs relative to more conservative tools: 143 aFNs on 7,181 Go scenarios versus MergirafSemi [P].
4. **AI resolution fails exact match about half the time.** Best published exact or code-normalized match is 55–63% (Gemini 2.5 Pro on Java, Merge-Bench 2026) [P]. Every model produced "different code" on 18–47% of hunks [P]. The authors state that if a bad resolution costs twice what a good one saves, every model evaluated has negative net value [P]. Most AI papers score similarity to the human resolution and never compile the result. Only Gmerge (k-shot) and the newer product agents claim to run builds or tests.
5. **Design implication [I]:** treat any automatic resolution as a *proposal* that must pass a gate (parse, build, unit tests, plus diff review). Report which tool resolved which hunk, and default to "stop and label for a human" rather than "push". The cost model in Schesch 2024 shows that once an incorrect merge costs about 2× an unhandled one, aggressive tools lose [P]. For a sync bot whose PRs get merged by people trusting CI, that cost ratio is likely well above 2 [I].

---

## 1. Semistructured and structured merge (research tools)

| Tool | What | Status | Source |
|---|---|---|---|
| FSTMerge | Semistructured merge: program as a tree of declarations (classes, methods, fields), with method bodies merged as text. Java, C#, Python via FeatureHouse grammars. | Research prototype, dormant | Apel et al., ESEC/FSE 2011, <https://www.se.cs.uni-saarland.de/publications/docs/FSE2011.pdf>; code <https://github.com/joliebig/featurehouse/tree/master/fstmerge> |
| JDime | Java structured merge on full ASTs. "Auto-tuning" runs line merge first and switches to structured merge only for conflicting files. | Maintained research tool | Apel, Leßenich, Lengauer, ASE 2012, <https://www.se.cs.uni-saarland.de/publications/docs/ASE2012.pdf>; <https://github.com/se-sic/jdime> |
| s3m | Improved Java semistructured merge with handlers for renaming, ordering and type-ambiguity FNs | Research | Cavalcanti, Borba, Accioly, OOPSLA 2017, <https://doi.org/10.1145/3133883> |
| jsFSTMerge | FSTMerge for JavaScript (ES5) | Research, dormant | Tavares/Borba, <https://pauloborba.cin.ufpe.br/publication/2019semistructured_merge_in_javascript_systems/2019ASESemistructuredMergeJS.pdf>; <https://github.com/AlbertoTrindade/jsFSTMerge> |
| IntelliMerge | Graph-based, refactoring-aware Java merge (detects renames and moves) | Research | Shen et al., OOPSLA 2019, <https://doi.org/10.1145/3360596>; <https://github.com/symbolk/intellimerge> |
| Spork | Java structured merge using GumTree matching and 3DM-style PCS triples; preserves original formatting | Research tool; JVM startup makes it slow as a git driver | Larsén, Falleri, Baudry, Monperrus, IEEE TSE 2022, <https://arxiv.org/abs/2202.05329>; <https://github.com/ASSERT-KTH/spork> |
| Sesame | Semistructured merge that infers structure from language separators (`{ } ( ) , ;`) without a parser | Research (ASE 2024) | <https://doi.org/10.1145/3691620.3695483> |
| LastMerge | Generic (language-agnostic) structured merge, tree-sitter based | Research (arXiv 2025) | <https://arxiv.org/abs/2507.19687> |
| MergirafSemi | Semistructured fork of Mergiraf (`--semistructured=diff3`): line merge inside selected nodes such as method bodies | Research fork, not upstream (no such flag in Mergiraf main) [L] | <https://arxiv.org/abs/2608.11345> |

### Measured numbers

**FSTMerge (Apel 2011).** Average conflict reduction vs unstructured merge was 34% ± 21%. This figure is quoted by Cavalcanti 2017 [P, secondary citation].

**s3m study (Cavalcanti, Borba, Accioly, OOPSLA 2017).** Dataset: more than 30,000 merges from 50 Java projects [P].
- Conflicts reported: unstructured 19,238, semistructured 14,544 (about 24% fewer), improved s3m 9,343 (about 51% fewer than unstructured) [P].
- Merge scenarios with at least one conflict: 8.8% unstructured vs 7.1% semistructured [P].
- Added FNs per reported conflict: semistructured 20.60% ± 21.30% vs unstructured 9.62% ± 16.29% [P].
- Scenarios with at least one added FN: 4.42% (semistructured) vs 0.88% (unstructured) [P]. The authors say their estimator overstates semistructured FNs and understates unstructured ones, so the result is "not conclusive" [P].
- 92.76% of semistructured FNs came from the text-merged method bodies [P]. They also argue semistructured FNs are *harder to detect* than unstructured ones: unstructured FNs tend to cause compile errors, while semistructured FNs can be behavioral [P].
- FN detection used the compiler (duplicate declarations, type ambiguity), not tests [P].
- Improved tool vs unstructured: half the conflicts, no added FPs, at least 8% fewer FNs. Under 1 s in more than 80% of scenarios [P].

**Semistructured vs structured (Cavalcanti, Borba, Seibt, Apel, ASE 2019).** Dataset: more than 40,000 merge scenarios from more than 500 projects [P].
- Conflicts were rare under both strategies: 2.31% of scenarios (s3m) vs 1.87% (JDime) [P].
- The two strategies disagreed in 23.67% of conflicting scenarios [P].
- Semistructured produced more FPs; structured produced more FNs [P].
- Source: <https://www.se.cs.uni-saarland.de/publications/docs/CBS+19.pdf>

**Seibt, Heck, Cavalcanti, Borba, Apel, "Leveraging Structure in Software Merge", IEEE TSE 2021.** This is the key study for FNs, because it used the *project test suites as the oracle*. Dataset: 7,727 merge commits from 10 Java projects [P]. Source: <https://pauloborba.cin.ufpe.br/publication/2021leveraging_structure_in_software_merge__an_empirical_study/2021-Seibt-Leveraging%20Structure%20in%20Software%20Merge-%20An%20Empirical%20Study.pdf>

| Strategy (JDime modes) | Conflicting commits | Build failure (of non-conflicting) | Test failure (of building) |
|---|---|---|---|
| Actual developer merge commit | n/a | 2.42% | 0.53% |
| Unstructured (US) | 6.55% | 1.79% | 0.47% |
| Semistructured (SS) | 6.02% | 1.87% | 0.50% |
| Structured (S) | 5.32% | 1.93% | 0.53% |
| US→SS→S combined | 4.59% | 2.09% | 0.71% |

All values from [P]. Conflicting commits fell by up to 30%. Test failures rose 12.76% *relative* from US to S, and build failures rose 7.82% relative [P]. The authors' conclusion: combined strategies are "best of both worlds"; the increase in failures is "small" [P].
Note [I]: the human-committed merges themselves failed to build 2.42% of the time. A clean merge, or even a human merge, is far from proof of correctness.

**IntelliMerge (OOPSLA 2019).** Dataset: 1,070 merge scenarios from 10 Java projects. Conflicts 58.90% fewer than git and 11.84% fewer than jFSTMerge. Auto-merge precision 88.48% and recall 90.22%, judged against the human merge, not by tests [P].
**Independent re-evaluation (Schesch 2024):** IntelliMerge "is rarely applicable", and when applicable it produces more incorrect merges than git; 50% of its results were incorrect in that dataset [P].

**Spork (TSE 2022).** Dataset: 1,740 file merges from 119 projects. About 4× better formatting preservation than JDime (median); faster worst case; fewer and smaller conflicts than JDime [P]. The paper does not measure correctness by tests [P]. Mergiraf docs note that Spork silently deletes on delete/modify conflicts instead of reporting a conflict [P, Mergiraf docs].

**jsFSTMerge.** The authors report fewer conflicts than unstructured merge on JavaScript [P]. Independent evaluations measured it on resolving real conflicts and found little value:
- DeepMerge: correct on 3.7% of samples, and reported a conflict on 92.1% [P].
- MergeBERT: 3.6% overall accuracy [P].

**LastMerge (arXiv 2025).** Behavior differs about 10% between language-specific tools and their generic counterparts [P]. LastMerge had 15% fewer FPs than JDime. Mergiraf had 42% fewer FNs than Spork [P]. Spork and Mergiraf disagree on whether a conflict exists in 12.22% of scenarios [P].

**MergirafSemi (arXiv 2608.11345, Aug 2026).** Multilingual dataset of compilable merge scenarios. aFP and aFN are *pairwise between the two tools*, validated against the developer merge plus build and test [P].

| Language | Scenarios | MergirafSemi resolved | aFP | aFN | Mergiraf resolved | aFP | aFN |
|---|---|---|---|---|---|---|---|
| Go | 7,181 | 76.66% | 153 | 65 | 79.81% | 5 | 143 |
| Java | 1,479 | 81.27% | 44 | 15 | 85.67% | 0 | 36 |
| JavaScript | 2,842 | 82.51% | 61 | 5 | 86.14% | 4 | 53 |
| Python | 5,860 | 79.88% | 244 | 19 | 84.78% | 10 | 90 |
| Rust | 4,253 | 83.92% | 144 | 26 | 88.38% | 9 | 81 |

All values from [P]. The authors warn that "a high rate mainly reflects conservativeness rather than accuracy" [P].
Inference [I]: on Go, Mergiraf produced about 2% of scenarios (143/7,181) that were clean but broke build or tests where the semistructured variant had flagged a conflict. That is a lower bound on Mergiraf's Go FN rate, not the full rate, because cases where both tools merged wrongly are not counted.

**Schesch, Featherman, Yang, Roberts, Ernst, "Evaluation of Version Control Merge Tools", ASE 2024.** This study is the closest to what the bot needs. Dataset: 6,045 Java merges where both parents pass their tests; merges taken from main and from deleted feature branches; tests run 5× to control for flakiness [P]. Source: <https://arxiv.org/abs/2410.09934>; tools: <https://github.com/plume-lib/merging>

| Tool | Correct | Unhandled (conflict) | Incorrect (clean but fails build/tests) |
|---|---|---|---|
| git ort | 46% | 51% | 3% |
| git ort, ignore-space | 48% | 49% | 3% |
| Hires-Merge | 51% | 45% | 4% |
| Spork | 54% | 35% | **11%** |
| IntelliMerge | 24% | 26% | **50%** |
| Imports (git + import-line union) | 49% | 49% | 3% |
| IVn (Imports + Version-number bump) | 50% | 47% | 3% |
| IVn, ignore-space | 52% | 45% | 3% |

All values from [P].
- Cost model: Cost = unhandled + k × incorrect. Spork is best only if k ≤ 1. By k ≈ 2 it is the worst tool except IntelliMerge. At k = 6 it is worse than resolving every merge by hand [P].
- About 1/8 of conflicts are whitespace-only [P].
- A git wrapper that only special-cases imports beat Spork and IntelliMerge under most k [P].
- Mean test coverage of sampled projects was 53%, so "tests pass" undercounts incorrect merges [P].
- Caveat [I]: git leaves 51% unhandled here, so the sample is weighted toward hard merges. The percentages are not population rates.

**Lesson for the bot [I].** Cheap, targeted resolvers (whitespace, import unions, version-number bumps, go.mod/go.sum regeneration) capture much of the benefit at git's error rate. A general structured merge buys more automation at a measurable correctness cost. If structured merge is used, it needs a build and test gate, and its resolutions should be visible in the PR.

---

## 2. GumTree (AST differencing) and how tree diff relates to merge

- **What:** Computes an edit script (insert, delete, update, move) between two ASTs. Matching runs in two phases: top-down matching of large isomorphic subtrees, then bottom-up matching of containers by their share of matched descendants [P, Mergiraf architecture doc].
- **Paper:** Falleri, Morandat, Blanc, Martinez, Monperrus, "Fine-grained and accurate source code differencing", ASE 2014, <https://doi.org/10.1145/2642937.2642982>. Human evaluation found output good for 137/144 file pairs (95.1%). It matched more nodes than ChangeDistiller in 65.49% of cases [P, as reported in the paper's abstract and slides].
- **Status:** v4.1.0 released 2026-10-09, with a 4.2.0 nightly. Since v4.0 it has a tree-sitter based generator covering many languages [L, GitHub releases]. <https://github.com/GumTreeDiff/gumtree>
- **Relation to merge:** Spork and Mergiraf both use GumTree matching to build node identity across base, left and right before merging PCS triples. A wrong match leads straight to a wrong merge. For that reason Mergiraf uses a more conservative matcher for left↔right than for base↔side [P, Mergiraf architecture doc].
- **Lesson [I]:** tree diff is a better *review* tool than merge engine for the bot. Use it (or difftastic) to show reviewers what a carry commit changed structurally after replay.

**Difftastic** (structural diff for review): 0.72.0 released 2026-10-29, tree-sitter based, not a merge tool [L]. Linux asset: `https://github.com/Wilfred/difftastic/releases/download/0.72.0/difft-0.72.0-x86_64-unknown-linux-gnu.tar.gz`. Use it as `GIT_EXTERNAL_DIFF=difft` or `git diff --ext-diff` to review range-diffs of replayed carries [I].

---

## 3. Mergiraf

- **What:** Syntax-aware git merge driver in Rust, built on tree-sitter. It follows Spork's architecture: parse → GumTree matching → class mapping → PCS triples → merge → rebuild → render [L, `doc/src/architecture.md`].
- **Repo:** <https://codeberg.org/mergiraf/mergiraf>. Docs: <https://mergiraf.org>.
- **Status as of 2026-12-09** [L, Codeberg API]:
  - Latest release v0.20.0, published 2026-09-26. Previous releases: v0.19.1 (2026-09-01), v0.19.0 (2026-08-16), v0.18.0 (2026-07-14), v0.17.0 (2026-05-07).
  - Last commit 2026-12-05. About 490 stars, 92 open issues, 19 open PRs. Has a GOVERNANCE.md and a members list.
  - Active.
- **Languages relevant here** [L, `mergiraf languages` on v0.20.0]:
  - Go (`*.go`), `go.mod`, `go.sum`/`go.work.sum`.
  - TypeScript (`*.ts`, `*.mts`, `*.cts`) and TSX; JavaScript; JSON; YAML; TOML; Makefile; Bash; Starlark; HCL; XML.
  - Not supported: Dockerfile, Markdown, protobuf. These fall back to line merge [I, from the absence in the list].

**How it plugs into git** [L, `doc/src/usage.md`]:
1. *Merge driver* (recommended). Git config:
   ```ini
   [merge "mergiraf"]
       name = mergiraf
       driver = mergiraf merge --git %O %A %B -s %S -x %X -y %Y -p %P -l %L
   ```
   Plus `* merge=mergiraf` in `.gitattributes` or `.git/info/attributes`; `mergiraf languages --gitattributes` prints a per-extension list. Works for merge, rebase, cherry-pick and revert; git ≥ 2.44 recommended. Disable per command with `mergiraf=0 git rebase ...`.
2. *Post-hoc*: `mergiraf solve <file>` on a file with conflict markers. Requires `merge.conflictStyle=diff3` (not `zdiff3`), because it reconstructs base, left and right from the markers. It keeps `<file>.orig` by default; `-p` prints to stdout instead.
3. Other subcommands:
   - `mergiraf review <merge-id>` shows how the result differs from a plain line merge.
   - `mergiraf report` creates a repro archive.
   - Options: `--compact`, `-L <lang>`, `--allow-parse-errors` (on by default only for C, C++ and HTML), `--timeout <ms>` (default 10 s full / 5 s fast; on timeout it falls back to git's result).
   - Exit code: 0 when clean, 1 when conflicts remain [L, `src/main.rs`].

**Safety design** [L, read in `src/merge.rs`, `src/line_based.rs`, `src/structured.rs`]:
1. **Line merge first.** If git-style line merge is clean *and* has no "additional issues", that result is returned unchanged. Mergiraf then behaves exactly like git.
2. **Clean line merges get re-parsed.** The output is parsed, and a parse failure or duplicate signatures (two siblings with the same key in a commutative parent, such as two `func helper` or two identical JSON keys) marks it "has additional issues". The structured path then runs and normally turns the problem into a conflict.
   - Local test with Go [L]: both sides added `func helper()` in different places. `git merge-file` exited 0 with two definitions (would not compile). `mergiraf merge` exited 1 with a conflict.
   - Mergiraf can therefore *reduce* some git FNs, as well as add others [I].
3. **Fast mode** (default as a driver): solves only the conflicted regions of the line merge, reconstructing the three sides from the conflict hunks. Full structured merge runs only when needed.
4. **Fallbacks:**
   - A parse error in any revision means line merge.
   - Timeout means git's result.
   - Unsupported tree inconsistencies fall back to local diff3 on that node.
   - Delete/modify always produces a conflict (unlike Spork).
5. **Revision check:** before accepting a structured result, it re-parses the rendered text (each conflict side, when conflicts remain) and requires the result to be *isomorphic* to the merged tree. Otherwise the merge is discarded ("merge discarded after isomorphism check").
6. **Audit trail:** every solved file logs `Solved N conflicts. Review with: mergiraf review <id>`.

**Known limits:**
- Syntax-level only. It cannot see semantic conflicts, such as an upstream signature change breaking a carried call site [I].
- Order-insensitive merging applies only to "commutative parents" configured per language. Uniqueness "signatures" are defined for imports, method signatures, struct fields and keys [L, `doc/src/conflicts.md`]. These are heuristics: an ordering that matters semantically but is marked commutative would merge silently [I].
- FN data on Go: 143/7,181 aFNs vs MergirafSemi [P, §1].

**Lesson [I]:** Mergiraf is a low-risk first step because it is a strict superset of git's clean results except where it resolves conflicts. Steps:
1. Install it as the driver in the bot's clones.
2. Record the `Solved N conflicts` log lines and attach `mergiraf review` output to the PR.
3. Never treat a Mergiraf-solved carry as equivalent to a clean one. Require build and tests, and show a label such as `auto-resolved:mergiraf`.

### Install the latest Mergiraf release on Linux x86_64

Release asset for v0.20.0 (latest as of 2026-12-09, from the Codeberg API):
`https://codeberg.org/mergiraf/mergiraf/releases/download/v0.20.0/mergiraf_x86_64-unknown-linux-gnu.tar.gz`
- Static musl build: `.../v0.20.0/mergiraf_x86_64-unknown-linux-musl.tar.gz`.
- SHA-256 of the gnu tarball as downloaded here: `4341127da8d1da29eced669fbacc1e5d6e530115098de0b82cc9dc551a1acf37` [L]. The release publishes no checksum file, so this is only the value observed in this session.
- The tarball holds one file, `mergiraf`.

```bash
mkdir -p ~/.local/bin /tmp/mergiraf-dl && cd /tmp/mergiraf-dl
curl -fsSLO https://codeberg.org/mergiraf/mergiraf/releases/download/v0.20.0/mergiraf_x86_64-unknown-linux-gnu.tar.gz
sha256sum mergiraf_x86_64-unknown-linux-gnu.tar.gz   # expect 4341127d...acf37
tar -xzf mergiraf_x86_64-unknown-linux-gnu.tar.gz && install -m 0755 mergiraf ~/.local/bin/
mergiraf --version                                   # mergiraf 0.20.0
git config --global merge.conflictStyle diff3
git config --global merge.mergiraf.name mergiraf
git config --global merge.mergiraf.driver 'mergiraf merge --git %O %A %B -s %S -x %X -y %Y -p %P -l %L'
# per repo, without touching tracked files:
mergiraf languages --gitattributes >> .git/info/attributes
# or on an already-conflicted file:
mergiraf solve path/to/file.go
```

To find the newest release later: `curl -s https://codeberg.org/api/v1/repos/mergiraf/mergiraf/releases?limit=1`.
Alternatives: `cargo binstall mergiraf`, `cargo install --locked mergiraf`, or a distro package [P, `doc/src/installation.md`].

---

## 4. SemanticMerge / Plastic SCM, and newer syntax-aware tools

- **SemanticMerge (Códice / Unity):** discontinued as a standalone product on 2022-04-05. New licenses and renewals are no longer sold; the technology lives on only inside Unity Version Control (formerly Plastic SCM) [P, <https://www.plasticscm.com/semanticmerge>]. Not usable as a git merge driver for this bot [I].
- **weave (Ataraxy Labs):** <https://github.com/Ataraxy-Labs/weave>. Status: Rust, MIT/Apache-2.0, v0.7.1 released 2026-11-02, about 1.4k stars, last push 2026-12-05 [L, GitHub API].
  - **Approach:** entity-level merge. Tree-sitter parses files into functions, classes and keys, matches entities by name, type and scope, and merges per entity. Claims 38 languages, including Go, TypeScript, JSON and YAML.
  - **Gate:** ships a `weave land --verify-cmd '<build && test>'` gate that labels each conflicted file PROVEN, VERIFIED or REFUSED [V].
  - **Benchmarks are self-reported [V]:**
    - On 31 hand-made scenarios: 31/31 correct outcomes, vs Mergiraf v0.16.3 at 28/31.
    - On the first 500 real merge commits of golang/go (1,667 file merges): 120 wins and 37 regressions. Only 33% of wins were byte-identical to what the human committed.
    - TypeScript (1,280 file merges): 15 wins, 15 regressions, 53% human match.
  - **Lesson [I]:** promising and explicitly verification-oriented. But it is young, the vendor runs its own benchmarks, and its low Go human-match rate on "wins" means the output often differs from what a person would write. Evaluate it side by side with Mergiraf on the bot's own replay corpus before adopting.
- **Hires-Merge** (`git-hires-merge`): re-merges git conflict hunks at finer granularity. In Schesch 2024: 51% correct, 4% incorrect [P].
- **plume-lib/merging** (Imports, Version-Numbers, IVn): simple git wrappers that match or beat structured tools under k ≥ 2 [P, §1]. <https://github.com/plume-lib/merging>
- **Sesame, LastMerge, MergirafSemi:** academic, see §1.
- **IDE built-ins:** JetBrains and VS Code ship line-based 3-way merge editors. Their AI features are covered in §5. I could not source any IDE that ships a structured merge engine.

---

## 5. AI/ML merge resolution

The metric matters more than the headline number:
- **EM (exact match)** to the developer's committed resolution. A lower bound on correctness, but blind to equivalent rewrites.
- **Similarity** (BLEU, edit distance). Weaker still.
- **Compiles / tests pass.** Closer to correctness but bounded by test coverage.

Almost all ML papers use EM or similarity. EM does not imply correctness either, because the human resolution may itself be wrong (2.42% of human merges failed to build in Seibt 2021 [P]).

| Work | Dataset | Metric | Headline | Says about verifying output |
|---|---|---|---|---|
| **DeepMerge** (Dinella et al., TSE 2022) <https://arxiv.org/abs/2105.07569> | 8,719 non-trivial JS resolutions | EM top-1 | 37% overall (top-3 41.7%); 78% on merges of ≤3 lines; semistructured baseline 4% [P] | Restricted to resolutions that are interleavings of existing lines; no build or test check [P] |
| **MergeBERT** (Svyatkovskiy et al., ESEC/FSE 2022) <https://arxiv.org/abs/2109.00084> | Real merge commits in JS, TS, Java, C#; user study with 25 devs and 122 conflicts | Token-level classification, EM | 63–68% accuracy; about 3× over semistructured, about 2× over prior neural [P] | User study: devs "would accept at a higher rate than estimated by automatic metrics" [P], i.e. EM undercounts acceptable answers. Never released [P, Merge-Bench] |
| **Gmerge** (Zhang et al., ISSTA 2022) <https://www.microsoft.com/en-us/research/uploads/prod/2022/07/issta22-merge-conflicts-llm.pdf> | Microsoft Edge textual and semantic conflicts | EM to developer fix, k-shot GPT-3, 10 trials | 64.6% on semantic conflicts; 60.0% on header-file textual conflicts [P] | Targets *semantic* conflicts (textually clean, build-breaking) [P]. Notable because a sync bot meets exactly these |
| **MergeGen** (Dong et al., ASE 2023) <https://doi.org/10.1109/ASE56229.2023.00155> | MergeBERT-style data (Java main table, plus other languages) | Precision (EM among attempted) and accuracy (EM overall) | Java: precision 69.2 / accuracy 67.7, which is +8.3 / +7.1 over MergeBERT. JDime 26.3 / 21.6; diff3 85.5 / 2.2 [P] | Generative, so it can emit new tokens. Outputs are kept only if they pass a tree-sitter syntax check; no build or test [P] |
| **ConGra** (Zhang et al., 2024) <https://arxiv.org/abs/2409.14121> | 44,948 conflicts, 34 projects (C, C++, Java, Python), graded by difficulty | Similarity (counts as correct if any metric > 80%) | Longer context did not help; general LLMs beat code LLMs on precision [P] | Merge-Bench criticizes the > 80% similarity rule as accepting functionally wrong output [P] |
| **sMerge** (Dong et al., ASE 2024) <https://doi.org/10.1145/3691620.3694993> | Conflicts from various projects | Behavior-based, via generated tests | Resolves by finding behaviors that differ and generating tests (search-based, GPT-based, manual) to choose [P, abstract] | Moves verification into resolution: *tests decide*, not similarity |
| **Merge-Bench / LLMergeJ** (Schesch & Ernst, arXiv 2605.25890, 2026) <https://arxiv.org/abs/2605.25890> | 7,938 conflict hunks from 1,439 repos, 11 languages incl. Go and TS | Exact text, and code-normalized equivalence; separately counts "different code" and "left conflict" | Java: Gemini 2.5 Pro 54.7% EM / 62.5% normalized; o3 Pro 46.1/54.3; Claude Opus 4 44.4/51.2 (left 21.2% unresolved); RL-trained 14B LLMergeJ 48.8/58.9. Best models resolve < 60% correctly [P] | "Different code" rates of 18–47%. "If a bad resolution is twice as bad as a correct resolution is good, then all of the models provide negative benefit." Abstaining (leaving the conflict) is a valid answer and is rewarded [P] |
| **LLM vs search-based** (Campos Junior & Murta, arXiv 2605.16646, 2026) | Thousands of conflicts in Java, C#, JS, TS | Similarity to developer resolution | MergeGen handles imbalanced conflicts well but truncates or empties on large or non-English input; search-based generalizes better [P] | Recommends hybrids; no build check [P] |
| **Rover** (Zhang et al., arXiv 2605.17279, 2026) | Compared against standalone LLMs, MergeGen, WizardMerge | Character, lexical and semantic similarity | Program-analysis context (multi-layer code property graph across files) improves LLM resolutions [P] | Context matters: conflicts depend on code outside the hunk [P]. Schesch 2024 found the same for heuristic tools |
| **BUCOR-style build-conflict repair** (arXiv 2507.19432, 2025/26) | 88 real build conflicts, 21 types | Correct fix | Candidate for 65/88; correct for 34/88 (39%) [P] | Even targeted build-conflict repair is correct well under half the time |

**Product features (status Dec 2026):**
- **GitHub Copilot.**
  - Since 2026-03-26, `@copilot merge in main and resolve the conflicts` on a PR runs the cloud agent, which "check[s] that the build and tests still pass, and then push[es]" [P, <https://github.blog/changelog/2026-03-26-ask-copilot-to-resolve-merge-conflicts-on-pull-requests/>].
  - A "Fix with Copilot" button in the PR merge box followed (secondary report). GitHub Mobile support came on 2026-07-08 [P, changelog].
  - Since 2026-10-28, "Agent Merge" can watch a PR and fix failing checks and/or conflicts. Docs state "Agent Merge does not remove the need for human review". It does not support PRs from forks or stacked PRs. The docs do not say whether it merges or rebases [P, <https://docs.github.com/en/copilot/how-tos/copilot-on-github/use-copilot-agents/watch-and-fix-pull-requests>].
- **JetBrains.**
  - AI Assistant adds "Merge with AI" in the Merge Revisions dialog; the user reviews the result and applies it [P, JetBrains help "AI in VCS integration"].
  - AI Assistant is being replaced by JetBrains Air, where conflicts go to an agent session. AI Assistant gets no fixes or support after 2027-01-08 [P, <https://www.jetbrains.com/help/ai-assistant/switch-to-air.html>].
- **VS Code.**
  - 1.105 (Sept 2025) added "Resolve Conflicts with AI", marked experimental [P, <https://code.visualstudio.com/updates/v1_105>].
  - It starts an agent chat with the merge base and both sides as context, and can be customized through AGENTS.md.
  - Available only in the plain editor, not the 3-way merge editor [P, VS Code docs].
- **Graphite:** I found only a marketing guide, no primary product doc with measurable claims. Omitted.

**Gap between EM and semantic correctness [P + I].**
- EM undercounts: MergeBERT's user study and Merge-Bench's normalized-equivalence column both show this [P].
- EM also overcounts, when the human answer is broken [I, from Seibt 2021's 2.42% human build-failure rate].
- Similarity metrics (ConGra) overcount badly [P].
- No paper I found reports test-pass rates for LLM resolutions at scale. Schesch 2024 has the methodology but evaluated only non-ML tools [P].
- So for an unattended bot, published AI accuracy numbers do not predict the incorrect-merge rate [I].
- What the evidence does support:
  - Let the model abstain.
  - Score abstention as better than a wrong answer.
  - Gate every AI resolution on build, tests and human review.
  - Give the model context beyond the hunk: the upstream commit message, the carry's intent and related files (Rover, Schesch 2024) [P + I].

---

## 6. Semantic (higher-order) conflicts: clean merges that break

| Study | Data | Finding |
|---|---|---|
| Brun, Holmes, Ernst, Notkin, ESEC/FSE 2011 → TSE 2013 <https://www.cs.ubc.ca/~rtholmes/papers/tse_2013_brun.pdf> | 9 OSS systems; build and test evaluated on 5,355 merges of Git, Perl5, Voldemort | 76% clean, 16% textual conflict, 1% build failure, 6% test failure. "33 percent of the 399 clean textual merges led to build or test conflicts" [P] |
| Kasi & Sarma, ICSE 2013 (Cassandra) <https://epiclab.github.io/publications/icse13-kasi.pdf> | 4 OSS projects (Perl, Storm, Jenkins, Voldemort) | "Of the clean merges 2.1% to 14.7% had build failures, and 5.6% to 35% … test failures" [P]. Voldemort: 35% test failures |
| Seibt et al., TSE 2021 | 7,727 merge commits, 10 Java projects | Clean git-style merges: 1.79% build failure, 0.47% test failure. Developer merge commits: 2.42% build, 0.53% test [P] |
| Shen et al., TOSEM 2022, "A Characterization Study of Merge Conflicts in Java Projects" <https://doi.org/10.1145/3546944> | 117,218 merge scenarios, 208 Java repos | 15,886 textual conflicts vs 79 build and 33 test conflicts detected; higher-order conflicts "harder to detect and resolve" [P, abstract] |
| Da Silva et al., JSEP 2022, "Build conflicts in the wild" <https://doi.org/10.1002/smr.2441> | 451 Java projects (Travis CI logs) | 239 build conflicts identified from CI logs, with their structure and resolution patterns classified [P, abstract] |
| Schesch et al., ASE 2024 | 6,045 Java merges, both parents green | git produced 3% incorrect (clean but failing) merges [P] |
| Cavalcanti 2017 | 30k merges | Semistructured FNs are mostly behavioral, while unstructured FNs mostly cause compile errors [P] |

Notes:
- The Brun summary sentence is ambiguous. The figure breakdown gives (1% + 6%) / (76% + 7%) ≈ 8% of textually clean merges failing build or tests, while "33%" matches the share of *all conflicts* that were higher-order [I, arithmetic on [P] figures]. Cite the 76/16/1/6 breakdown, not the 33% claim.
- Kasi & Sarma's abstract gives merge conflicts as 7.6–19.3% and the body as 4.2–19.3% [P]. The paper is internally inconsistent here.
- Detection rates in mining studies (Shen 2022) are far lower than in replay-with-tests studies (Brun, Kasi). Mining without a build undercounts [I].

**What this teaches the bot [I].** A carry replayed cleanly onto new upstream is exactly a "clean merge". The literature puts build or test breakage in that state anywhere from about 2% (well-tested Java, single merges) to 15–35% (some projects, longer divergence). A sync bot accumulates divergence over many upstream commits at once, so the risk is likely toward the high end. Therefore:
1. Always build, vet and unit-test after replay, independent of conflict status.
2. Run `go build ./... && go vet ./...` and `go mod tidy`/`verify` per carry (or bisect on failure) so the PR can name *which carry* broke against *which upstream change*.
3. Surface "clean but red" as its own state, distinct from "conflict".

---

### Change impact analysis

The following sources address different parts of the problem. The [research notes](../research-note.md#evidence-labels) define the evidence labels used here.

- **Can the changes interfere?** [Horwitz, Prins and Reps](https://research.cs.wisc.edu/wpis/papers/toplas89.pdf) compare each variant with a common base. They use dependence graphs and program slices to approximate the effects of edits in a restricted programming language [source].
- **Which tests could expose the change?** [Chianti](https://www.franktip.org/pubs/oopsla2004.pdf) connects changed Java code to affected tests and identifies the changes relevant to each test. [Ekstazi](https://users.ece.utexas.edu/~gligoric/papers/GligoricETAL15EkstaziTool.pdf) records which files a test depends on at runtime to select tests for a later run [source].
- **Can an analyzer detect a semantic conflict?** Borba and colleagues have studied [static analysis of interference](https://pauloborba.cin.ufpe.br/publication/2024lightweight_semantic_conflict_detection_with_static_analysis/2024-Galileu-Lightweight-Semantic-Conflict_Detection_with_Static_Analysis.pdf) and [dynamic detection of overriding assignments in JavaScript](https://pauloborba.cin.ufpe.br/publication/2024semantic_conflict_detection_via_dynamic_analysis/2024-Amanda-Semantic-Conflict-Detection-via-dynamic-analysis.pdf) [source].

For a sync, a useful finding connects a particular upstream edit to a carry and suggests a test. A name match or change in coverage alone cannot establish that the fork's behavior broke [inferred]. The [local TypeScript experiment](corpus-replay.md#checking-clean-picks-in-t3code) illustrates the review load.

## 7. Open questions this research could not settle

- Do changes in test coverage reveal that an upstream exit bypassed a carry? Compare coverage on the previous fork and the replayed head under the same test. Check whether a focused assertion confirms the loss.
- How many additional breaks would a type-aware Go analyzer or a TypeScript analyzer find beyond the repo's required checks? Compare on unseen clean replays, including harmless changes to similarly named fields.
- No test-validated FN rate for Mergiraf on Go or TypeScript beyond the pairwise MergirafSemi numbers. Running both the bot's history replay and Mergiraf with build and tests on the real repos is the only way to get the rate that matters [I].
- No large-scale study of LLM resolutions scored by tests rather than EM [P, absence across the sources above].
- Commercial products (Copilot Agent Merge, JetBrains Air) publish no accuracy or error-rate data [P, absence in docs].
