# Rebasebot consumers and needs

Survey date 2026-12-10. Evidence labels: **[M]** measured from a pinned file, API record or count; **[I]** inferred from that evidence.

Pinned inputs:

- openshift/release `0ac86602` (sparse clone, `repos/openshift-release`, scanned `ci-operator/{config,jobs,step-registry}`)
- oadp-rebasebot/oadp-rebase `8f40d3fc` (`repos/oadp-rebase`)
- RadekManak/t3code `1cbb9bf4`
- vexxhost/zuul-jobs `5f55fe2e`
- openshift-eng/rebasebot at `fc1edb4`, with all 112 issue and PR records (11 issues, 101 PRs)

Raw data, the per-job table (`release-jobs-table.md`), the per-item history classifications (`history-inventory.{json,csv}`, `history-clusters.json`) and the collection scripts (`collect-release.py`, `assemble-history.py`) are in the research workspace, which is not in this repository. File names in the Evidence columns refer to that data.

## 1. Who calls rebasebot

| Consumer | Runner | Targets | Evidence |
|---|---|---|---|
| openshift/release Prow periodics | ci-operator test step, image `ci/rebasebot:latest` (61) or `ci/rebasebot-podman:latest` (1) | 62 jobs, 44 dest repos, 3 orgs (openshift 60, opendatahub-io 1, openshift-kni 1) | `release-invocations.json` [M] |
| OADP (oadp-rebasebot/oadp-rebase) | GitHub Actions + `run-oadp-rebase.sh`, own image `quay.io/migtools/rebasebot:latest` built from rebasebot `main` (`tools/build-rebasebot/build.sh`), last pushed 2026-12-07 | 78 config files across oadp-1.3…oadp-dev, run in waves | `rebase-configs/*.env.sh` [M] |
| T3 Code fork | GitHub Actions cron `7,37 * * * *`, `pipx install` at a pinned ref | 1 (`main`) | `.github/workflows/fork-sync.yml` [M] |
| vexxhost Zuul | Zuul role `rebasebot` and job `rebasebot`, installs rebasebot at `fc1edb4` | Unknown. Code search found no public child jobs (`parent: rebasebot`) | `roles/rebasebot/tasks/main.yaml` [M] |

Matches that are not invocations [M]: medik8s/.github cve-scan reuses rebasebot-named app credentials and the OADP staging fork but does not run the tool. shiftstack/merge-bot is the deprecated predecessor and its README points to rebasebot. ship-help-bot, RadekManak/skills, rhuss/corgi-specs and migtools/oadp-rebase-ai-helpers only document the tool. kumpeapps/helper_scripts runs plain `git rebase`. In openshift/release, 13 other matching paths are rebasebot's own CI, the `#pixaa-rebasebot-alerts` channel used by four non-rebasebot infra jobs and one OLM postsubmit, and the OADP analysis step that reads `repos.yaml`.

Coverage limit [I]: GitHub code search sees only default branches of public repos and caps broad queries at 1,000 results (`github-code-search-1.json`). Private consumers are invisible.

### Release schedule and shape [M]

- All 62 are periodics with their own cron, mostly weekdays or Mon/Wed/Fri at 10:00 UTC (OpenStack repos).
- Source: 54 use `--source`, and 8 use `--source-repo` with `--source-ref-hook`.
- Branches: 55 rebase heads are `rebase*`, 6 are `ironic*` (metal3), and 1 is `merge*`.
- Rebase-head orgs: openshift (24), openshift-cloud-team (16), shiftstack (10), openshift-metal3 (6), others (6).

## 2. Flag usage

Counts are jobs or configs that pass the flag. For OADP, the wrapper's fixed flags apply to all 78 configs.

| Flag | Release (62) | OADP (78) | T3 (1) | vexxhost | Notes |
|---|---|---|---|---|---|
| `--dest`, `--rebase`, `--git-username`, `--git-email` | 62 | 78 | 1 | yes | required |
| `--source` | 54 | 78 | | yes | URL:ref or org/repo:ref |
| `--source-repo` + `--source-ref-hook` | 8 (builtin `latest-stable-release.sh`) | | 1 (local `newest-nightly.sh`) | | all 8 are CAPI and ASO repos |
| App auth (`--github-app-*`, `--github-cloner-*`) | 62 (37 split app/cloner, 25 same key) | 78 (split) | 1 (same key) | yes (same key) | |
| `--github-user-token` | 0 | 0 | 0 | 0 | no code-search hits outside rebasebot |
| `--tag-policy` | 33: strict 23, soft 2, none 8 explicit (37 effective none) | 0 (none) | 0 | default strict | |
| `--conflict-policy` | 1 (`warn`, cloud-provider-gcp); 61 effective `auto` | all, default `strict` (`run-oadp-rebase.sh:564`) | `strict` | 0 | |
| `--update-go-modules` | 31 | 0 | 0 | | OADP does this with hooks |
| `--bot-emails` | 10 | 0 | 0 | | hypershift, autoscaling, cloud and tracing teams |
| `--exclude-commits` | 1 (aws-node-termination-handler, 3 SHA prefixes) | 1 (kubevirt_velero_plugin, 2 SHAs) | 0 | | Both name specific commits. The survey cannot count manual invocations. |
| `--post-rebase-hook` | 14 | 72 | 0 | | |
| `--pre-rebase-hook` | 0 | 4 | 0 | | Velero on OADP 1.3 through 1.6 verifies the upstream tag before replay. |
| `--pre-push-rebase-branch-hook` | 1 (openperouter, merge mode) | 0 | 1 | | |
| `--pre-carry-commit-hook` | 0 | 0 | 0 | 0 | only a docs/skills hit |
| `--pre-create-pr-hook` | 0 | 0 | 0 | 0 | only a docs/skills hit |
| `--always-run-hooks` | 0 | 72 | 0 | | |
| `--sync-mode merge` | 2 (mcp-lifecycle-operator, openperouter) | 0 | 0 | | |
| `--dry-run` | 0 | yes (phase 1 of every pipeline run) | 0 | optional | |
| `--force-rebase` | 0 | 0 | on manual dispatch | | |
| `--ignore-manual-label` | 0 | 0 | 0 | 0 | 0 code-search hits |
| `--slack-webhook` | 30 | 0 | 0 | | |
| `--title-prefix` | 13 (`UPSTREAM-SYNC`) | 0 | 0 | | OpenStack, functions, csi-driver-nfs |
| `--working-dir` | 0 | optional | yes | yes | |
| ART cherry-pick (no flag; on in replay mode) | 60 implicit | 78 implicit | 1 implicit | implicit | matches `openshift-bot` PRs titled "consistent with ART" (`bot.py:780`) |

Alerting gap [M]: 32 of the 62 release jobs have neither a Prow Slack reporter nor `--slack-webhook`.

Hook sources in release [M]:

| Script | Type | Jobs |
|---|---|---|
| cluster-capi-operator `update-ocp-manifests-gen.sh` + `generate-ocp-manifests.sh` | remote Git | 9 (all CAPI providers plus 2 CAPO release branches) |
| `git:dest/main:hack/(openshift/)post-rebase-hook.sh` | dest Git | 3 (functions*) |
| `git:dest/main:hack/ocp-update-bundle-manifests.sh` + openshift-networking/rebasebot-helpers `go-deps.sh`, `git.sh` | dest + remote Git | 1 (kubernetes-nmstate) |
| inline `$vendor_hook` heredoc | local | 1 (aws-node-termination-handler) |
| openperouter `update_go_modules.sh` (pre-push) | remote Git | 1 |
| `_BUILTIN_/source-ref-hooks/latest-stable-release.sh` | builtin | 8 |

OADP hooks [M]: 72 configs run `normalize-dockerfiles-and-commit.sh`, 70 run `go-mod-tidy-and-commit.sh`, and 33 run `go-mod-reconcile-upstream.sh`. Further hooks pin go `replace` lines for velero and kopia, update submodules (restic, velero, kopia), run `make manifests` or `make bundle`, copy CRDs, fix malformed filenames, regenerate npm and pnpm lockfiles, and verify tag SHAs. All are loaded from `git:https://github.com/oadp-rebasebot/oadp-rebase/oadp-dev:rebasebot-hook-scripts`.

## 3. What consumers depend on

| Contract | Who depends | Evidence |
|---|---|---|
| Exit 0 = success or no-op; nonzero = failure | Prow (failure state), OADP, T3, Zuul | `cli.py:446-448` [M] |
| A manual-intervention outcome is distinguished only by log text `Manual intervention is needed` | T3 (`fork-sync.yml:154` sets hold vs fail); OADP (`conflict-triage.sh:65` matches `^ERROR - Manual intervention is needed`) | `bot.py:1291,1468,1499` [M] |
| Log line format `LEVEL - message` on stdout | OADP anchors on `^ERROR - ` and `^WARNING - ` | `bot.py:56` [M] |
| `WARNING - Upstream content may have been dropped from '<file>'` | OADP conflict triage extracts file names (`conflict-triage.sh:72`) | `bot.py:497` [M] |
| `Upstream content was lost`, `RepoException` | T3 `hold.sh:29` copies them into the hold PR | `bot.py:46,507` [M] |
| PR result lines `I created a new rebase PR`, `I updated existing rebase PR`, `PR <url> already contains` | OADP `run-rebase-pipeline.sh:66` extracts `pr_url` | **Already broken**: PR #97 (merged 2026-07-08, commit `9b6ee79`) changed them to ``Created a new rebase PR for `x`: <url\|view PR>``. OADP's image was rebuilt 2026-12-07, so only the `rebase/manual` branch of the regex still matches [M]. OADP's PR stamping and labeling then sees an empty `pr_url` and skips [I]. PR #74 had earlier fixed the `PR: None` variant of the same line. |
| PR title `[<prefix>: ]Merge <source url> (<sha>) into <branch>`; retitle only when the title contains exactly one `Merge` | 13 jobs use `UPSTREAM-SYNC` for Jira label automation (PR #81 [I]); T3 writes this format itself and parses the nightly tag from it (`fork-sync.yml:84`, `hold.sh:34`) | `bot.py:1024-1046,1536` [M] |
| `rebase/manual` label pauses updates | release maintainers (README, PR #29); OADP (log grep); T3 adds and removes it and adds its own `rebase/agent` | `bot.py:993,1333` [M] |
| Existing open PR from the rebase head is reused; PR author is the app | OADP refuses to label unless the author is `app/oadp-rebasebot-app` (`auto-rebase-v2.yaml:306`); OADP status tool assumes `rebase-bot-<branch>` (`checks.go:225`) | [M] |
| `org/repo:branch` and `https://host/org/repo:ref` argument syntax | all | [M] |
| Hook interface: script source syntax (`local`, `git:dest/<b>:`, `git:https://…/<b>:`, `_BUILTIN_/`), env `REBASEBOT_{SOURCE,DEST,REBASE,WORKING_DIR,GIT_USERNAME,GIT_EMAIL,SOURCE_REPO}`, cwd is the repo, hooks commit their own work with `UPSTREAM: <drop>/<carry>`, nonzero fails the run, the source-ref hook prints a ref on stdout | 14 release jobs, 72 OADP configs, T3 | `lifecycle_hooks.py:255-269` [M] |
| `UPSTREAM: <carry>/<drop>/<PR#>:` subject grammar | 25 strict/soft jobs, vexxhost default strict | [M] |
| Image toolchain: Go, podman or docker, jq, make | hooks in release and OADP | PRs #9, #14, #37, #55, #69, #73, #93 [M] |
| Slack webhook messages | 30 release jobs | [M] |

## 4. History: 112 records

Change types [M, from classifications]: 53 bug fixes, 30 features, 24 ops changes, 5 refactors. Outcomes: 82 PRs merged, 13 closed unmerged, 6 PRs open, 11 issues (4 open: #31, #90, #91, #107). Each record's classification is inferred from its body, diff summary and discussion [I].

### Clusters

| Need cluster | Items | Merged PRs | Since 2026-01-01 | Latest | Numbers |
|---|---|---|---|---|---|
| Build and dependency preparation (Go mods, generated files, hooks, image toolchain) | 26 | 20 | 5 | #109 (Oct 2026) | 5, 8, 9, 14, 17, 34, 37, 43, 46, 48, 54-60, 67, 69, 70, 73, 83, 92, 93, 108, 109 |
| Carry selection and replay | 24 | 17 | 6 | #110 (Nov 2026) | 2, 3, 7, 11, 13, 15, 21-23, 31, 32, 40, 42, 49, 64-66, 68, 84, 90, 91, 94, 95, 110 |
| Maintenance and onboarding | 19 | 15 | 5 | #111 (Nov 2026) | 10, 12, 19, 20, 24-26, 28, 29, 35, 47, 50, 63, 72, 86, 87, 96, 105, 111 |
| PR publication and controls | 11 | 8 | 3 | #107 (Oct 2026) | 16, 30, 38, 39, 44, 51-53, 81, 101, 107 |
| Auth and workspace | 8 | 4 | 5 | #88 (Apr 2026) | 27, 36, 71, 76, 79, 80, 82, 88 |
| Conflict safety and recovery | 7 | 4 | 5 | #100 (Aug 2026) | 4, 6, 77, 78, 85, 89, 100 |
| Source selection | 7 | 7 | 3 | #104 (Oct 2026) | 33, 61, 62, 75, 98, 99, 104 |
| Reporting and alerts | 5 | 3 | 2 | #112 (Nov 2026) | 1, 18, 74, 97, 112 |
| Ancestry-preserving merge | 3 | 2 | 3 | #106 (Oct 2026) | 102, 103, 106 |
| ART coordination | 2 | 2 | 0 | #45 (Oct 2023) | 41, 45 |

By recency, carry selection, conflict safety, auth/workspace and merge mode are the most active areas in 2026. Conflict safety has 5 of its 7 items in 2026 and merge mode all 3 [M].

### (a) Recurring bug classes

| Bug class | Fixes | Span | Note |
|---|---|---|---|
| Wrong carry set: missed, extra or misordered downstream commits | #2, #3, #13, #40, #42/#49, #64, #65→#66, #68, #84, #94; open: #95, #107; #110 adds a manual override for a missed case | 2021-11 → 2026-11 | The longest-lived class [M]. Sub-causes [I]: finding the prior sync point (#13, #40, #42, #49, #68), ordering (#66 topo order, #84 prior-PR carries first), drop rules (#64, #94), and history-only changes (#107). |
| Silent loss of upstream content in automatic conflict resolution | #4, #6, #77→#78 (#85 duplicate), #100 | 2021-12 → 2026-08 | `-Xtheirs` and false rename/delete dropped upstream files without failing [M] |
| Hook and preparation failures not propagating, or leaving bad state | #56→#57, #59, #43, #48, #83, #92 | 2023-07 → 2026-05 | A failed hook did not fail the run (#56); hook-only runs dropped carries (#92) [M] |
| Image toolchain lagging consumer needs | #9, #14, #37, #46, #55, #69, #73, #93 | 2022-04 → 2026-06 | 8 image bumps for Go versions, jq, podman and multi-arch [M] |
| Credentials and workspace reuse | #27, #36, #79/#80→#82, #76, #88 | 2023-01 → 2026-04 | The PyJWT pin (#76) caused #88 [M] |
| PR reconciliation against GitHub state | #30, #44, #51, #53, #74 | 2023-02 → 2025-12 | API lag, missing PR for an existing head, renamed repos, `PR: None` [M] |
| Source ref resolution | #62, #98→#99, #104 | 2025-04 → 2026-10 | Builtin latest-stable selector: pagination, then a regex bug it introduced; ambiguous tag refs [M] |
| Git log parsing by delimiter | #31 (open since 2023-02), #32 workaround | open 3+ years | [M] |

### (b) Requested features that are missing or were abandoned [M]

| # | Request | State |
|---|---|---|
| 31 | Robust git log parsing | issue open since 2023-02 |
| 89 | Pause on conflict or hook error, then continue | draft open |
| 90 | Flag UPSTREAM PR tag targeting a different branch than the source | issue open |
| 91 | Multiple PR numbers in one UPSTREAM tag | issue open |
| 101 | `--pr-labels` (Tide merge method) | closed unmerged |
| 109 | Full lifecycle hooks in merge mode | closed; narrowed to pre-push in #108 |
| 70 | Builtin hook that normalizes the go.mod `go` version | closed |
| 58 | Builtin CAPI manifest hook | closed; moved into cluster-capi-operator as a consumer-owned remote hook |
| 8 | `go mod tidy -compat` | closed |
| 95 | Recover downstream changes recorded only in merge commits | draft open |
| 107 | Push when exclusions change history but not the tree | issue open |
| 112 | Slack notification policies (mute no-ops) | PR open |
| 71, 105, 111 | PyGithub migration, CLI terminology rename, docs | open |

### (c) Workarounds consumers built

| Workaround | Where | What it fills [I] |
|---|---|---|
| Shell computes the upstream ref, then passes `--source` | 5 release jobs (cloud-provider-ibm ×2, karpenter-provider-aws, kubernetes-sigs/karpenter, kubernetes-autoscaler); T3 `newest-nightly.sh`; OADP `versions/*.env` tag files | No general "latest release or tag matching X" source selector beyond one builtin (8 jobs) |
| Post-rebase hooks that regenerate and commit derived files | 9 CAPI jobs (remote cluster-capi-operator scripts), 3 functions, nmstate, aws-node-termination-handler inline vendor heredoc, openperouter pre-push; OADP: 72 configs and 53 distinct scripts | `--update-go-modules` covers only Go modules; everything else (manifests, bundles, CRDs, lockfiles, submodules, Dockerfiles, go `replace` pins) is a hook |
| `--always-run-hooks` on 72 of 78 OADP configs | OADP | Preparation must run even when upstream has not moved (#67, #92) |
| Diff filtering inside a hook (ignore `createdAt`-only CSV churn) | openshift-networking `git.sh` | No "no-op if only noise changed" rule |
| Parse rebasebot logs for the outcome and PR URL | OADP `run-rebase-pipeline.sh`, `conflict-triage.sh`; T3 `fork-sync.yml`, `hold.sh` | No structured result or distinct exit code for "needs a human" |
| Dry-run strict first, then triage expected conflicts, then the real run | OADP pipeline | No per-file conflict policy or expected-conflict list |
| Hold PR with diagnostics, plus a repair agent behind `rebase/agent` | T3 `hold.sh` | No handoff artifact when the run stops (#89, #103 publishes manual instructions only in merge mode) |
| Cross-reference guard as a pre-push hook | T3 `xref-guard.sh` | No publication policy check |
| Custom image builds (multi-arch, podman) | OADP `tools/build-rebasebot`; release `rebasebot-podman` | Toolchain baked into the tool image (#69, #93) |
| Tolerate a missing upstream branch | vexxhost `rebasebot_fail_on_missing_source` | Upstream EOL branch deletion fails the run |
| No alerting on 32 release jobs | release | Failures go unnoticed unless someone watches Prow |

### (d) Primary need

Keep each downstream fork branch current with a chosen upstream ref, unattended and on a schedule. Each run replays exactly the downstream carries, regenerates derived files, and publishes one reviewable, reused PR, and it stops and hands off to a human instead of losing content. Evidence: 141+ scheduled targets (62 + 78 + 1) [M], the two largest history clusters (preparation 26, carry selection 24) [M], the 2026 conflict-safety work (#77, #78, #100) [M], and both external automation layers keying on the "manual intervention" outcome [M].

## 5. Conclusions

### Top five needs a redesign must serve

1. **Exact carry set.** Identify, order and drop downstream commits correctly across release-branch switches, prior sync PRs, bot squashing and exclusions. This is the longest-running bug class (#2 … #110, open #95, #107) [M]; 25 jobs use tag policies, 10 use bot emails [M].
2. **First-class post-sync preparation.** Regenerate Go modules, vendor, manifests, bundles, lockfiles and submodules in a known toolchain, including when upstream has not moved. Evidence: 26 history items; 31 `--update-go-modules` jobs; 14 release and 72 OADP hook users; 8 image bumps [M].
3. **No silent content loss, and a clean human handoff.** Strict by default, a distinct "needs human" outcome, and an artifact a human or agent can resume from. Evidence: #4, #6, #77, #78, #100; open #89; OADP and T3 both run strict and build holds [M].
4. **Flexible upstream ref selection.** Branch, tag, SHA, latest stable or latest matching pattern, and missing-branch tolerance. Evidence: #33, #61, #75, #98, #99, #104; 8 builtin + 5 shell + T3 + OADP + vexxhost [M].
5. **Idempotent PR publication with a machine-readable outcome.** Reuse the PR, keep title and prefix, honor `rebase/manual`, and emit structured status for wrappers and Slack. Evidence: #30, #44, #53, #74, #97, #107, #112; OADP and T3 log parsing; the #97 contract break [M].

Runner-up: an ancestry-preserving merge mode. It is new, with 2 jobs and 3 PRs, all in 2026 [M].

### Flags droppable with zero consumer impact

Measured as zero uses across the 62 release jobs, 78 OADP configs, T3 and vexxhost, and zero public code-search hits outside rebasebot and docs:

- `--pre-carry-commit-hook`
- `--pre-create-pr-hook`
- `--ignore-manual-label`. Its intended use is ad hoc maintainer runs (PR #39), so local use cannot be ruled out [I].
- `--github-user-token`. Likely used for local development runs [I].

Preserve the behavior of `--always-run-hooks` (OADP 72), `--pre-rebase-hook` (OADP 4), `--dry-run` (OADP, vexxhost), `--force-rebase` (T3) and workspace reuse (OADP, T3, vexxhost). Low-use flags include `--exclude-commits` (two configured uses), `--conflict-policy warn` (one) and `--source-ref-hook` (nine).

The Velero scripts `verify-tag-sha_oadp-*.sh` compare the commit behind the release tag with `EXPECTED_SHA` and abort on mismatch [M]. The [job preflight](../cli-design.md#preflight-for-pinned-releases) preserves that ordering. A post-replay check would run too late. For exclusions, the recorded use in #107 and both configured jobs identify particular commits. [One-run exclusions and manual drops](../cli-design.md#dropping-a-carry) cover that need without a standing subject match [I].

### Consumer contracts to keep or migrate

1. CLI arguments `--source`/`--source-repo`+`--source-ref-hook`, `--dest`, `--rebase` in `org/repo:branch` and `URL:ref` syntax, and four-flag app auth that allows the same key for app and cloner (62 jobs, OADP, T3, vexxhost).
2. Exit status 0 for success or no-op and nonzero for failure. Migrate the "manual intervention" outcome from log text to a distinct exit code or a result file (T3 `fork-sync.yml:154`, OADP `conflict-triage.sh:65`).
3. Grepped log strings until a structured result exists: `ERROR - Manual intervention is needed`, `WARNING - Upstream content may have been dropped from '<file>'`, `Upstream content was lost`, `RepoException`, and the PR-result line. The PR-result line already broke for OADP with #97.
4. PR title format `[<prefix>: ]Merge <source url> (<sha>) into <branch>` and the retitle rule. Thirteen jobs rely on the `UPSTREAM-SYNC` prefix for Jira automation, and T3 parses the title.
5. The `rebase/manual` label pauses updates (release, OADP, T3), and consumer labels such as `rebase/agent` must survive.
6. One reused PR per rebase head branch, opened by the app identity. OADP checks the author, and branch names stay consumer-chosen.
7. The hook contract: source syntax, `REBASEBOT_*` env vars, cwd, commit-your-own-changes with `UPSTREAM: <drop>/<carry>` tags, nonzero fails the run, and source-ref hook stdout. 53 OADP scripts and 6 shared remote scripts depend on it.
8. The `UPSTREAM:` commit-subject grammar and the strict, soft and none policies.
9. Image contents (Go toolchain, podman/docker, jq, make) for `ci/rebasebot`, `ci/rebasebot-podman` and OADP's build.
10. Implicit ART PR cherry-pick in replay mode (applies to 60 release jobs; whether each repo still gets ART PRs was not measured).
11. Slack webhook messages for 30 jobs.
