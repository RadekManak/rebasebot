# Downstream sync: prior art and what it teaches

Research behind [design.md](design.md). The survey dates from 2026-12-10. The engine and workflow experiments include local checks through 2026-12-12. The research workspace holds the scripts and data outside this repository.

## Research notes

- [research/git-builtins-and-jj.md](research/git-builtins-and-jj.md): git merge drivers, rerere, `merge-tree`, `replay`, ort options, range-diff, git-imerge and Jujutsu. Experiments ran on git 2.56.1.
- [research/structured-and-ai-merge.md](research/structured-and-ai-merge.md) covers structured merge, Mergiraf, AI resolution, semantic conflicts and change impact analysis.
- [research/patch-stacks-and-generated-files.md](research/patch-stacks-and-generated-files.md): patch-stack tools, product forks, OpenShift conventions and generated files.
- [research/consumers-and-needs.md](research/consumers-and-needs.md): who runs rebasebot, flag usage and the needs in its history.
- [research/language-choice.md](research/language-choice.md): the implementation language, including gitoxide against git and the Kani attempt.
- [research/corpus-replay.md](research/corpus-replay.md) covers matched and unmatched commits, historical conflicts, resolver evaluation and [advisory checks on clean picks](research/corpus-replay.md#checking-clean-picks-in-t3code).
- [research/engine-measurements.md](research/engine-measurements.md) covers commit-writing and clone timings, the engine prototype and counterexamples for verification and publication.
- [research/cli-audit.md](research/cli-audit.md) compares the Python CLI with the agent checklist and records a manual drop in the local prototype.

## Evidence labels

- **[measured]**: run in this work on real repos. **[measured, local]** marks a local run whose output is stored nowhere else.
- **[tested]**: a toy experiment on git 2.56.1.
- **[source]**: a primary source said it.
- **[second-model review]**: a judgment by a second model, spot-checked by hand.
- **[inferred]**: reasoning from the evidence.

A label that names a script or data path, such as `prototype/seam` or `results/*.jsonl`, points into the research workspace.

## What the field already knows

1. **Most carries replay cleanly.** The hard part is knowing whether a replay is right. Among textually clean merges, 2 to 15% fail the build and up to 35% fail tests [source: Kasi & Sarma 2013; Seibt 2021].
2. **More structure means fewer conflicts and more silent errors.** Every study that measured both found this. Once a wrong merge costs about twice an unresolved one, aggressive tools lose [source: Schesch 2024].
3. **Cheap, targeted resolvers capture most of the benefit at git's error rate.** Examples are import unions, version bumps, lockfile regeneration and per-path drivers [source: Schesch 2024, plume-lib/merging].
4. **Generated files are regenerated, never merged.** This is OpenShift's own written rule [source: REBASE.openshift.md]. Go has no conflict-aware command, so the tool regenerates `go.sum` and `vendor/`.
5. **Long-lived forks keep carry metadata and an upstream-first policy.** The metadata records why a carry exists and the upstream ID of a backport, which makes "drop it, upstream has it" an ancestry check [source: Android Common Kernel, openSUSE kernel-source, Debian DEP-3, Electron].
6. **AI resolution matches the human about half the time.** The best published exact match is 55 to 63% [source: Merge-Bench 2026]. Products that ship it run builds or tests, or require human review [source].
