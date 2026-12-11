# Implementation language for a downstream fork sync tool

Research snapshot dated 2026-12-10, with the corpus spike in section 2b from 2026-12-11. Host for sections 1 and 2: 12-vCPU AMD EPYC VM, Fedora kernel 7.3.8, load average 6 to 15 during runs. Host for section 2b: a shared 10-core workstation with 47 GB RAM, load average about 5 to 10, so its timings are ratios, not absolutes. Toolchains: git 2.56.1, Go 1.27.4, Rust 1.100.1, CPython 3.13.18, Node 26.15.0, Bun 1.4.5. Prototypes, fixtures and raw outputs are in `prototype/lang/` in the research workspace, which is not in this repository. Each cell below carries one label: **measured** (run on this host), **source** (read from code or a primary page, linked), or **inferred** (reasoning from the other two).

## Recommendation

Write it in **Go**, and shell out to the `git` binary for every merge, patch-id, range-diff and commit-tree step. Run the merges through one long-lived `git merge-tree --write-tree --stdin` per replay.

The deciding evidence:

1. **Every language calls git.** libgit2 skipped the config-defined merge driver. go-git has no three-way merge. isomorphic-git failed all three fixture cases. Only gitoxide merges in process. It matched git on the fixture, but over 2,465 corpus carry picks it gave git's tree, status and conflicted paths on 2,453, and only after two non-default settings. Gitoxide 0.91 has no push, patch-id or range-diff, and it takes merge attributes from a chosen tree only through its low-level API (section 2b). Even a Rust tool would still call git.
2. **Batch git is the fastest replay, in any language.** In the per-call loops, git child time was 90 to 98 percent of wall time, and the language medians traded places between runs. One long-lived `git merge-tree --stdin` removes most of that cost: 45 to 97 ms for a 35 to 40 carry stack, against 300 to 470 ms with one process per merge and 0.4 to 4.0 s with gix (section 2b). Only Node stood out, at about 250 ms of startup.
3. **Go ships as one static file without extra tooling.** A CLI with cobra, go-github and GitHub App auth built with `CGO_ENABLED=0` into an 8.1 MB static binary. The Rust equivalent with octocrab is 8.1 MB but links glibc. Its static musl build failed because `ring` needs a musl C compiler. Python needs an interpreter plus a 27 MB venv, and its imports take 0.7 to 1.25 s. Bun's single file is 109 MB.
4. **Go's libraries fit the forge side.** go-github and ghinstallation for GitHub and App auth, `text/template` in the standard library for the design's subject and title templates, `sigs.k8s.io/yaml` for config, and Prow's Go code for OWNERS and labels (section 3).
5. **The users and maintainers write Go.** 38 of 44 repositories that run rebasebot in openshift/release are Go. So are 167 of 207 active kubernetes-sigs repositories and 290 of 488 in openshift. Prow and ci-tools, the systems that run the tool, are Go. Today's rebasebot image already installs a Go 1.25.9 toolchain because its builtin hooks run `go mod`.

**Runner-up: Rust.** Its type system catches more mistakes at compile time, and most comparable stack tools use it: jj, git-branchless, git-absorb, stgit and Mergiraf. Its in-process merge engine is slower than batch git on real stacks and differs from git on 12 corpus picks, and Kani produced no verdict on the design's upstream-preservation check (section 2b). It also loses on contributors, forge-side libraries, a 305 s clean build against Go's 70 s, 187 crates against 7 Go modules, and static linking that needs a C cross toolchain.

## 1. Library capability

Fixture: `prototype/lang/fixture/build-fixtures.sh`. One base, one upstream commit and three carries:

- `custom.dat` uses `merge=mycustom`, defined in git config as a shell script that writes a marker line.
- `src/old.txt` is renamed upstream and edited by the carry.
- `conflict.txt` has a conflict where zdiff3 moves the shared line `shared_top` outside the markers.

Ground truth is `git merge-tree --write-tree -z --messages -Xfind-renames` with `merge.conflictStyle=zdiff3`. Its output is in `fixture/git-ground-truth.txt`.

| Library, version | Config-defined driver | Rename detection | zdiff3 | Result | Label |
|---|---|---|---|---|---|
| git CLI 2.56.1 | yes | yes | yes | Tree ids `b539dd05`, `bdc86f64`, `0c578e17` | measured |
| gitoxide `gix` 0.91.0 | yes, driver ran with `L=7` | yes | yes | Same three tree ids as git when given git's labels. Same 50 trees as git on the replay fixture, including the 3 conflicted ones. | measured |
| libgit2 1.9.7 via git2-rs 0.21.0 | **no**, reported a conflict on `custom.dat` | yes | yes, through `merge_file_from_index` with `style_zdiff3` | `merge_trees` writes no marker blobs. Drivers must be registered in C through `git_merge_driver_register`. git2-rs has no binding for it. | measured, [source](https://github.com/libgit2/libgit2/blob/v1.9.7/src/libgit2/merge_driver.c) |
| libgit2 1.9.7 via pygit2 1.21.0 | **no** | yes | **no** for marker text, because `merge_file_from_index` takes no style flag and emitted two-way markers | | measured |
| go-git v6 main `5496cc5`, v5.19.4 | **no** | **no** | **no** | `Merge` supports only fast-forward. Strategy 1 returns `unsupported merge strategy`. | measured, [source](https://github.com/go-git/go-git/blob/5496cc5de9f8fee5297221216c0a2e59103859ab/repository.go) |
| isomorphic-git 1.45.7 | **no**, accepts only a JS callback | **no**, rename became `deleteByUs` | **no**, emits two-way markers only | `MergeConflictError` on all three cases | measured |

Gitoxide caveats, from source. `merge_resource_cache` reads attributes from the index or the HEAD tree. No high-level option pins the attribute source the way `--attr-source` does, which the design requires for bare jobs. The gix 0.91 crates contain no patch-id or range-diff. A grep of the vendored sources found neither. Tools built on gix still shell out to git: stgit runs `git apply` and `git diff-tree` ([stupid/context.rs](https://github.com/stacked-git/stgit/blob/master/src/stupid/context.rs)), and jj runs fetch and push through [git_subprocess.rs](https://github.com/jj-vcs/jj/blob/main/lib/src/git_subprocess.rs).

**Conclusion.** The tool shells out to git in any language. Library choice matters for GitHub, config, templates, the CLI and packaging.

## 2. Measurements

The replay prototypes are `python/replay.py`, `go/cmd/replay`, `rust/src/main.rs` and `ts/replay.ts`. Each one runs the design's per-carry `git merge-tree` over 50 dependent carries, threads the result tree forward and validates the `-z` output. Of the 50 carries, 40 are clean, 5 use the custom driver, 2 cross a rename and 3 conflict. All five builds printed byte-identical output, md5 `4d5ffa87a592`. `rust/src/bin/replay_gix.rs` runs the same loop in process with gix and produced the same final trees. The harness is `bench/bench.py`, which interleaves candidates each round.

| Candidate | Replay wall, 9 rounds | Replay wall, 15 rounds | Git child time, 15 rounds | Startup, `--version` | Label |
|---|---|---|---|---|---|
| Python 3.13 | 1203 ms | 876 ms | 805 ms | 58 ms | measured |
| Go, static | 853 ms | 1118 ms | 1085 ms | 9 ms | measured |
| Rust, static-pie musl | 872 ms | 803 ms | 783 ms | 2.5 ms | measured |
| Node 26, TS type stripping | 1545 ms | 1628 ms | 1318 ms | 256 ms | measured |
| Bun 1.4.5 `--compile` | 1256 ms | 897 ms | 826 ms | 20 ms | measured |
| Rust gix in process | 403 ms | 403 ms | not applicable | not applicable | measured |
| bash loop, same 50 git calls | | 847 ms, one run | | | measured |

Values are medians. Min-to-max ranges ran to 2x and 3x because of host load. See `bench/results.txt` and `bench/results-15.txt`. Git dominates every subprocess variant, and these loops start one git process per carry. A long-lived `git merge-tree --stdin` removes that cost (section 2b). Production runs spend minutes on clone, `go mod vendor` and `make verify`, so sub-second replay differences do not matter there. That last point is inferred.

Artifact for a realistic CLI skeleton with GitHub App auth, PR listing, JSON output and a CLI framework (`go-full/`, `rust-full/`, `ts-full/`, `python/.venv-full`):

| Candidate | Artifact | Static single file | `--help` or import time | Clean build | Label |
|---|---|---|---|---|---|
| Go: cobra 1.10.2, go-github v88, ghinstallation 2.19.0 | 8,077,472 B | yes, `CGO_ENABLED=0` | 0.00 s, below timer resolution | 70 s with empty GOCACHE including stdlib; 0.43 s incremental | measured |
| Rust: clap 4.6.10, octocrab 0.55.5, tokio | 8,118,408 B, links libc and libgcc_s | **no** as built. The musl target failed in `ring`: `failed to find tool "x86_64-linux-musl-gcc"` | 0.00 s | 305 s; 16 s incremental | measured |
| Rust replay prototype without network dependencies | 508,608 B | yes, static-pie musl | 2.5 ms | | measured |
| Python: PyGithub 2.11.0, GitPython 3.2.1, click 8.5.1 | 27 MB venv plus interpreter | no | 0.72 to 1.25 s import, median 0.87 s | none | measured |
| Bun: commander, @octokit/rest, @octokit/auth-app | 109,471,920 B | yes | 0.06 s | 4 s | measured |
| Node: same code | 19 MB node_modules plus a 153 MB node binary | no | 0.34 s | none | measured |

Clean build starts from an empty cache and compiles every dependency. Incremental is a rebuild after editing the CLI's own code, with dependencies already compiled. The Rust build profile and the number of runs were not recorded, and neither `cargo check` nor test time was measured, so 16 s is an upper bound on Rust's edit loop.

Every candidate still needs git 2.43 or newer on the host for `merge-tree -X`, so even a static binary is "one file plus git". That requirement comes from the [Git 2.43 notes](https://github.com/git/git/blob/v2.56.1/Documentation/RelNotes/2.43.0.adoc). Prow step images and developer laptops already carry git. That last point is inferred.

## 2b. Corpus spike: gix against batch git

Throwaway prototype in `prototype/rust-spike/` in the research workspace. Its `REPORT.md` lists the commands. All results are measured.

**Differential.** 2,465 carry picks across 175 syncs in the 10 corpus forks, each merged by `git merge-tree --write-tree -z --messages --merge-base=<carry^> <onto> <carry>` and by gix 0.91 `merge_trees`. A pick matches when status, tree ID and conflicted-path set all agree.

| gix configuration | Picks matching git |
|---|---|
| defaults (myers diff, `has_unresolved_conflicts`) | 2,422 (98.3%) |
| histogram diff | 2,439 (98.9%) |
| histogram, clean when the index has no unmerged entries | 2,453 (99.5%) |

Of the 26 differences under histogram diff, 14 are status only: gix calls a directory-rename split unresolved where git merges cleanly to the same tree. Eleven are vendored trees with many near-identical files, where gix and git pair renames differently, so the conflicted paths and sometimes the tree differ. No setting changes this. One is a single conflict hunk that git splits in two.

**Attribute source.** gix's `merge_trees` reads attributes from the index or HEAD only. Replacing the public `attr_stack` field on the blob merge platform and calling the low-level `tree()` merge gives the same tree as `git --attr-source=<tree> merge-tree` on a fixture with a union and an external driver.

**Sequential replay**, medians of 9 rounds. Every mode produced the same final tree.

| Mode | cluster-api-provider-aws, 40 carries | cluster-api, 35 carries |
|---|---|---|
| gix `merge_trees` | 3,980 ms | 2,336 ms |
| gix low-level API, caches built once | 2,359 ms | 408 ms |
| git, one process per merge | 471 ms | 298 ms |
| git, one `merge-tree --stdin` | 97 ms | 45 ms |

gix's time goes to rename detection, about 1.9 s on cluster-api-provider-aws, and to rebuilding its index and attribute cache on every `merge_trees` call. With renames off and caches reused it is still 3 to 5 times slower than batch git.

**Missing in gix 0.91:** push, patch-id and range-diff. Notes exist only at the low-level API. A 150-line patch-id over gix matched `git patch-id --verbatim` on 12 of 12 carries. The full corpus was not run.

**The upstream-preservation check.** The Rust experiment enumerated 48,228,544 base, upstream and carry triples in 17 s. Each sequence used at most five lines and three distinct line texts. It tested three variants on results its own diff3 model classified as clean. The [counting results and Git counterexample](engine-measurements.md#exhaustive-check-of-the-counting-rule) show the limits of that model. Variant v2 flagged no clean model results but missed 184,452 of 1,115,553 single drops (16.5%).

The smallest v2 miss: base `[0]`, upstream `[0,1]`, carry `[1,0]`, result `[1,0,1]` with its last line dropped. The carry added the text upstream added, so a count cannot tell which copy is gone. Telling them apart needs to know which side produced each result line.

**Kani.** Kani 0.68.0 with CBMC 6.11.0 built the six harnesses. The four that ran, v1 and v2 soundness and completeness at 3-line inputs, gave no verdict after about 800 s each and were stopped.

## 3. Ecosystem

Repository metadata was fetched on 2026-12-10 and is in `prototype/lang/ecosystem-repos.txt`.

| Need | Go | Rust | Python | TypeScript |
|---|---|---|---|---|
| GitHub REST client | [go-github](https://github.com/google/go-github), 11.4k stars, pushed 2026-12-09 (source) | [octocrab](https://github.com/XAMPPRocky/octocrab), 1.5k stars (source) | [PyGithub](https://github.com/PyGithub/PyGithub), 7.8k stars, used by rebasebot today (source) | [octokit.js](https://github.com/octokit/octokit.js), maintained by GitHub (source) |
| GitHub App auth | [ghinstallation](https://github.com/bradleyfalzon/ghinstallation). Built and type-checked here (measured) | built into octocrab `builder().app()`. Built here (measured) | `GithubIntegration`, in production in rebasebot (source) | [@octokit/auth-app](https://github.com/octokit/auth-app.js). Built here (measured) |
| GitLab client | [client-go](https://gitlab.com/gitlab-org/api/client-go), owned by GitLab (source) | `gitlab` crate, third party (inferred) | [python-gitlab](https://github.com/python-gitlab/python-gitlab) (source) | [gitbeaker](https://github.com/jdalrymple/gitbeaker) (source) |
| CLI with nested help | [cobra](https://github.com/spf13/cobra), 45k stars, used by kubectl, oc and gh (source) | [clap](https://github.com/clap-rs/clap) (source) | [click](https://github.com/pallets/click), [typer](https://github.com/fastapi/typer) (source) | [commander](https://github.com/tj/commander.js), [oclif](https://github.com/oclif/oclif) (source) |
| JSON schema from types | [invopop/jsonschema](https://github.com/invopop/jsonschema), reflection based (source) | [schemars](https://github.com/GREsau/schemars) with serde derives (source) | [pydantic](https://github.com/pydantic/pydantic) (source) | [zod](https://github.com/colinhacks/zod) (source) |
| YAML | [sigs.k8s.io/yaml](https://github.com/kubernetes-sigs/yaml), used by Kubernetes (source) | [serde_yaml](https://github.com/dtolnay/serde-yaml) archived since 2024-03, forks less settled (source) | PyYAML (inferred) | [yaml](https://github.com/eemeli/yaml) (inferred) |
| Templates | `text/template`, standard library (source) | third-party engines such as minijinja or tera (inferred) | Jinja2 (inferred) | third-party engines (inferred) |
| Check runs with annotations | go-github `ChecksService.CreateCheckRun` (source) | octocrab `checks().create_check_run` with `CheckRunOutputAnnotation` (source) | PyGithub (inferred) | octokit.js (inferred) |
| Property-based testing | [rapid](https://github.com/flyingmutant/rapid) and native `go test -fuzz` (source) | [proptest](https://github.com/proptest-rs/proptest) (source) | [Hypothesis](https://github.com/HypothesisWorks/hypothesis), the most mature, with stateful testing (source) | [fast-check](https://github.com/dubzzz/fast-check) (source) |
| Code-level verification | Gobra, research grade (inferred) | [Kani](https://github.com/model-checking/kani) bounded model checking, no verdict on the step 4.2 check (measured, section 2b); [Verus](https://github.com/verus-lang/verus) (source) | [CrossHair](https://github.com/pschanely/CrossHair) symbolic checks of contracts (source) | none of note (inferred) |

The core invariants are pure functions over plan data and trees: carry order, drop evidence, the upstream-preservation check and the report verdict. Property-based testing covers them in all four languages. A model of the resolver loop's state machine in TLA+ or Quint does not depend on the implementation language. Rust is ahead only if unbounded proofs over the implementation itself are required. All three points are inferred. At bounded sizes, enumeration beat Kani: 5-line inputs in 17 s against no verdict at 3 lines (measured, section 2b).

## 4. Comparable tools

Languages from the GitHub API on 2026-12-10, in `prototype/lang/comparable-tools.txt`. Mergiraf's comes from the Codeberg API.

| Tool | Language | Label |
|---|---|---|
| jj, git-branchless, git-absorb, stgit 2.x, spr (spacedentist), Mergiraf, gitoxide | Rust | source |
| spr (ejoffe), av (aviator-co), git-town, gh CLI, Prow, openshift/ci-tools, go-git | Go | source. git-town's top language is Gherkin from its test suite, with 2.6 MB of Go source. |
| git-machete, ghstack, stack-pr, git-imerge, git-filter-repo, openshift-eng/art-tools, rebasebot | Python | source |
| Copybara | Java | source |

Tools that implement VCS internals, such as conflict algebra, in-memory rebase and syntax-aware merges, chose Rust. Tools that drive git and a forge API chose Go or Python. The new tool belongs to the second group. That classification is inferred.

## 5. People

| Evidence | Result | Label |
|---|---|---|
| Primary language of the 44 rebasebot destination repos in openshift/release | Go 38, Python 6 (`consumer-dest-languages.txt`) | measured |
| kubernetes-sigs active non-fork repos | Go 167 of 207, Python 6, TypeScript 3 | measured |
| openshift active non-fork repos | Go 290 of 488, Shell 47, Python 33, TypeScript 16 | measured |
| openshift-eng active non-fork repos, the tooling org | Go 21, Python 18. Python is mostly ART and data tooling. | measured |
| rebasebot commit authors | Top contributors are OpenShift cluster-infra and cloud-provider engineers. Their repos are the Go destination repos above. | source (`git shortlog`), inferred for the language link |
| Today's container | Installs Go 1.25.9 for `update_go_modules*.sh` hooks | source (`Containerfile` on `main`) |
| t3code fork | TypeScript, but it calls rebasebot as a CLI from a GitHub workflow through `pipx install`. Any single binary serves it. | source (`external-consumers.json`), inferred |
| AI agents writing code | Go measured 0.43 s incremental builds against at most 16 s for Rust. gofmt gives one layout. Fewer type-level constructs mean fewer agent compile loops. | measured for build times, inferred for the rest |

## Criteria table

| Criterion | Go | Rust | Python | TypeScript |
|---|---|---|---|---|
| In-process merge-tree with drivers, renames and zdiff3 | no, go-git (measured) | gix, 2,453 of 2,465 corpus picks match git after two non-default settings (measured) | no, pygit2 (measured) | no, isomorphic-git (measured) |
| Still needs the git binary | yes (measured) | yes, for push, patch-id and range-diff (source) | yes (measured) | yes (measured) |
| 50-carry replay, one git process per merge | git-bound, about 0.85 to 1.1 s (measured) | git-bound, about 0.8 s (measured) | git-bound, about 0.9 to 1.2 s (measured) | Bun git-bound; Node adds about 0.3 s (measured) |
| 35 to 40 carry replay, one `merge-tree --stdin` | 45 to 97 ms in any language (measured) | same; gix 0.4 to 4.0 s (measured) | same (inferred) | same (inferred) |
| Startup | 9 ms (measured) | 2.5 ms (measured) | 58 ms bare, 0.87 s with dependencies (measured) | Bun 20 ms, Node 256 ms (measured) |
| Static single binary with GitHub App auth | yes, 8.1 MB (measured) | not without a musl C toolchain or cross (measured) | no (measured) | Bun yes, 109 MB (measured) |
| GitHub, App auth, YAML and template libraries | mature (source, measured build) | adequate; serde_yaml archived (source, measured build) | mature, in production (source) | official from GitHub (source) |
| Property-based tests and verification | rapid, fuzzing (source) | proptest, Verus (source); Kani gave no verdict (measured) | Hypothesis, CrossHair (source) | fast-check (source) |
| Main users' and maintainers' language | yes, 38 of 44 consumers (measured) | no (measured) | the current tool's language (source) | t3code only (source) |
| Build loop for agents | 0.43 s incremental (measured) | at most 16 s incremental, 305 s clean (measured) | no build (measured) | Bun compile 4 s (measured) |
| Same language as Prow and ci-tools | yes (source) | no (source) | no (source) | no (source) |

## What would flip it

- **Hosts without a git that has `merge-tree --stdin` and `-X`.** Then merging must run in process, and Rust with gix is the only option, through its low-level API for the attribute source and with the rename differences in section 2b.
- **A requirement for unbounded machine-checked proofs over the implementation.** Then Rust with Verus is the option, because Go has nothing as mature. Bounded checks stay with enumeration either way.
- **A maintainer group that is the t3code team rather than OpenShift engineers.** Then TypeScript with Bun becomes viable. It is the only TS runtime here that shipped a single file and started quickly.

## Reproduce

```bash
cd prototype/lang                         # in the research workspace
bash fixture/build-fixtures.sh            # fixtures plus git ground truth
python/.venv/bin/python -I python/probe_pygit2.py fixture/lib-test-refs.json
rust/target/release/probe_gix fixture/lib-test
rust/target/release/probe_git2 fixture/lib-test
go/probe fixture/lib-test
node ts/probe_isogit.mjs <copy of fixture/lib-test>
python3 -I bench/bench.py 15
```

Rust builds used `RUSTUP_HOME=/tmp/rust-bench/rustup` and `CARGO_HOME=/tmp/rust-bench/cargo`. The section 2b spike is in `prototype/rust-spike/`, and its `REPORT.md` lists its commands.
