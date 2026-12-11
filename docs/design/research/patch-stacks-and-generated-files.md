# Patch stacks, long-lived forks, and generated files: prior art

Scope: how downstream forks keep carry patches on top of a moving upstream, and how they handle generated files. Each entry gives what it is, its status, a primary source, and what it means for a downstream-sync tool (**adopt** / **avoid**). Sources were fetched 2026-12-09 unless marked "unverified".

## 1. Patch-stack tools

| Tool | What / status | Source | Lesson for a sync tool |
|---|---|---|---|
| quilt | A patch series kept as files plus a `series` file, applied in order. Still maintained: 0.69 released 2025-04. | https://savannah.nongnu.org/projects/quilt, https://download.savannah.nongnu.org/releases/quilt/ | **Adopt** the idea of an explicit ordered series as the unit of review. **Avoid** patch files as storage when git commits can hold the same data. |
| StGit | Manages git commits as a push/pop stack. v2.0 (2022-11) was a full rewrite in Rust. Active: v2.7.0 released 2026-10. | https://github.com/stacked-git/stgit, https://stacked-git.github.io/ | **Adopt** "the stack is just commits on a branch", so normal git tools still work. |
| TopGit | One topic branch per patch, with dependencies between them, recorded in `.topdeps`/`.topmsg`. Low activity: 0.19.14 released 2025-02. | https://github.com/mackyle/topgit | **Avoid** a patch dependency DAG. It is powerful but heavy, and nobody in the target fleet works this way. |
| Guilt | A quilt-style layer over git. Small but alive (pushed 2026-11). | https://github.com/git-guilt/guilt | Nothing new beyond quilt and StGit. |
| Debian `gbp pq` + DEP-3 | `gbp pq import` turns `debian/patches/*` into commits on `patch-queue/<branch>`. You rebase there, then `gbp pq export` writes the patches back. DEP-3 headers: `Description`, `Origin`, `Bug`, `Forwarded` (`no`/`not-needed`/URL), `Applied-Upstream`, `Last-Update`. | https://honk.sigxcpu.org/projects/git-buildpackage/manual-html/gbp.patches.html, https://dep-team.pages.debian.net/deps/dep3/ | **Adopt** DEP-3-style metadata on each carry: has it been forwarded, where, and when was it applied upstream. `Forwarded: not-needed` is the "permanent carry" signal. |
| Fedora/CentOS source-git (Packit) | A git repo of upstream plus downstream commits, converted to and from dist-git spec + patches. The source-git docs are still published. The `packit/dist-git-to-source-git` converter repo is **archived**. Broader status of the CentOS Stream source-git effort: unverified. | https://packit.dev/source-git/work-with-source-git, https://github.com/packit/dist-git-to-source-git | **Avoid** maintaining a two-way conversion between "patches as files" and "patches as commits". The archived converter suggests the round-trip cost is high. |
| openSUSE kernel-source | A quilt series in `series.conf` with mandatory headers: `Patch-mainline: <ver>` / `Queued in subsystem maintainer repository` / `Submitted, <date - dest>` / `Not yet, <reason>` / `Never, <reason>`, plus `Git-commit:`, `Git-repo:` and `References:` (bsc#/jsc#). The "sorted" section must follow upstream commit order; `scripts/git_sort/series_insert` enforces this. | https://github.com/openSUSE/kernel-source (README.md) | **Adopt** a machine-checkable upstream-status field with a fixed vocabulary, and an upstream commit id on backports. These let a tool decide automatically whether to drop or keep a carry. |
| Android Common Kernel (ACK) | Every patch not merged from upstream needs a subject prefix: `UPSTREAM:` (clean cherry-pick plus `(cherry picked from commit <sha>)`), `BACKPORT:` (modified pick, with notes on the changes), `FROMGIT:` (in a maintainer tree; cite `<sha> <repo> <branch>`, and the branch must not be rebased, e.g. never linux-next), `FROMLIST:` (posted to a list; cite the lore link), `ANDROID:` (Android-only; needs `Bug:`, plus `Fixes:` for bug fixes). | https://android.googlesource.com/kernel/common/+/refs/heads/android-mainline/README.md, https://source.android.com/docs/core/architecture/kernel/android-common | **Adopt** the split between "already upstream" (`UPSTREAM`/`BACKPORT`/`FROMGIT`, which can be auto-dropped once the source contains the sha), "pending" (`FROMLIST`) and "permanent" (`ANDROID`). The required upstream sha makes auto-drop deterministic instead of heuristic. |
| Ubuntu kernel SAUCE | Patch categories are cherry-pick / backport / `UBUNTU: SAUCE:` (not upstream and possibly never will be). The team says it avoids SAUCE "as much as possible". | https://ubuntu.com/kernel/docs/reference/patch-acceptance-criteria/ | Same three-way split as ACK and OpenShift. Permanent carries are discouraged by policy, not only by tooling. |

## 2. Large product forks

| Fork | What / status | Source | Lesson |
|---|---|---|---|
| Electron `patches/` | Per-dependency patch directories, mapped to target repos in `patches/config.json`. `script/git-export-patches` turns commits into patch files; `script/git-import-patches [-3]` applies them with `git am`, optionally with a 3-way merge. Each patch's commit message **must** state one of three reasons: (1) temporary, with an upstream link or a way to check whether it is still needed; (2) Electron-specific build glue, with a reason why subclassing or copying won't work; (3) behaviour that is fundamentally incompatible with upstream. A "Minimizing patch shear" section prefers hooks, subclasses and new files over edits to upstream files. It warns that forked copies "silently drift", while patches "fail loudly". | https://github.com/electron/electron/blob/main/docs/development/patches.md | **Adopt** a mandatory rationale class per carry, with an "how to check whether this is still needed" field for temporary carries. **Adopt** 3-way apply as the default retry. |
| Brave `chromium_src` | An ordered preference list, best first: change only `brave-core`; then `chromium_src` overrides (an `#include`/compile of an upstream file picks up the `src/brave/chromium_src/<same path>` file if it exists), subclassing, and `#define` hooks injected into upstream headers; in-place `patches/` last. The stated goal is fast Chromium rebases. | https://github.com/brave/brave-core/blob/master/docs/patching_and_chromium_src.md | A sync tool cannot do this for users. It can **report** the carry surface (files touched in upstream-owned paths and lines changed) so teams can see shear risk and shrink it. |
| Copybara (Google) | A one-way or two-way repo transformer (moves, regex replaces, metadata) run from Starlark config. It requires one authoritative "source of truth" repo. Very active (release v20261207). | https://github.com/google/copybara | **Avoid** for this problem: it mirrors trees, it does not keep a carry stack. **Adopt** the "one source of truth" rule: the downstream branch is the truth, and the rebase branch is derived from it. |
| Vivaldi / Edge / Cloudflare | Vivaldi blog posts describe rebasing on each Chromium release. No public tooling docs found. | https://vivaldi.com/blog/lets-go-under-the-browser-hood-with-vivaldis-yngve/ (content unverified) | Nothing actionable. |
| Linux kernel rebasing vs merging | The official maintainer doc says history exposed to others should usually not be rewritten, back-merges of mainline should be avoided, and a reparented series "should be treated like new code and retested from the beginning". LWN 2009 summarises Linus's position. | https://docs.kernel.org/maintainer/rebasing-and-merging.html, https://lwn.net/Articles/328436/ | Supports the current model: rebase on a **separate** branch, then open a PR, and never force-push the published downstream branch. Every rebase result needs full CI. |

## 3. OpenShift conventions (openshift/kubernetes)

Source: https://github.com/openshift/kubernetes/blob/master/REBASE.openshift.md, and the script https://github.com/openshift/kubernetes/blob/master/openshift-hack/rebase.sh.

- **Commit prefixes:**
  - `UPSTREAM: <carry>:` is a persistent carry; pick it again on the next rebase.
  - `UPSTREAM: <drop>:` is branch-specific; do not pick it again. The doc names "update of generated files or dependencies" as typical drop content.
  - `UPSTREAM: 12345:` is a backport of upstream PR #12345; pick it again only if the new upstream base does not contain that PR.
- **Explicit rules:**
  - Generated changes from kube must be `<drop>` commits.
  - "Generated changes should never be mixed with non-generated changes. If a carry is ever seen to contain generated changes, those changes should be dropped."
  - Changes to OpenShift-only files (`openshift-hack/`, READMEs) are squashed into one `UPSTREAM: <carry>: Add OpenShift specific files`.
  - `UPSTREAM: <carry>: (squash)` marks commits to squash before merge.
- **Process:**
  - Build a TSV or spreadsheet from `git log $(merge-base)..openshift/master --ancestry-path --no-merges`, filtered to `UPSTREAM:` subjects, with an Action per commit (`p` pick, `s` squash, `d` drop with a reason).
  - Rate each pick's difficulty: 0 clean, 1 format fixups, 2 code fixups, 3 logic changes.
  - Cherry-pick the `p`/`s` set, `go mod tidy && go mod vendor`, `make update`, `make verify`, `make test`.
  - Push the upstream tag so version stamping works.
  - Use `git merge -s ours openshift/master` so the result merges into the existing branch without a force-push.
- **`rebase.sh` (experimental):** follows the happy path with no automatic conflict resolution. On a conflict it asks the human to resolve it in another shell. It opens the PR at the end.
- **Lesson:**
  - **Adopt** the three-way prefix semantics as first-class data.
  - **Adopt** "generated files are never carried; regenerate them after picks" as the default policy.
  - **Keep** the `-s ours`-style merge that avoids force-pushing the dest branch. rebasebot already does this: `_prepare_rebase_branch` in `rebasebot/bot.py` builds a `commit-tree` with dest and source as parents.
  - **Adopt** per-pick difficulty and action as structured output for the PR body, replacing the spreadsheet.

## 4. Generated files: regenerate, don't merge

| Ecosystem | Mechanism | Source | Lesson |
|---|---|---|---|
| Yarn Berry | Before installing, `yarn install` checks `yarn.lock` for `<<<<<<<`. It finds both sides with `git rev-parse MERGE_HEAD HEAD`, falling back to `REBASE_HEAD` and then `CHERRY_PICK_HEAD`, parses each side's lockfile, and merges them ("Automatically fixed merge conflicts"). It refuses under `--immutable`. | https://github.com/yarnpkg/berry/blob/master/packages/plugin-essentials/sources/commands/install.ts | Works **in the middle of a rebase or cherry-pick**. A tool can run `yarn install` while stopped on the conflicting commit, then continue. |
| npm | Since npm 5.7.0: fix `package.json` conflicts by hand, then `npm install [--package-lock-only]` writes a merged lock. Arborist reads conflicted JSON through `parse-conflict-json`. | https://docs.npmjs.com/cli/v6/configuring-npm/package-locks/ (the "Resolving lockfile conflicts" section; current v11 docs no longer show it), https://github.com/npm/cli/blob/latest/workspaces/arborist/lib/shrinkwrap.js | `package.json` must be resolved first. Only the lockfile can be self-healed. |
| pnpm | "pnpm can automatically resolve merge conflicts in `pnpm-lock.yaml`… run `pnpm install`". It merges if both sides are valid lockfiles; otherwise it fails with a parse error. The `git-branch-lockfile` option avoids conflicts altogether. | https://pnpm.io/git | Same pattern. The failure mode is an explicit error, which suits automation. |
| Bun | `bun.lock` (text, Bun v1.1.39+) replaced binary `bun.lockb`, partly because binary lockfiles made merge conflicts hard. No documented automatic conflict resolution was found (unverified). | https://bun.com/blog/bun-lock-text-lockfile, https://github.com/oven-sh/bun/blob/main/docs/pm/lockfile.mdx | Treat it as "take one side, run `bun install`". |
| Go modules | `go mod tidy` recomputes `go.mod` requirements and `go.sum` from imports. `go mod vendor` / `go work vendor` "reset" `vendor/` from the module graph. Neither tool understands conflict markers. Taking either side and running tidy + vendor is common practice; there is no official doc for it (unverified). | https://go.dev/ref/mod, https://pkg.go.dev/cmd/go | `vendor/` and `go.sum` should never be hand-merged. Resolve `go.mod` (the semantic file), then regenerate the rest. |
| Go generated-file marker | Generated files should carry the line `^// Code generated .* DO NOT EDIT\.$` before the first non-comment text. | https://pkg.go.dev/cmd/go (`go generate` section) | A **machine-readable "regenerate me" marker** that already exists across the Go ecosystem, including kube codegen and protoc-gen-go output. A tool can detect it per file. |
| Kubernetes `hack/` | `hack/update-*.sh` writes generated artefacts; `hack/verify-*.sh` fails if they are stale. `make update` / `make verify` wrap them. The OpenShift rebase doc requires `make update`, then `make verify`. | https://github.com/kubernetes/kubernetes/tree/master/hack | The project already defines the regeneration command, so the tool only needs a per-repo "regen command". |
| gitattributes | `merge=<driver>` with a custom `[merge "x"] driver = cmd %O %A %B %L %P`. Built-in drivers: `text`, `binary` (keep ours and flag a conflict), `union`. `linguist-generated` only hides diffs on GitHub; it does not affect merges. | https://git-scm.com/docs/gitattributes, https://github.com/github-linguist/linguist/blob/main/docs/overrides.md | Two ways to mark "regenerate on conflict": (a) the repo's `.gitattributes` with `linguist-generated` or a custom `merge=` attribute that the tool reads; (b) tool config globs. There is **no standard** "regenerate me" attribute, so the tool must define its own. Reusing `linguist-generated=true` and the Go header gives zero-config detection for most repos. |
| protobuf / buf | `buf generate` from `buf.gen.yaml`, output usually committed and carrying the Go "Code generated" header. | https://buf.build/docs/generate/overview/ | Same pattern: a regen command plus a header-based marker. |

**Pattern summary:** take either side for generated paths (prefer the upstream side), finish the rebase step, run the project's regen command, then commit the regenerated output as one separate, regenerable commit at the end (OpenShift's `<drop>`). Never let generated hunks live inside a semantic carry.

## 5. Other conventions and research

- **Upstream first.** ACK, Ubuntu (SAUCE avoided) and Electron ("aim to upstream") all require a reason for any non-upstream carry. Lesson: **adopt** a required rationale class per carry, and surface carries without one in the PR.
- **Detecting carries that upstream already merged:**
  - `git cherry` / `git patch-id` compare diffs, ignoring whitespace and line numbers, and catch exact upstreamed copies. https://git-scm.com/docs/git-cherry, https://git-scm.com/docs/git-patch-id
  - `git rebase` already skips clean cherry-picks of upstream commits unless `--reapply-cherry-picks` is given. `--empty=drop|keep|stop` controls commits that become empty because upstream holds a superset. https://git-scm.com/docs/git-rebase
  - `git range-diff` compares the old and new stack, which helps review the rebased PR. https://git-scm.com/docs/git-range-diff
  - Check the ancestry of an explicitly tagged upstream PR when the tag defines the retirement policy. For other carries, use patch IDs to locate candidates and check the actual replay parent. A historical match can [survive an upstream revert](engine-measurements.md#intent-check-granularity).
- **Research:**
  - Zhou, Vasilescu, Kästner, "How has forking changed in the last 20 years? A study of hard forks on GitHub", ICSE 2020, doi:10.1145/3377811.3380412. Hard forks are now often a deliberate long-lived divergence. Not tool-relevant beyond motivation.
  - "PaReco: patched clones and missed patches among the divergent variants of a software family", ESEC/FSE 2022, doi:10.1145/3540250.3549112, tool https://github.com/unlv-evol/PaReco (last push 2024-11). It uses clone detection to find upstream patches a fork missed and duplicated effort between them.
  - MOVis (arXiv 2604.01494, 2026-04) visualises missed patches across variants.
  - A patch match does not establish semantic equivalence. PaReco's authors were not checked (unverified).
- **Published fork-maintenance cost metrics:** no hard numbers found in primary sources within this time box (unverified). OpenShift's 0–3 pick difficulty scale is the closest practical metric, and a tool can record it automatically: clean / needed 3-way / needed regen / needed human.

## Design takeaways for rebasebot

1. Use existing commit tags for recurring policy. Record [individual exclusions](../cli-design.md#dropping-a-carry) against original carries in a sync. Show each omission and the evidence behind it.
2. Generated file markers and path rules identify candidates. Only defer changes covered by the repo's `regenerate` outputs. Commit the regenerated files separately and [verify the final tree](../design.md#32-pipeline), including any edits to semantic files.
3. Lockfiles: npm, pnpm and Yarn can self-merge if `install` runs while stopped on the conflicting commit (Yarn reads `REBASE_HEAD`/`CHERRY_PICK_HEAD`). Resolve the manifest first.
4. Never force-push the dest branch. Keep building the rebase on a side branch, joined to dest by the existing `commit-tree` merge, so the PR merges cleanly.
5. Report: per-carry outcome (clean / 3-way / regen / dropped-as-upstreamed / empty / conflict), `git range-diff` old→new, and carries without a rationale class.
