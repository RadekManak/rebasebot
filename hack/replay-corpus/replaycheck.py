#!/usr/bin/env python3
"""Replay pinned historical syncs through the rebasebot CLI and check every pick against raw Git.

Usage: see README.md next to this file, or run with --help.
"""
import argparse
import collections
import contextlib
import fcntl
import functools
import hashlib
import io
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
CASES = os.path.join(HERE, "cases.json")
JUDGED = os.path.join(HERE, "judged.tsv")

OID = re.compile(r"^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
OUTCOMES = {"ready", "up-to-date", "needs-resolver", "verification-failed", "error"}
CARRY_OUTCOMES = {"Clean", "Pending", "Dropped", "Empty", "Rule", "Proposed"}
CHECK_RESULTS = {"pass", "note", "flag", "fail"}
EXIT_CODES = {"ready": 0, "up-to-date": 0, "needs-resolver": 2, "verification-failed": 3, "error": 1}
MARKER = re.compile(rb"^(<<<<<<<|>>>>>>>)( |$)", re.M)

# How each CLI mode is driven: the argv, which commit HEAD points at, and what the report describes.
MODES = {
    "sync": {"argv": lambda f: ["sync", "--onto", f["onto"], "--no-publish", "--exit-code", "--json", "--full"],
             "head": "dest", "kind": "replay"},
    "replay": {"argv": lambda f: ["replay", "--sync", f["sync"], "--json", "--full"], "head": "landing", "kind": "replay"},
    "audit": {"argv": lambda f: ["audit", "--sync", f["sync"], "--json", "--full"], "head": "landing", "kind": "audit"},
}

BASE_ENV = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
BASE_ENV.update(LC_ALL="C", GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0")


class GitError(RuntimeError):
    pass


class Git:
    """Plumbing access to one repository. Callers pass full object IDs."""

    def __init__(self, gitdir, env):
        self.gitdir, self.env, self._batch = gitdir, env, None

    def run(self, *args, codes=(0,), input=None):
        r = subprocess.run(["git", "--git-dir", self.gitdir, *args], input=input, capture_output=True, env=self.env)
        if r.returncode not in codes:
            raise GitError(f"git {' '.join(args)}: {r.stderr.decode(errors='replace').strip()}")
        return r

    def out(self, *args):
        return self.run(*args).stdout.decode().strip()

    def lines(self, *args):
        return [l for l in self.out(*args).splitlines() if l]

    def rev(self, spec):
        return self.out("rev-parse", "--verify", "--end-of-options", spec)

    def tree(self, rev):
        return self.rev(f"{rev}^{{tree}}")

    def parents(self, rev):
        return self.out("show", "-s", "--format=%P", rev).split()

    def is_ancestor(self, a, b):
        return self.run("merge-base", "--is-ancestor", a, b, codes=(0, 1)).returncode == 0

    def kind(self, oid):
        r = self.run("cat-file", "-t", oid, codes=(0, 128))
        return r.stdout.decode().strip() if r.returncode == 0 else None

    def blob(self, tree, path):
        """Contents of tree:path, or None when the path is absent or not a blob."""
        if self._batch is None:
            self._batch = subprocess.Popen(["git", "--git-dir", self.gitdir, "cat-file", "--batch"],
                                           stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=self.env)
        self._batch.stdin.write(f"{tree}:{path}\n".encode())
        self._batch.stdin.flush()
        head = self._batch.stdout.readline().split()
        if len(head) != 3:
            return None
        data = self._batch.stdout.read(int(head[2]))
        self._batch.stdout.read(1)
        return data if head[1] == b"blob" else None

    def close(self):
        if self._batch:
            self._batch.stdin.close()
            self._batch.wait()
            self._batch = None

    def changed(self, a, b):
        """Paths that differ between two tree-ishes, renames split into both sides."""
        raw = self.run("diff-tree", "-r", "-z", "--no-renames", "--name-only", a, b).stdout
        return {p.decode(errors="surrogateescape") for p in raw.split(b"\0") if p}

    def renames(self, a, b):
        # A vendor update adds and deletes thousands of files. At its default limit Git then compares no contents.
        raw = self.run("diff-tree", "-r", "-z", "-M", "-l7000", "--name-status", a, b).stdout.split(b"\0")
        out, i = {}, 0
        while i < len(raw) and raw[i]:
            st = raw[i].decode()
            if st.startswith(("R", "C")):
                out[raw[i + 1].decode(errors="surrogateescape")] = raw[i + 2].decode(errors="surrogateescape")
                i += 3
            else:
                i += 2
        return out

    def merge_tree(self, base, ours, theirs, attr_source):
        """Git's own replay of base→theirs onto ours. Returns (clean, tree, conflicted paths)."""
        r = subprocess.run(["git", "--git-dir", self.gitdir, f"--attr-source={attr_source}", "merge-tree",
                            "--write-tree", "-z", "--name-only", "--no-messages", f"--merge-base={base}", ours, theirs],
                           capture_output=True, env=self.env)
        if r.returncode not in (0, 1):
            raise GitError(f"merge-tree {base} {ours} {theirs}: {r.stderr.decode(errors='replace').strip()}")
        parts = r.stdout.split(b"\0")
        paths = {p.decode(errors="surrogateescape") for p in parts[1:] if p}
        return r.returncode == 0, parts[0].decode(), paths


# Runner safety. Everything the runner writes lives under a work root it claimed, and it removes or resets
# only repositories that carry its ownership token. Names from cases and the command line are plain names.
WORK_MARK = ".replaycheck-work"
OWNER = "replaycheck-owner"
NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")


class Unsafe(RuntimeError):
    """A layout the runner will not touch. Ends the run instead of failing one case."""


def safe_name(kind, name):
    if not isinstance(name, str) or not NAME.match(name) or ".." in name or name.endswith(".lock"):
        raise Unsafe(f"refusing {kind} name {name!r}: use letters, digits, '.', '_' and '-'")
    return name


def write_file(path, data):
    """Create or replace a regular file without following a symlink at path."""
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o644)
    with os.fdopen(fd, "wb") as fh:
        fh.write(data if isinstance(data, bytes) else data.encode())


def inside(root, path):
    return os.path.commonpath([root, path]) == root


def scratch_repo(path, objects_dirs, bare=True, token=None):
    """New repository that reads the given object stores through alternates and writes only to itself.

    It never replaces anything: path must not exist. With a token the repository records it, which is
    the proof Corpus asks for before it resets or removes the repository later.
    """
    if os.path.lexists(path):
        raise Unsafe(f"refusing to create a repository over existing {path}")
    os.makedirs(os.path.dirname(path), exist_ok=True)
    subprocess.run(["git", "init", "-q", *(["--bare"] if bare else []), "-b", "main", path], check=True, env=BASE_ENV)
    gitdir = path if bare else os.path.join(path, ".git")
    write_file(os.path.join(gitdir, "objects", "info", "alternates"), "".join(d + "\n" for d in objects_dirs))
    subprocess.run(["git", "--git-dir", gitdir, "config", "gc.auto", "0"], check=True, env=BASE_ENV)
    if token:
        write_file(os.path.join(gitdir, OWNER), token + "\n")
    return gitdir


def objects_dir(repo_path):
    r = subprocess.run(["git", "-C", repo_path, "rev-parse", "--path-format=absolute", "--git-common-dir"],
                       capture_output=True, check=True, env=BASE_ENV)
    return os.path.join(r.stdout.decode().strip(), "objects")


# ---------------------------------------------------------------------------------------------------
# Independent facts: what Git says a sync contains, without asking the CLI.


# Corpus convention for naming sync merges, as in the research harness. Structure alone cannot separate a
# sync merge from a landing PR merge or an old upstream merge once a fork moves between upstream release
# branches, because the previous sync's upstream tip is then not an ancestor of the new one.
SYNC_SUBJECT = re.compile(r"^merge upstream/", re.I)
ORACLE_VERSION = 2  # bump when fact derivation changes, so cached facts are recomputed


def previous_syncs(g, dest, onto):
    """Latest sync merges in dest: sync subject, upstream's tree, a first parent not already in the second."""
    rows = [l.split(" ", 4) for l in g.lines("log", "--merges", "--format=%H %T %P %s", f"^{onto}", dest)]
    rows = [r for r in rows if len(r) == 5 and SYNC_SUBJECT.match(r[4])]
    if not rows:
        return []
    p2trees = g.lines("rev-parse", *[f"{r[3]}^{{tree}}" for r in rows])
    cands = [r[0] for r, t in zip(rows, p2trees) if t == r[1] and not g.is_ancestor(r[2], r[3])]
    return g.lines("merge-base", "--independent", *cands) if len(cands) > 1 else cands


def plan_carries(g, dest, prev):
    """Design §3.2 order: the previous sync PR's carries, then first-parent merge order, topo within each."""
    cut = [f"^{p}" for m in prev for p in g.parents(m)]
    every = g.lines("rev-list", "--no-merges", dest, *cut)
    spine = g.lines("rev-list", "--reverse", "--first-parent", dest, *cut)
    order, seen = [], set()

    def take(shas):
        for s in shas:
            if s not in seen:
                seen.add(s)
                order.append(s)

    for m in prev:
        landing = next((f for f in spine if len(g.parents(f)) > 1 and g.is_ancestor(m, g.parents(f)[1])), None)
        if landing:
            take(g.lines("rev-list", "--reverse", "--topo-order", "--no-merges", g.parents(landing)[1], f"^{m}", *cut))
    own_changes = []
    for f in spine:
        ps = g.parents(f)
        if len(ps) == 1:
            take([f])
            continue
        take(g.lines("rev-list", "--reverse", "--topo-order", "--no-merges", f, f"^{ps[0]}", *cut))
        if len(ps) == 2:
            clean, tree, _ = g.merge_tree(g.out("merge-base", ps[0], ps[1]), ps[0], ps[1], dest)
            if not clean or tree != g.tree(f):
                own_changes.append(f)
    gaps = sorted(set(every) - seen)
    return order, own_changes, gaps


def legacy_sync(g, dest, onto, landing):
    """Carries after a sync that landed through a legacy rebase PR, named by the case as its landing merge.

    Such a PR replayed the carries linearly onto a newer upstream, then merged its old destination into
    the replay tip without changing the tree (the bridge), and landed the bridge on that destination.
    Every part of that shape is checked against Git here. The previous upstream is the replay tip's
    single merge base with the incoming upstream, and the carries are the linear replay, then dest's
    own carries after the landing in design order.
    """
    def refuse(why):
        raise GitError(f"legacy sync witness {landing[:12]} does not hold: {why}")

    if g.kind(landing) != "commit":
        refuse("it is not a commit")
    ps = g.parents(landing)
    if len(ps) != 2:
        refuse(f"it has {len(ps)} parents, not two")
    bridge = ps[1]
    bps = g.parents(bridge)
    if len(bps) != 2 or bps[1] != ps[0]:
        refuse("its second parent is not a merge of the replay tip and the landing's first parent")
    olds = g.lines("merge-base", "--all", bps[0], onto)
    problems = [msg for bad, msg in (
        (len({g.tree(landing), g.tree(bridge), g.tree(bps[0])}) != 1, "landing, bridge and replay tip do not share one tree"),
        (landing not in g.lines("rev-list", "--first-parent", dest), "it is not on dest's first-parent line"),
        (len(olds) != 1 or g.lines("merge-base", "--all", dest, onto) != olds,
         "the replay tip and dest do not share one merge base with upstream"),
        (len(olds) == 1 and g.is_ancestor(olds[0], bps[1]), "its upstream was already in the old destination"),
        (len(olds) == 1 and bool(g.lines("rev-list", "--merges", bps[0], f"^{olds[0]}")), "the replay is not linear"),
    ) if bad]
    if problems:
        refuse("; ".join(problems))
    replayed = g.lines("rev-list", "--reverse", "--topo-order", "--no-merges", bps[0], f"^{olds[0]}")
    after, own_changes, gaps = plan_carries(g, dest, [landing])
    return olds[0], replayed + [c for c in after if c not in set(replayed)], own_changes, gaps


def landing_of(g, sync, tip):
    for f in g.lines("rev-list", "--reverse", "--first-parent", "--merges", tip, f"^{sync}"):
        ps = g.parents(f)
        if g.is_ancestor(sync, ps[1]) and not g.is_ancestor(sync, ps[0]):
            return f
    return None


def chain(g, start_tree, carries, attr):
    """Replay carries one by one with git merge-tree, keeping conflict markers like a pending carry would."""
    steps, prev = [], start_tree
    for c in carries:
        clean, tree, paths = g.merge_tree(f"{c}^", prev, c, attr)
        steps.append({"carry": c, "parent_tree": prev, "clean": clean, "tree": tree, "conflicts": sorted(paths)})
        prev = tree
    return steps


def sync_facts(g, sync, tip, legacy=None):
    ps = g.parents(sync)
    if len(ps) != 2 or g.tree(sync) != g.tree(ps[1]):
        raise GitError(f"{sync} is not a synthetic sync merge (two parents, second parent's tree)")
    dest, onto = ps
    if legacy:
        old, carries, own_changes, gaps = legacy_sync(g, dest, onto, legacy)
        prev, olds = [], [old]
    else:
        prev = previous_syncs(g, dest, onto)
        olds = g.lines("merge-base", "--independent", *{g.parents(m)[1] for m in prev}) if prev else []
        carries, own_changes, gaps = plan_carries(g, dest, prev) if prev else ([], [], [])
    landing = landing_of(g, sync, tip)
    landed_tip = g.parents(landing)[1] if landing else None
    landed = g.lines("rev-list", "--reverse", "--topo-order", "--no-merges", landed_tip, f"^{sync}") if landing else []
    subjects = {c: g.out("show", "-s", "--format=%s", c) for c in carries + landed}
    rebuild = chain(g, g.tree(olds[0]), carries, dest) if len(olds) == 1 else []
    fresh = chain(g, g.tree(onto), carries, dest)
    return {
        "sync": sync, "dest": dest, "onto": onto, "tip": tip,
        "previous_syncs": prev, "legacy_sync": legacy, "source_old": olds[0] if len(olds) == 1 else None,
        "carries": carries, "merges_with_own_changes": own_changes, "plan_gaps": gaps,
        "landing": landing, "landed_tip": landed_tip, "landed": landed, "subjects": subjects,
        "plan_reproduces_dest": bool(rebuild) and all(s["clean"] for s in rebuild) and rebuild[-1]["tree"] == g.tree(dest),
        "fresh": fresh,
        "fresh_clean": all(s["clean"] for s in fresh),
        "fresh_equals_landed": bool(fresh) and landed_tip is not None and fresh[-1]["tree"] == g.tree(landed_tip),
    }


PIN_LIMIT = 200


def pin_digest(value):
    """Pin a long list or map by count and digest so one odd sync does not bloat cases.json."""
    if len(value) <= PIN_LIMIT:
        return value
    return f"{len(value)} entries, sha256 {hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()}"


def pin_summary(f):
    """The pinned subset of facts stored in cases.json. A runtime mismatch means the oracle or input drifted."""
    return {
        "dest": f["dest"], "onto": f["onto"], "source_old": f["source_old"], "landing": f["landing"],
        "carries": pin_digest(f["carries"]), "landed": pin_digest(f["landed"]),
        "fresh_conflicts": pin_digest({s["carry"]: s["conflicts"] for s in f["fresh"] if not s["clean"]}),
        "plan_reproduces_dest": f["plan_reproduces_dest"], "fresh_equals_landed": f["fresh_equals_landed"],
    }


# ---------------------------------------------------------------------------------------------------
# Upstream-preserved lower bound (design §3.2 step 4.2, by set rather than per-hunk multiset).


def text_lines(data):
    return [l for l in (data or b"").split(b"\n") if l.strip()]


def line_counts(g, parent_tree, result_tree, original, paths):
    """How often each line stands in the four versions of each path that the parent has.

    Yields the path with the counts in the original's parent, the original, the parent and the result. A file
    that upstream or the original renamed is one file: it goes by the name the result has it at, and by the
    parent's name when the result lacks it.
    """
    # Finding renames compares all that a side changed, so ask only when a side lacks the name.
    renamed = functools.cache(lambda: g.renames(f"{original}^", original))
    upstream = functools.cache(lambda: {new: old for old, new in g.renames(f"{original}^", parent_tree).items()})
    for p in sorted(paths):
        before = text_lines(g.blob(parent_tree, p))
        if not before:
            continue
        source = p if g.blob(f"{original}^", p) is not None else upstream().get(p, p)
        name = source if g.blob(original, source) is not None else renamed().get(source, source)
        result = g.blob(result_tree, p)
        base = collections.Counter(text_lines(g.blob(f"{original}^", source)))
        orig = collections.Counter(text_lines(g.blob(original, name)))
        if result is None and g.blob(result_tree, name) is not None:
            p, result = name, g.blob(result_tree, name)
        yield p, base, orig, collections.Counter(before), collections.Counter(text_lines(result))


def vanished_lines(counted):
    """Lines the parent had at each path that the result lacks entirely, unless the original carry removed a copy.

    Takes what line_counts yields and returns two maps from path to lines. Upstream additions are lines the
    parent holds more often than the original's parent did: upstream added them since, so removing them loses
    upstream work, and a verifier following the design must flag them as lost. Preexisting lines were already
    as frequent in the original's parent. Removing them goes beyond what the original did, so the path needs a
    finding, but any finding will do, an intent flag included. Owned and generated exemptions need config, and
    these runs have none.
    """
    added, preexisting = {}, {}
    for p, base, orig, parent, after in counted:
        gone = {l for l in parent if not after[l] and base[l] <= orig[l]}
        for into, lines in ((added, {l for l in gone if parent[l] > base[l]}),
                            (preexisting, {l for l in gone if parent[l] <= base[l]})):
            if lines:
                into[p] = sorted(lines)
    return added, preexisting


def miscounted_lines(counted):
    """Lines of which the result holds some copies, and not the number that the two sides leave.

    One kind has a copy less than the parent though the original carry removed none. In the other a copy that
    the original removed is there again, and upstream has as many as before. Where upstream has another number
    it may have removed that copy itself and added one elsewhere, which counts cannot tell.
    """
    wrong = {}
    for p, base, orig, parent, after in counted:
        lines = {l for l in parent if 0 < after[l] < parent[l] and base[l] <= orig[l]}
        lines |= {l for l in parent if orig[l] < base[l] == parent[l] and after[l] > orig[l]}
        if lines:
            wrong[p] = sorted(lines)
    return wrong


def loss_sample(lost, paths):
    """One line of evidence per path: count and the longest lost line, which is usually the telling one."""
    return "; ".join(f"{p} ({len(lost[p])} lines, e.g. {max(lost[p], key=len).decode(errors='replace').strip()[:70]!r})"
                     for p in paths[:4]) + (f"; and {len(paths) - 4} more paths" if len(paths) > 4 else "")


def loss_evidence(c):
    """Whether check c shows that the CLI saw lost upstream lines. A marker, intent or inventory finding on
    the same path says the path needs review, not that the loss was found. upstream-preserved also reports
    deleted upstream lines that came back (kind "resurrected"), a different defect, so only kind "lost" counts."""
    return c.get("name") == "upstream-preserved" and c.get("kind") == "lost"


def flagged_paths(checks, loss_only=True):
    """Paths a check flags or fails: by default loss evidence only, with loss_only=False any finding."""
    return {c.get("path") for c in checks or [] if isinstance(c, dict) and c.get("result") in ("flag", "fail")
            and (not loss_only or loss_evidence(c))}


def vendored_modules(g, tree, root):
    """What tree's vendor/modules.txt lists: module -> (version, replacement or "", packages), or None without one."""
    data = g.blob(tree, root + "/modules.txt")
    if data is None:
        return None
    mods, cur = {}, None
    for line in data.decode(errors="replace").splitlines():
        head = re.match(r"# (\S+) (v\S+)(?: => (.+))?$", line)
        if head:
            cur = mods[head[1]] = (head[2], head[3] or "", set())
        elif cur and line and not line.startswith("#"):
            cur[2].add(line)
    return mods


def go_mods(g, tree, directory):
    """The go.mod beside a vendor directory, or go.work and every go.mod it uses when it vendors a workspace."""
    read = lambda p: (g.blob(tree, os.path.normpath(directory + p)) or b"").decode(errors="replace")
    if not read("vendor/modules.txt").startswith("## workspace"):
        return read("go.mod")
    work = read("go.work")
    uses = re.findall(r"^\s*(?:use\s+)?(\.\S*)\s*$", work, re.M)
    return "\n".join([work, *(read(u + "/go.mod") for u in uses)])


def why_not_vendored(g, trees, path, mods):
    """Why module versions do not account for path, or None when they do. trees are the ones the finding compares."""
    root, sep, rel = path.partition("vendor/")
    if not sep or root and not root.endswith("/"):
        return "it is not in a vendor directory"
    root += "vendor"
    states, held, own = set(), {}, set()
    for tree in trees:
        if (tree, root) not in mods:
            mods[tree, root] = vendored_modules(g, tree, root)
        if g.blob(tree, path) is not None:
            # The package it is copied with, which another tree may not use.
            used = [p for _, _, packages in (mods[tree, root] or {}).values() for p in packages if rel.startswith(p + "/")]
            own |= {max(used, key=len)} if used else set()
    for tree in trees:
        listed, data = mods[tree, root], g.blob(tree, path)
        owner = max((m for m in listed or {} if rel.startswith(m + "/")), key=len, default=None)
        if data is not None and owner is None:
            return f"{tree[:12]} has it and vendors no module it belongs to"
        if owner is None:
            states.add(None)
            continue
        version, replaced, packages = listed[owner]
        gomod = go_mods(g, tree, root[:-len("vendor")])
        required = re.findall(rf"^\s*(?:require\s+)?{re.escape(owner)}\s+(v\S+)", gomod, re.M)
        target = re.search(rf"^\s*(?:replace\s+)?{re.escape(owner)}(?:\s+{re.escape(version)})?\s+=>\s+(.+?)\s*(?://.*)?$", gomod, re.M)
        if required and version not in required or (" ".join(target[1].split()) if target else "") != replaced:
            return f"{tree[:12]}'s go.mod and modules.txt disagree on {owner}"
        if replaced and len(replaced.split()) == 1:
            source = os.path.normpath(root[:-len("vendor")] + replaced + rel[len(owner):])
            if data != g.blob(tree, source) and (data is not None or own & set(packages)):
                return f"{tree[:12]} does not hold a copy of {source}"
            states.add((tree, data))
            continue
        version = replaced or version
        for other, used in held.setdefault((owner, version), {}).items():
            if data != other and (data is not None and other is not None or used == packages):
                return f"two trees hold different content of it at {owner} {version}"
        held[owner, version][data] = packages
        states.add((owner, version, data is None))
    return None if len(states) > 1 else "every tree has its module at one version"


def check_grouped(v, g, where, checks, trees):
    """Paths of the flags that put findings on vendored files down to module versions, each confirmed here."""
    confirmed, mods = set(), {}
    for c in checks or []:
        if not isinstance(c, dict) or c.get("name") != "vendored-modules":
            continue
        v.counts["grouped_flags"] += 1
        bad = {p: why for p in c.get("paths") or [] if (why := why_not_vendored(g, trees, p, mods))}
        for p, why in sorted(bad.items())[:3]:
            v.fail("grouped", f"{where}: {p} is grouped as a vendored module at another version, but {why}")
        confirmed |= set(c.get("paths") or []) - set(bad)
    v.counts["grouped_paths"] += len(confirmed)
    return confirmed


def check_losses(v, where, counted, checks, grouped=()):
    """Every path that lost upstream additions needs loss evidence. Other findings there are counted apart.
    Every path that lost preexisting lines beyond the original's own deletions needs some finding. Paths a
    group names count for both once check_grouped confirmed them. A miscounted line needs a finding on its path
    that quotes it, since another finding there says nothing about a copy."""
    loss, review = flagged_paths(checks) | set(grouped), flagged_paths(checks, False) | set(grouped)
    counted = list(counted)
    lost, preexisting = vanished_lines(counted)
    miscounted = miscounted_lines(counted)
    v.counts["miscounted_paths"] += len(miscounted)
    v.counts["miscounted_lines"] += sum(map(len, miscounted.values()))
    quoted = {(c.get("path"), l) for c in checks or [] if isinstance(c, dict) and c.get("result") in ("flag", "fail")
              for l in c.get("lines") or []}
    unseen = {p: left for p, lines in miscounted.items() if p not in grouped
              and (left := [l for l in lines if (p, l.decode(errors="replace")) not in quoted])}
    if unseen:
        v.fail("miscounted_copies", f"{where}: a repeated line has too few or too many copies, and no finding quotes "
                                    f"it: {loss_sample(unseen, sorted(unseen))}")
    v.counts["preexisting_deleted_paths"] += len(preexisting)
    unreviewed = sorted(set(preexisting) - review)
    if unreviewed:
        v.fail("unreviewed_deletion", f"{where}: lines already in the original's parent deleted with no finding: "
                                      f"{loss_sample(preexisting, unreviewed)}")
    unflagged = sorted(set(lost) - loss)
    v.counts["lost_paths"] += len(lost)
    v.counts["review_paths"] += len(review)
    other = [p for p in unflagged if p in review]
    v.counts["lost_paths_other_finding_only"] += len(other)
    if unflagged:
        v.fail("unflagged_loss", f"{where}: upstream lines lost with no upstream-preserved lost-line flag"
                                 + (f" ({len(other)} have only another finding)" if other else "")
                                 + f": {loss_sample(lost, unflagged)}")


# ---------------------------------------------------------------------------------------------------
# Report checks.


class Verdict:
    def __init__(self, case):
        self.case, self.failures = case, []
        self.counts = collections.Counter()

    def fail(self, code, msg):
        self.failures.append((code, msg))

    @property
    def ok(self):
        return not self.failures

    def as_dict(self):
        return {"case": self.case["id"], "verdict": "PASS" if self.ok else "FAIL",
                "failures": [{"code": c, "message": m} for c, m in self.failures],
                "counts": dict(self.counts)}


def check_schema(v, rep, kind):
    """Shape of the common report contract. Collects every violation."""
    def need(obj, key, typ, where):
        if not isinstance(obj, dict) or key not in obj:
            v.fail("schema", f"{where} lacks {key}")
            return None
        if typ and not isinstance(obj[key], typ):
            v.fail("schema", f"{where}.{key} is {type(obj[key]).__name__}")
            return None
        return obj[key]

    nothing_to_do = rep.get("outcome") == "up-to-date"

    def oid(val, where, optional=False):
        if val in (None, "") and (optional or nothing_to_do):
            return
        if not isinstance(val, str) or not OID.match(val):
            v.fail("ids", f"{where} is not a full object ID: {val!r}")

    folded = any(isinstance(c, dict) and c.get("folds") for c in (rep.get("plan") or {}).get("carries") or [])
    if rep.get("version") != 1 + folded:
        v.fail("schema", f"version is {rep.get('version')!r}")
    if rep.get("outcome") not in OUTCOMES:
        v.fail("schema", f"outcome {rep.get('outcome')!r}")
    plan = need(rep, "plan", dict, "report")
    if plan is not None:
        for k in ("source_old", "source_new", "dest_tip"):
            oid(plan.get(k), f"plan.{k}")
        for i, c in enumerate(need(plan, "carries", list, "plan") or []):
            oid(c.get("sha") if isinstance(c, dict) else c, f"plan.carries[{i}].sha")
    oid(rep.get("head"), "head", optional=kind == "audit")
    oid(rep.get("final_tree"), "final_tree", optional=kind == "audit")
    for i, c in enumerate(need(rep, "final_checks", list, "report") or []):
        check_check(v, c, f"final_checks[{i}]")
    for i, r in enumerate(need(rep, "results", list, "report") or []):
        w = f"results[{i}]"
        carry = need(r, "carry", dict, w)
        if carry is not None:
            oid(carry.get("sha"), f"{w}.carry.sha")
            need(carry, "subject", str, f"{w}.carry")
        if need(r, "outcome", str, w) not in CARRY_OUTCOMES:
            v.fail("schema", f"{w}.outcome {r.get('outcome')!r}")
        oid(r.get("replayed_sha"), f"{w}.replayed_sha", optional=True)
        oid(r.get("final_tree"), f"{w}.final_tree", optional=r.get("outcome") in ("Dropped", "Empty") or kind == "audit")
        for j, c in enumerate(need(r, "conflicts", list, w) or []):
            need(c, "path", str, f"{w}.conflicts[{j}]")
        need(r, "blocked_by", list, w)
        for j, c in enumerate(need(r, "checks", list, w) or []):
            check_check(v, c, f"{w}.checks[{j}]")


def check_check(v, c, where):
    if not isinstance(c, dict) or not isinstance(c.get("name"), str) or c.get("result") not in CHECK_RESULTS \
            or "evidence" not in c:
        v.fail("schema", f"{where} needs name, result in {sorted(CHECK_RESULTS)} and evidence: {str(c)[:120]}")


def check_exit(v, rep, code, mode):
    want = EXIT_CODES.get(rep.get("outcome"))
    allowed = {want} | ({0} if mode == "audit" and want != 1 else set())
    if code not in allowed:
        v.fail("exit_code", f"exit {code} for outcome {rep.get('outcome')!r}, want {sorted(allowed)}")


def sequence_diff(v, want, got, what):
    """Compare a reported sequence with Git's. Missing, extra and repeated entries all count as unmatched."""
    seen, dups = set(), []
    for s in got:
        if s in seen:
            dups.append(s)
        seen.add(s)
    wanted = set(want)
    missing = [s for s in want if s not in seen]
    extra = [s for s in dict.fromkeys(got) if s not in wanted]
    v.counts[f"{what}_expected"] += len(want)
    v.counts[f"{what}_unmatched_missing"] += len(missing)
    v.counts[f"{what}_unmatched_extra"] += len(extra)
    v.counts[f"{what}_unmatched_duplicate"] += len(dups)
    if missing:
        v.fail("unmatched", f"{len(missing)} {what} missing from the report: {[str(s)[:12] for s in missing[:8]]}")
    if extra:
        v.fail("unmatched", f"{len(extra)} unexpected {what} in the report: {[str(s)[:12] for s in extra[:8]]}")
    if dups:
        v.fail("duplicate", f"{len(dups)} {what} reported more than once: {[str(s)[:12] for s in dups[:8]]}")
    common_want = [s for s in want if s in seen]
    common_got = [s for s in dict.fromkeys(got) if s in wanted]
    i = next((i for i, (a, b) in enumerate(zip(common_want, common_got)) if a != b), None)
    if i is not None:
        v.fail("order", f"{what} order differs at {i}: expected {common_want[i][:12]}, got {common_got[i][:12]}")


def check_outcome_consistency(v, rep, results):
    """The overall outcome must agree with what the report itself found."""
    outcome = rep.get("outcome")
    checks = [c for r in results for c in r.get("checks") or []] + list(rep.get("final_checks") or [])
    open_checks = [c for c in checks if isinstance(c, dict) and c.get("result") in ("flag", "fail")]
    pending = [r for r in results if r.get("outcome") == "Pending"]
    if outcome == "ready" and (open_checks or pending):
        v.fail("outcome", f"outcome ready with {len(pending)} pending carries and {len(open_checks)} open checks")
    if outcome == "verification-failed" and not open_checks:
        v.fail("outcome", "outcome verification-failed but no check flags or fails")


def check_replay(v, g, f, rep):
    """Every pick against Git: plan inputs, order, parent chain, tree, outcome claim, losses, blockers."""
    exp = v.case.get("expect", {})
    if not f["plan_reproduces_dest"]:
        v.fail("unverified", "Git's carry set does not rebuild dest, so the replay cannot be checked")
        return
    plan = rep.get("plan") or {}
    up_to_date = rep.get("outcome") == "up-to-date"
    for key, want in (("dest_tip", f["dest"]), ("source_new", f["onto"]), ("source_old", f["source_old"])):
        if plan.get(key) != want and not (up_to_date and key == "source_old"):
            v.fail("plan_inputs", f"plan.{key} is {plan.get(key)}, Git says {want}")
    if up_to_date:
        # Design §5: with no forced replay, up-to-date is right exactly when upstream is already in dest.
        if not g.is_ancestor(f["onto"], f["dest"]):
            v.fail("outcome", f"up-to-date, but upstream {f['onto'][:12]} is not in dest {f['dest'][:12]}")
        if not rep.get("results"):
            return
        v.fail("outcome", "up-to-date report carries results; checking them anyway")
    sequence_diff(v, f["carries"], [c.get("sha") if isinstance(c, dict) else c for c in plan.get("carries", [])], "carries")
    results = rep.get("results") or []
    sequence_diff(v, f["carries"], [(r.get("carry") or {}).get("sha") for r in results], "results")

    attr = f["dest"]
    known = set(f["carries"])
    prev_tree, prev_commit, last_commit = g.tree(f["onto"]), None, None
    pending = {}  # original sha -> conflicted paths still unresolved
    for i, r in enumerate(results):
        c = (r.get("carry") or {}).get("sha")
        oc = r.get("outcome")
        where = f"results[{i}] {str(c)[:12]} {oc}"
        if c not in known:
            continue
        clean, tree, conflicts = g.merge_tree(f"{c}^", prev_tree, c, attr)
        final = r.get("final_tree")
        rep_conflicts = {x.get("path") for x in r.get("conflicts") or [] if isinstance(x, dict)}
        v.counts[f"outcome_{oc}"] += 1

        replayed = r.get("replayed_sha")
        if replayed:
            if replayed == c:
                v.fail("distinct", f"{where}: replayed_sha equals the original commit")
            elif g.kind(replayed) != "commit":
                v.fail("missing_object", f"{where}: replayed_sha {replayed} is not a commit in the run repo")
            else:
                if g.tree(replayed) != final:
                    v.fail("tree", f"{where}: commit tree {g.tree(replayed)[:12]} != reported final_tree {str(final)[:12]}")
                parents = g.parents(replayed)
                if prev_commit is None:
                    base = parents[0] if len(parents) == 1 else None
                    if not base or g.parents(base) != [f["dest"], f["onto"]] or g.tree(base) != g.tree(f["onto"]):
                        v.fail("parent", f"{where}: first replayed commit's parent {parents} is not the synthetic "
                                         f"merge of dest {f['dest'][:12]} and source {f['onto'][:12]} with the source tree")
                elif parents != [prev_commit]:
                    v.fail("parent", f"{where}: parents {[p[:12] for p in parents]}, want previous replayed {prev_commit[:12]}")
                if g.out("show", "-s", "--format=%an <%ae> %at", replayed) != g.out("show", "-s", "--format=%an <%ae> %at", c):
                    v.counts["author_changed"] += 1
                prev_commit = last_commit = replayed
        elif oc not in ("Dropped", "Empty") and v.case["mode"] == "sync":
            v.fail("missing_object", f"{where}: no replayed_sha")

        if oc == "Clean":
            if not clean:
                v.fail("clean_claim", f"{where}: Git conflicts on {sorted(conflicts)} but the report says Clean")
            elif final != tree:
                v.fail("tree", f"{where}: final_tree {str(final)[:12]} != Git's clean replay {tree[:12]}")
        elif oc == "Empty":
            if not clean or tree != prev_tree:
                v.fail("empty_claim", f"{where}: Git's replay is {'clean' if clean else 'conflicted'} and "
                                      f"{'unchanged' if tree == prev_tree else 'changes the parent tree'}")
            if final not in (None, prev_tree):
                v.fail("tree", f"{where}: Empty result's final_tree differs from its parent")
        elif oc == "Dropped":
            v.fail("dropped", f"{where}: carry dropped")
            if replayed:
                v.fail("dropped", f"{where}: dropped carry has a replayed commit")
        elif oc in ("Pending", "Rule", "Proposed"):
            if clean:
                v.fail("conflict_claim", f"{where}: Git replays it cleanly")
            if oc == "Pending" and (not rep_conflicts or not rep_conflicts <= conflicts):
                v.fail("conflict_claim", f"{where}: reported conflicts {sorted(rep_conflicts)} not a nonempty "
                                         f"subset of Git's {sorted(conflicts)}")
            if final:
                outside = g.changed(final, tree) - conflicts
                if outside:
                    v.fail("tree", f"{where}: differs from Git's replay outside conflicted paths: {sorted(outside)[:6]}")
                resolved = conflicts - rep_conflicts
                for p in sorted(resolved):
                    blob = g.blob(final, p)
                    if blob and MARKER.search(blob):
                        v.fail("markers", f"{where}: {p} is resolved but has conflict markers")
                check_losses(v, where, line_counts(g, prev_tree, final, c, resolved), r.get("checks"))
            if oc == "Pending":
                pending[c] = rep_conflicts
        touched = g.changed(f"{c}^", c)
        need = {k for k, paths in pending.items() if k != c and touched & paths}
        got = {b.get("sha") if isinstance(b, dict) else b for b in r.get("blocked_by") or []}
        if need - got:
            v.fail("blocked_by", f"{where}: touches pending paths of {[k[:12] for k in need - got]} but blocked_by omits them")
        if got - set(f["carries"][:f["carries"].index(c)]):
            v.fail("blocked_by", f"{where}: blocked_by names carries that are not earlier: {sorted(got)[:4]}")
        if final and oc not in ("Dropped",):
            prev_tree = final
        elif oc not in ("Dropped", "Empty"):
            v.fail("tree", f"{where}: no final_tree, so later picks cannot be checked")
        v.counts["picks_checked"] += 1

    outcome = rep.get("outcome")
    head = rep.get("head")
    if head:
        if g.kind(head) != "commit":
            v.fail("head", f"head {head} is not a commit in the run repo")
        else:
            if g.tree(head) != rep.get("final_tree"):
                v.fail("head", f"head tree {g.tree(head)[:12]} != report final_tree {str(rep.get('final_tree'))[:12]}")
            if last_commit and head != last_commit:
                extra = g.lines("rev-list", head, f"^{last_commit}") if g.is_ancestor(last_commit, head) else None
                v.fail("head", f"head {head[:12]} is not the last replayed commit {last_commit[:12]}"
                               + (f"; {len(extra)} unreported commits follow it" if extra else ""))
            if last_commit == head and rep.get("final_tree") != prev_tree:
                v.fail("head", "final_tree differs from the last carry's tree")
    elif v.case["mode"] == "sync":
        v.fail("head", "sync report has no head")
    check_outcome_consistency(v, rep, results)
    final_tree = rep.get("final_tree")
    if final_tree and f["landed_tip"]:
        equal = final_tree == g.tree(f["landed_tip"])
        v.counts["final_equals_landed"] += equal
        if exp.get("final_equals_landed") and not equal:
            v.fail("landed", f"final tree differs from the landed tip on {sorted(g.changed(final_tree, f['landed_tip']))[:6]}")
    for c, paths in exp.get("pending", {}).items():
        got = next((r for r in results if (r.get("carry") or {}).get("sha") == c), None)
        have = {x.get("path") for x in (got or {}).get("conflicts") or [] if isinstance(x, dict)}
        if not got or got.get("outcome") != "Pending" or not set(paths) <= have:
            v.fail("expected_pending", f"{c[:12]} should be Pending on {paths}, got {(got or {}).get('outcome')} {sorted(have)}")
    for s in exp.get("preserve", []):
        if outcome in ("ready", "up-to-date") and s["text"].encode() not in (g.blob(final_tree, s["path"]) or b""):
            v.fail("preserve", f"outcome {outcome} but {s['path']} lost {s['text']!r}")


def audited_commit(r):
    """The landed commit an audit result describes. A report may name it as the carry, or name the
    original as the carry and the landed copy as replayed_sha."""
    return r.get("replayed_sha") or (r.get("carry") or {}).get("sha")


def check_judged_text(v, g, row, checks):
    """Require the lost-line findings to cite the distinct deleted text on this judged path."""
    path = row["path"]

    def deleted(commit):
        before = set(text_lines(g.blob(commit + "^", path)))
        return before.difference(text_lines(g.blob(commit, path)))

    expected = deleted(row["landed"]) - deleted(row["original"])
    cited = {line.encode() for c in checks if isinstance(c, dict) and c.get("path") == path
             and c.get("result") in ("flag", "fail") and loss_evidence(c)
             and isinstance(c.get("lines"), list) for line in c["lines"] if isinstance(line, str)}
    missing = expected - cited
    if not expected or missing:
        v.fail("judged_text", f"judged loss case {row['case']} {path} on {row['landed'][:12]}: "
                              f"cited {len(expected) - len(missing)} of {len(expected)} distinct deleted lines")
    else:
        v.counts["judged_REAL_LOSS_text_verified"] += 1


def check_unlanded(v, g, f, results, paired):
    """An original that did not land was compared with nothing, so the audit has to ask about it,
    unless Git's pick of it changes nothing on some landed commit, or on the parent of the first."""
    listed = set()
    for r in results:
        sha = r["carry"]["sha"]
        for c in r.get("checks") or []:
            if c.get("name") != "inventory" or c.get("result") == "pass":
                continue
            listed.add(sha)
            v.counts["unlanded"] += 1
            if c.get("result") == "note":
                nothing = lambda at: g.merge_tree(f"{sha}^", at, sha, at)[:2] == (True, g.tree(at))
                if f["landed"] and any(nothing(at) for at in [f["landed"][0] + "^", *f["landed"]]):
                    continue
                v.fail("inventory", f"original {sha[:12]} did not land, and the audit only notes it")
    # Carries that do not rebuild dest are not known to be the originals.
    for sha in f["carries"] if f["plan_reproduces_dest"] else []:
        if sha not in paired and sha not in listed:
            v.fail("inventory", f"original {sha[:12]} did not land, and the audit has no inventory finding on it")


def check_audit(v, g, f, rep, judged):
    landed = set(f["landed"])
    # A report may also list originals that did not land, as Dropped or Empty with no replayed commit.
    unlanded = lambda r: (not r.get("replayed_sha") and r.get("outcome") in ("Dropped", "Empty")
                          and (r.get("carry") or {}).get("sha") in f["carries"] and r["carry"]["sha"] not in landed)
    notes = [r for r in rep.get("results") or [] if unlanded(r)]
    results = [r for r in rep.get("results") or [] if not unlanded(r)]
    v.counts["originals_reported_unlanded"] += len(notes)
    paired = {(r.get("carry") or {}).get("sha") for r in results}
    for r in notes:
        if r["carry"]["sha"] in paired:
            v.fail("pairing", f"{r['carry']['sha'][:12]} is reported {r['outcome']} and also paired with a landed commit")
    sequence_diff(v, f["landed"], [audited_commit(r) for r in results], "landed")
    check_outcome_consistency(v, rep, rep.get("results") or [])
    plan = rep.get("plan") or {}
    if not f["plan_reproduces_dest"]:
        v.fail("unverified", "Git's carry set does not rebuild dest, so plan, pairing and losses cannot be checked")
    for key, want in (("dest_tip", f["dest"]), ("source_new", f["onto"]), ("source_old", f["source_old"])):
        if plan.get(key) != want:
            v.fail("plan_inputs", f"plan.{key} is {plan.get(key)}, Git says {want}")
    sequence_diff(v, f["carries"], [c.get("sha") if isinstance(c, dict) else c for c in plan.get("carries") or []],
                  "carries")
    # Each original stands behind at most one result, landed or not.
    named = collections.Counter((r.get("carry") or {}).get("sha") for r in results if audited_commit(r) != (r.get("carry") or {}).get("sha"))
    named.update(r["carry"]["sha"] for r in notes)
    for orig, n in named.items():
        if n > 1:
            v.fail("many_to_one", f"{n} results map to original {str(orig)[:12]}")
    head, final = rep.get("head"), rep.get("final_tree")
    if head and (not f["landed"] or head != f["landed"][-1] or (results and audited_commit(results[-1]) != head)):
        extra = g.lines("rev-list", head, f"^{f['landed'][-1]}") if f["landed"] and g.kind(head) == "commit" \
            and g.is_ancestor(f["landed"][-1], head) else None
        v.fail("head", f"head {head[:12]} is not the last landed commit, reported last"
                       + (f"; {len(extra)} commits follow the last landed one" if extra else ""))
    if final and final != g.tree(head or (f["landed"] or [None])[-1] or f["dest"]):
        v.fail("tree", f"final_tree {final[:12]} is not the tree of the head it describes")
    by_sha = {audited_commit(r): r for r in results}
    # Replaying, amending and rewording a commit keep its author and author date. A commit written again for
    # the sync keeps only its subject and author.
    show = lambda fmt: functools.cache(lambda c: g.out("show", "-s", "--format=" + fmt, c))
    who, signed = show("%s%x00%ae"), show("%ae%x00%at")
    exact = lambda c: (who(c), signed(c))
    # An original that the report pairs with one landed commit, or says did not land, is not there for another.
    originals, gone = {}, {r["carry"]["sha"] for r in notes}
    for c in f["carries"]:
        if c not in paired and c not in gone:
            originals.setdefault(who(c), []).append(c)
    used = {}  # landed commit -> (original the loss check used, whether the report named it)
    for L in f["landed"]:
        r = by_sha.get(L)
        if r is None:
            continue
        if r.get("final_tree") not in (None, g.tree(L)):
            v.fail("tree", f"landed {L[:12]}: final_tree {r['final_tree'][:12]} is not the landed tree {g.tree(L)[:12]}")
        if not f["plan_reproduces_dest"]:
            v.counts["landed_unverified"] += 1
            continue
        named = (r.get("carry") or {}).get("sha")
        if named != L:
            # The CLI paired this landed commit with an original. Use its pairing once it is plausible.
            used[L] = (named, True)
            if named not in f["carries"] or who(named) != who(L) and signed(named) != signed(L):
                v.fail("pairing", f"landed {L[:12]} is paired with {str(named)[:12]}, which is not an original carry "
                                  f"with the same author and date, or the same author and subject")
                continue
            twins = [c for c in f["carries"] if exact(c) == exact(L)]
            if twins and named not in twins:
                v.fail("pairing", f"landed {L[:12]} is paired with {named[:12]}, but original {twins[0][:12]} has its "
                                  f"subject, author and author date")
                continue
            v.counts["landed_paired_by_date" if signed(named) == signed(L) else "landed_paired_by_subject"] += 1
            orig = named
        elif originals.get(who(L)):
            orig = originals[who(L)].pop(0)
            used[L] = (orig, False)
        else:
            v.counts["landed_unpaired"] += 1
            if not any(c.get("name") == "inventory" and c.get("result") in ("flag", "fail") for c in r.get("checks") or []):
                v.fail("inventory", f"landed {L[:12]} replays no original, and the audit has no inventory flag on it")
            continue
        counted = line_counts(g, f"{L}^", L, orig, g.changed(f"{L}^", L))
        grouped = check_grouped(v, g, f"landed {L[:12]}", r.get("checks"), [L, orig, f"{orig}^", f"{L}^"])
        check_losses(v, f"landed {L[:12]}", counted, r.get("checks"), grouped)
        v.counts["landed_checked"] += 1
    check_unlanded(v, g, f, notes, {orig for orig, _ in used.values()})
    if head:
        old = plan.get("source_old") or f["onto"]
        check_grouped(v, g, "the final tree", rep.get("final_checks"), [head, f["onto"], f["dest"], old])
    for row in judged:
        checks = (by_sha.get(row["landed"]) or {}).get("checks")
        got = ("loss" if row["path"] in flagged_paths(checks)
               else "other" if row["path"] in flagged_paths(checks, False) else "none")
        v.counts[f"judged_{row['verdict']}_{got}"] += 1
        if row["verdict"] == "REAL_LOSS" and got != "loss":
            v.fail("judged_miss", f"judged loss case {row['case']} {row['path']} on {row['landed'][:12]} has no loss flag"
                                  + (", only another finding" if got == "other" else ""))
        # A known loss counts only against its judged original. Subject and author alone match stale copies.
        if row["verdict"] == "REAL_LOSS" and row["landed"] in by_sha and f["plan_reproduces_dest"]:
            orig, named = used.get(row["landed"], (None, False))
            if orig != row["original"]:
                v.counts["judged_REAL_LOSS_wrong_original"] += 1
                v.fail("judged_original", f"judged loss case {row['case']} on {row['landed'][:12]}: "
                                          f"{'the report names' if named else 'Git pairs it with'} original "
                                          f"{str(orig)[:12]}, the judged original is {row['original'][:12]}")
            elif got == "loss":
                check_judged_text(v, g, row, checks)


# ---------------------------------------------------------------------------------------------------
# Driving one case.


def claim_work(path):
    """The work root: new, empty, or already marked by this runner. Returns its real path and token."""
    path = os.path.abspath(path)
    if os.path.islink(path) or (os.path.lexists(path) and not os.path.isdir(path)):
        raise Unsafe(f"--work {path} is a symlink or not a directory")
    os.makedirs(path, exist_ok=True)
    path = os.path.realpath(path)
    mark = os.path.join(path, WORK_MARK)
    if os.path.islink(mark) or (os.path.lexists(mark) and not os.path.isfile(mark)):
        raise Unsafe(f"{mark} is not a regular file")
    if not os.path.exists(mark):
        if os.listdir(path):
            raise Unsafe(f"--work {path} has files but no {WORK_MARK}; pass a new or empty directory")
        write_file(mark, secrets.token_hex(16) + "\n")
    token = open(mark).read().strip()
    if not re.fullmatch(r"[0-9a-f]{32}", token):
        raise Unsafe(f"{mark} does not hold a runner token")
    return path, token


class Corpus:
    def __init__(self, args):
        self.repos = {}
        for kv in args.repo or []:
            name, sep, path = kv.partition("=")
            if not sep:
                raise SystemExit(f"--repo {kv!r}: want NAME=PATH")
            self.repos[safe_name("repository", name)] = path
        self.repos_dir = args.repos_dir
        # Check every named source before the first write, so a bad --work never lands inside one.
        self.work = os.path.realpath(args.work)
        if self.repos_dir and (inside(self.work, os.path.realpath(self.repos_dir))
                               or inside(os.path.realpath(self.repos_dir), self.work)):
            raise Unsafe(f"--repos-dir {self.repos_dir} and --work {self.work} overlap")
        for name in self.repos:
            self.path(name)
        self.work, self.token = claim_work(args.work)
        self.cfg = self.managed("gitconfig")
        write_file(self.cfg, "[user]\n\tname = replay-check\n\temail = replay-check@invalid\n"
                             "[gc]\n\tauto = 0\n[commit]\n\tgpgsign = false\n[core]\n\thooksPath = /dev/null\n")
        # GIT_CEILING_DIRECTORIES keeps Git from walking out of a checkout into an enclosing repository.
        self.env = dict(BASE_ENV, GIT_CONFIG_GLOBAL=self.cfg, GIT_CEILING_DIRECTORIES=self.work)

    def managed(self, *parts, mkdir=False):
        """A path under the work root with no symlink on the way, so nothing written there escapes it."""
        p = self.work
        for part in parts:
            if part in ("", ".", "..") or "/" in part:
                raise Unsafe(f"refusing path part {part!r}")
            p = os.path.join(p, part)
            if os.path.islink(p):
                raise Unsafe(f"refusing symlink {p} inside the work root")
        if mkdir:
            os.makedirs(p, exist_ok=True)
        return p

    def owned(self, gitdir):
        mark = os.path.join(gitdir, OWNER)
        return (os.path.isdir(gitdir) and not os.path.islink(gitdir) and os.path.isfile(mark)
                and not os.path.islink(mark) and open(mark).read().strip() == self.token)

    def remove_owned(self, path, gitdir):
        if not os.path.lexists(path):
            return
        if not self.owned(gitdir):
            raise Unsafe(f"refusing to remove {path}: no {OWNER} token from this work root")
        shutil.rmtree(path)

    def path(self, name):
        """The original repository for name. It must stay outside the work root and the work root outside it."""
        safe_name("repository", name)
        if name in self.repos:
            p = self.repos[name]
        else:
            p = next((os.path.join(self.repos_dir, c) for c in (name, name + ".git")
                      if self.repos_dir and os.path.isdir(os.path.join(self.repos_dir, c))), None)
            if p is None:
                raise SystemExit(f"repository {name!r} not found; pass --repo {name}=PATH or --repos-dir DIR")
        real = os.path.realpath(p)
        ask = lambda *a: subprocess.run(["git", "-C", real, "rev-parse", *a], capture_output=True, text=True,
                                        env=BASE_ENV).stdout.strip()
        root = ask("--absolute-git-dir") if ask("--is-bare-repository") == "true" else ask("--show-toplevel")
        # Without this, a plain directory inside some other repository would silently stand for that repository.
        if not root or os.path.realpath(root) != real:
            raise Unsafe(f"source {p} is not the root of a Git repository")
        common = os.path.realpath(os.path.dirname(objects_dir(real)))
        if any(inside(a, b) for a, b in ((self.work, real), (self.work, common), (real, self.work), (common, self.work))):
            raise Unsafe(f"source {p} and work root {self.work} overlap")
        return real

    def commit(self, name, rev):
        """The full ID of a commit in the original repository. The scratch repositories have none of its branches."""
        r = subprocess.run(["git", "-C", self.path(name), "rev-parse", "--verify", "--quiet", "--end-of-options",
                            f"{rev}^{{commit}}"], capture_output=True, text=True, env=self.env)
        if r.returncode:
            raise SystemExit(f"{rev!r} is not a commit in {self.path(name)}")
        return r.stdout.strip()

    def oracle(self, name, path=None, extra_objects=()):
        """Bare scratch repo for merge-tree output: one shared per repository, or a fresh one at path."""
        stores = [objects_dir(self.path(name)), *extra_objects]
        if path is None:
            gd = self.managed("oracle", mkdir=True) + "/" + safe_name("repository", name) + ".git"
            if not os.path.lexists(gd):
                scratch_repo(gd, stores, token=self.token)
            elif not self.owned(gd):
                raise Unsafe(f"refusing to use {gd}: no {OWNER} token from this work root")
        else:
            gd = path
            if not inside(self.work, os.path.realpath(os.path.dirname(gd))):
                raise Unsafe(f"refusing oracle path {gd} outside the work root")
            self.remove_owned(gd, gd)
            scratch_repo(gd, stores, token=self.token)
        return Git(gd, self.env)

    def checkout(self, name, head, at=None, stale=()):
        """A new checkout of head on main for one CLI run, with no files written.

        The CLI works from Git objects, so every path is marked skip-worktree instead of written out. A large
        repository then checks out in a fraction of a second, so no checkout is reused or reset between
        runs. at is a path under the work root, checkouts/<name> by default. A checkout already there is
        replaced only when it holds this work root's token, after the stale files of its last run. The returned
        lock keeps two runs off one path.
        """
        safe_name("repository", name)
        path = at or os.path.join(self.managed("checkouts", mkdir=True), name)
        if not inside(self.work, os.path.realpath(os.path.dirname(path))) or os.path.islink(path):
            raise Unsafe(f"refusing checkout path {path} outside the work root")
        lock = os.fdopen(os.open(path + ".lock", os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o644), "w")
        fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            discard(stale)
            self.remove_owned(path, os.path.join(path, ".git"))
            gd = scratch_repo(path, [objects_dir(self.path(name))], bare=False, token=self.token)
            Git(gd, self.env).run("update-ref", "refs/heads/main", head)
            for cmd in (["sparse-checkout", "set", "--no-cone", "/.replaycheck-writes-no-files"], ["read-tree", "-mu", "HEAD"]):
                subprocess.run(["git", "--git-dir", gd, "--work-tree", path, *cmd], cwd=path, check=True,
                               capture_output=True, env=self.env)
        except BaseException:
            lock.close()
            raise
        return lock, gd

    def facts(self, name, sync, tip, legacy=None):
        gitv = subprocess.run(["git", "--version"], capture_output=True, text=True).stdout.split()[-1]
        safe_name("repository", name)
        witness = f"-legacy{legacy[:16]}" if legacy else ""
        cache = os.path.join(self.managed("facts", mkdir=True),
                             f"{name}-{sync[:16]}-{tip[:16]}{witness}-git{gitv}-v{ORACLE_VERSION}.json")
        if os.path.exists(cache) and not os.path.islink(cache):
            return json.load(open(cache))
        f = sync_facts(self.oracle(name), sync, tip, legacy)
        write_file(cache, json.dumps(f, indent=1))
        return f


def discard(paths):
    for path in paths:
        if os.path.lexists(path):
            os.remove(path)


def run_case(corpus, case, bin_cmd, judged, timeout, extra_env=None):
    v = Verdict(case)
    rundir = corpus.managed("runs", safe_name("case id", case["id"]), mkdir=True)
    verdict = os.path.join(rundir, "verdict.json")
    saved = [os.path.join(rundir, n) for n in ("stdout.json", "stderr.txt", "exit.txt")]
    gd, lock = corpus.managed("runs", case["id"], "checkout", ".git"), contextlib.nullcontext()
    f = case_facts(corpus, case, v)
    # A run that ends without a report must not leave the last one for --recheck.
    if bin_cmd is not None and f:
        lock, gd = corpus.checkout(case["repo"], f[MODES[case["mode"]]["head"]],
                                   corpus.managed("runs", case["id"], "checkout"), [verdict, *saved])
    elif bin_cmd is not None:
        discard([verdict, *saved])
    with lock:
        if f:
            judge_case(corpus, case, v, f, gd, saved, bin_cmd, judged, timeout, extra_env)
        write_file(verdict, json.dumps(v.as_dict(), indent=1))
    return v


def case_facts(corpus, case, v):
    """Git's facts for a case, or None and a failure when the case cannot run on them."""
    try:
        f = corpus.facts(case["repo"], case["sync"], case["tip"], case.get("legacy_sync"))
    except GitError as e:
        v.fail("unverified", str(e))
        return None
    pinned = case.get("pinned")
    if pinned and pinned != pin_summary(f):
        drift = [k for k in pinned if pinned[k] != pin_summary(f).get(k)]
        v.fail("fixture_drift", f"Git facts differ from the pinned case on {drift}")
        return None
    head = MODES[case["mode"]]["head"]
    if f[head] is None:
        v.fail("unverified", f"no {head} commit for this case")
        return None
    return f


def judge_case(corpus, case, v, f, gd, saved, bin_cmd, judged, timeout, extra_env):
    mode, rundir = MODES[case["mode"]], os.path.dirname(saved[0])
    argv = [*(bin_cmd or ["rebasebot"]), *mode["argv"](f)]
    if bin_cmd is None:
        # Recheck the report saved by the last run. Objects the CLI wrote stay in that run's checkout.
        if not corpus.owned(gd):
            v.fail("unverified", f"{gd} is not a checkout this work root created, so saved objects cannot be trusted")
            return
        if not all(map(os.path.exists, saved)):
            v.fail("unverified", f"no saved report in {rundir}")
            return
        p = subprocess.CompletedProcess(argv, int(open(saved[2]).read()), *(open(n, "rb").read() for n in saved[:2]))
    else:
        t0 = time.monotonic()
        try:
            p = subprocess.run(argv, cwd=os.path.dirname(gd), capture_output=True,
                               env=dict(corpus.env, **(extra_env or {})), timeout=timeout)
        except subprocess.TimeoutExpired:
            v.fail("timeout", f"{' '.join(argv)} ran longer than {timeout}s")
            return
        v.counts["seconds"] = round(time.monotonic() - t0, 1)
        for n, data in zip(saved, (p.stdout, p.stderr, str(p.returncode).encode())):
            write_file(n, data)
    try:
        rep = json.loads(p.stdout)
        if not isinstance(rep, dict):
            raise ValueError("not an object")
    except ValueError as e:
        v.fail("stdout", f"stdout is not one JSON object ({e}); exit {p.returncode}; "
                         f"stderr: {p.stderr.decode(errors='replace').strip()[-300:]}")
        return
    check_schema(v, rep, mode["kind"])
    check_exit(v, rep, p.returncode, case["mode"])
    exp_outcome = case.get("expect", {}).get("outcome")
    if exp_outcome and rep.get("outcome") != exp_outcome:
        v.fail("outcome", f"outcome {rep.get('outcome')!r}, case expects {exp_outcome!r}")
    # The oracle reads the original objects and whatever the CLI wrote, and writes only to itself.
    g = corpus.oracle(case["repo"], os.path.join(rundir, "oracle.git"), [os.path.join(gd, "objects")])
    try:
        if mode["kind"] == "audit":
            check_audit(v, g, f, rep, [j for j in judged if j["sync"] == case["sync"]])
        else:
            check_replay(v, g, f, rep)
    except (GitError, AttributeError, TypeError, KeyError, ValueError) as e:
        v.fail("unverified", f"checker could not verify the report: {type(e).__name__}: {e}")
    g.close()


def pin_key(case):
    """What a case's facts depend on. Cases that differ only in mode share the pinned block of the first."""
    return case["repo"], case["tip"], case["sync"], case.get("legacy_sync")


def load_cases(path, select):
    cases = json.load(open(path))
    for c in cases:
        safe_name("case id", c.get("id"))
        safe_name("repository", c.get("repo"))
        if c.get("mode") not in MODES or not all(OID.match(str(c.get(k))) for k in ("sync", "tip")) \
                or not OID.match(str(c.get("legacy_sync", "0" * 40))):
            raise SystemExit(f"case {c['id']}: mode must be one of {sorted(MODES)}, and sync, tip and any legacy_sync "
                             "full object IDs")
    pinned = {pin_key(c): c["pinned"] for c in reversed(cases) if "pinned" in c}
    for c in cases:
        if pin_key(c) in pinned:
            c.setdefault("pinned", pinned[pin_key(c)])
    if select:
        unknown = [s for s in select if not any(s == c["id"] or s in c.get("tags", []) for c in cases)]
        if unknown:
            raise SystemExit(f"no case in {path} matches {unknown}")
        cases = [c for c in cases if any(s == c["id"] or s in c.get("tags", []) for s in select)]
    if not cases:
        raise SystemExit(f"no case in {path}")
    return cases


def load_judged():
    rows = list(open(JUDGED))
    keys = rows[0].rstrip("\n").split("\t")
    return [dict(zip(keys, r.rstrip("\n").split("\t"))) for r in rows[1:]]


def cmd_run(args):
    corpus, judged = Corpus(args), load_judged()
    if bool(args.bin) == args.recheck:
        raise SystemExit("run needs exactly one of --bin or --recheck")
    bin_cmd = None if args.recheck else args.bin.split() if " " in args.bin else [os.path.abspath(args.bin)]
    cases = load_cases(args.cases, args.select)
    totals, failed = collections.Counter(), 0
    for case in cases:
        v = run_case(corpus, case, bin_cmd, judged, args.timeout)
        totals.update({k: n for k, n in v.counts.items() if k != "seconds"})
        failed += not v.ok
        c = v.counts
        print(f"{'PASS' if v.ok else 'FAIL'} {case['id']} ({case['mode']}) "
              f"picks={c['picks_checked'] or c['landed_checked']} "
              f"unmatched={sum(n for k, n in c.items() if 'unmatched' in k)} unverified={c['landed_unverified']} "
              f"unpaired={c['landed_unpaired']} {c['seconds']}s", flush=True)
        for code, msg in v.failures[:args.max_failures]:
            print(f"    {code}: {msg}")
        if len(v.failures) > args.max_failures:
            print(f"    ... {len(v.failures) - args.max_failures} more in {corpus.work}/runs/{case['id']}/verdict.json")
    unmatched = sum(n for k, n in totals.items() if "unmatched" in k)
    print(f"\n{len(cases) - failed}/{len(cases)} cases pass; unmatched={unmatched}; "
          + " ".join(f"{k}={n}" for k, n in sorted(totals.items()) if "unmatched" not in k))
    j = {(v_, g_): totals[f"judged_{v_}_{g_}"] for v_ in ("REAL_LOSS", "INTENDED", "BENIGN") for g_ in ("loss", "other", "none")}
    if any(j.values()):
        flagged = sum(j[v_, "loss"] for v_ in ("REAL_LOSS", "INTENDED", "BENIGN"))
        real = sum(j["REAL_LOSS", g_] for g_ in ("loss", "other", "none"))
        print(f"judged rows: REAL_LOSS with a loss flag {j['REAL_LOSS', 'loss']}/{real} "
              f"(another finding only {j['REAL_LOSS', 'other']}, nothing {j['REAL_LOSS', 'none']}, "
              f"wrong original {totals['judged_REAL_LOSS_wrong_original']}, "
              f"deleted text verified {totals['judged_REAL_LOSS_text_verified']}/{real}); "
              f"loss flags on judged rows {flagged}, of which REAL_LOSS {j['REAL_LOSS', 'loss']}, "
              f"INTENDED {j['INTENDED', 'loss']}, BENIGN {j['BENIGN', 'loss']}")
    return 1 if failed else 0


# Each control runs fakebot.py with one corruption against a pinned case. An empty set means the
# result is correct and must pass; otherwise the verdict must fail with at least these codes.
CONTROLS = [
    ("t3-clean", "none", set()),
    ("t3-clean", "swap", {"order"}),
    ("t3-clean", "drop-last", {"unmatched"}),
    ("t3-clean", "skip-parent", {"parent"}),
    ("t3-clean", "tree-lie", {"tree"}),
    ("t3-clean", "empty-lie", {"empty_claim"}),
    ("t3-clean", "head-lie", {"head"}),
    ("t3-clean", "wrong-onto", {"plan_inputs"}),
    ("t3-clean", "short-ids", {"ids"}),
    ("t3-clean", "noisy", {"stdout"}),
    ("t3-clean", "false-up-to-date", {"outcome"}),
    ("t3-clean", "dup-last", {"duplicate"}),
    ("t3-clean", "trailing-commit", {"head"}),
    ("t3-clean", "failed-no-flag", {"outcome"}),
    ("t3-resync", "none", set()),
    ("tls-sync", "none", set()),
    ("tls-sync", "xtheirs-clean", {"clean_claim", "outcome"}),
    ("tls-sync", "xtheirs-proposed", {"unflagged_loss", "outcome"}),
    ("tls-sync", "xtheirs-flagged", {"expected_pending"}),
    ("tls-sync", "ready-pending", {"outcome"}),
    ("tls-sync", "exit-zero", {"exit_code"}),
    ("tls-sync", "no-blocked-by", {"blocked_by"}),
    ("tls-replay", "none", set()),
    ("tls-replay", "xtheirs-clean", {"clean_claim", "preserve"}),
    ("tls-audit", "none", set()),
    ("tls-audit", "audit-miss-tls", {"judged_miss", "unflagged_loss"}),
    ("tls-audit", "audit-miss-tls-other-flag", {"judged_miss", "unflagged_loss"}),
    ("tls-audit", "audit-tls-wrong-text", {"judged_text"}),
    ("tls-audit", "audit-tls-resurrected", {"judged_miss", "unflagged_loss"}),
    ("tls-audit", "audit-judged-stale-original", {"pairing", "judged_original"}),
    ("tls-audit", "audit-drop-carry", {"unmatched"}),
    ("tls-audit", "audit-original-form", set()),
    ("tls-audit", "audit-bad-pairing", {"pairing"}),
    ("tls-audit", "audit-dropped-and-paired", {"pairing"}),
    ("tls-audit", "audit-landed-as-dropped", {"unmatched"}),
    ("tls-audit", "audit-wrong-source-old", {"plan_inputs"}),
    ("tls-audit", "audit-carry-swap", {"order"}),
    ("tls-audit", "audit-double-pairing", {"many_to_one"}),
    ("tls-audit", "audit-head-trailing", {"head"}),
    ("tls-audit", "audit-ready-flagged", {"outcome"}),
    ("tls-audit", "audit-tls-grouped", {"grouped", "judged_miss", "unflagged_loss"}),
    ("unpaired-audit", "none", set()),
    ("unpaired-audit", "audit-original-form", set()),
    ("unpaired-audit", "audit-wrong-twin", {"pairing"}),
    ("unpaired-audit", "audit-unlanded-note", {"inventory"}),
    ("unpaired-audit", "audit-unlanded-silent", {"inventory"}),
    ("unpaired-audit", "audit-unlanded-unlisted", {"inventory"}),
]


def safety_controls():
    """Each scenario plants a layout the runner must refuse, on a throwaway repository, and checks that the
    planted file survives. The last one proves an owned checkout is still replaced."""
    import tempfile, types
    tmp = tempfile.mkdtemp(prefix="replaycheck-safety-")
    src, outside = os.path.join(tmp, "src"), os.path.join(tmp, "outside")
    os.makedirs(outside)
    plant = os.path.join(outside, "keep")
    write_file(plant, "keep")
    env = dict(BASE_ENV, GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@invalid", GIT_COMMITTER_NAME="t",
               GIT_COMMITTER_EMAIL="t@invalid")
    for cmd in (["init", "-q", "-b", "main", src], ["-C", src, "commit", "-q", "--allow-empty", "-m", "c"]):
        subprocess.run(["git", *cmd], check=True, env=env, capture_output=True)
    head = subprocess.run(["git", "-C", src, "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
    os.makedirs(os.path.join(src, "sub"))

    def corpus(work, repo=src):
        return Corpus(types.SimpleNamespace(repo=[f"x={repo}"], repos_dir=None, work=work))

    def marked(name):
        work = os.path.join(tmp, name)
        corpus(work)
        return work

    def unrelated_checkout():
        work = marked("w1")
        os.makedirs(os.path.join(work, "checkouts", "x"))
        write_file(os.path.join(work, "checkouts", "x", "keep"), "keep")
        corpus(work).checkout("x", head)

    def foreign_repo_checkout():
        work = marked("w2")
        subprocess.run(["git", "init", "-q", os.path.join(work, "checkouts", "x")], check=True, env=env)
        write_file(os.path.join(work, "checkouts", "x", "keep"), "keep")
        corpus(work).checkout("x", head)

    def unmarked_work():
        work = os.path.join(tmp, "w3")
        os.makedirs(work)
        write_file(os.path.join(work, "keep"), "keep")
        corpus(work)

    def symlink_escape():
        work = marked("w4")
        os.symlink(outside, os.path.join(work, "checkouts"))
        corpus(work).checkout("x", head)

    def source_in_work():
        work = marked("w5")
        inner = os.path.join(work, "src")
        subprocess.run(["git", "init", "-q", inner], check=True, env=env)
        corpus(work, inner).path("x")

    def work_in_source():
        corpus(os.path.join(src, ".git", "replay")).path("x")

    def work_in_source_tree():
        corpus(os.path.join(src, "nested"))

    def plain_dir_source():
        corpus(marked("w6"), os.path.join(src, "sub")).path("x")

    def escaping_name():
        corpus(marked("w7")).checkout("../x", head)

    def owned_replace():
        work = marked("w8")
        corpus(work).checkout("x", head)[0].close()
        write_file(os.path.join(work, "checkouts", "x", "junk"), "junk")
        corpus(work).checkout("x", head)[0].close()
        if os.path.exists(os.path.join(work, "checkouts", "x", "junk")):
            raise AssertionError("a new checkout kept a file from the last one")

    keeps = [plant, os.path.join(tmp, "w1/checkouts/x/keep"), os.path.join(tmp, "w2/checkouts/x/keep"),
             os.path.join(tmp, "w3/keep")]
    bad = 0
    for fn in (unrelated_checkout, foreign_repo_checkout, unmarked_work, symlink_escape, source_in_work,
               work_in_source, work_in_source_tree, plain_dir_source, escaping_name, owned_replace):
        want = "PASS" if fn is owned_replace else "refused"
        try:
            fn()
            got = "PASS"
        except Unsafe:
            got = "refused"
        except Exception as e:  # noqa: BLE001 - any other error is a misbehaving control
            got = f"{type(e).__name__}: {e}"
        good = got == want
        bad += not good
        print(f"{'ok  ' if good else 'BAD '} safety      {fn.__name__:<22} want {want} got {got}", flush=True)
    lost = [k for k in keeps if not os.path.isfile(k)]
    # Nothing may be created in the source's work tree either.
    lost += [f"source gained {sorted(set(os.listdir(src)) - {'.git', 'sub'})}"] if sorted(os.listdir(src)) != [".git", "sub"] \
        or os.listdir(os.path.join(src, "sub")) else []
    if lost:
        bad += 1
        print(f"BAD  safety      planted files removed or source changed: {lost}")
    shutil.rmtree(tmp)
    return bad


# A legacy-sync witness is accepted only when the whole shape holds in Git. Each wrong witness below is a real
# merge from the same repository: the 1.23 legacy rebase PR, and the 1.24 PR's bridge instead of its landing.
WITNESS_CONTROLS = [
    ("kubernetes-autoscaler-7cf35a36de-audit", None),
    ("kubernetes-autoscaler-7cf35a36de-audit", "600d7db19763e312e033f5656351e6b0aaff0863"),
    ("kubernetes-autoscaler-7cf35a36de-audit", "6b8debb29520f219eb5d19ba5bc07825d7ed4173"),
    ("kubernetes-autoscaler-7cf35a36de-audit", "20ccf048933a37f07ad886f74981d35733e7f61e"),  # a root commit
    ("kubernetes-autoscaler-7cf35a36de-audit", "off-line copy"),
]


def off_line_copy(g, landing):
    """A merge with the landing's parents and tree that never landed on any branch."""
    ps = g.parents(landing)
    body = (f"tree {g.tree(landing)}\n" + "".join(f"parent {p}\n" for p in ps)
            + "author replaycheck <replaycheck@invalid> 0 +0000\ncommitter replaycheck <replaycheck@invalid> 0 +0000\n"
            + "\noff-line copy of the legacy landing\n")
    return g.run("hash-object", "-t", "commit", "-w", "--stdin", input=body.encode()).stdout.decode().strip()


def witness_controls(corpus, cases):
    bad = 0
    for cid, wrong in WITNESS_CONTROLS:
        c = cases[cid]
        try:
            if wrong == "off-line copy":
                wrong = off_line_copy(corpus.oracle(c["repo"]), c["legacy_sync"])
            f = (sync_facts(corpus.oracle(c["repo"]), c["sync"], c["tip"], wrong) if wrong
                 else corpus.facts(c["repo"], c["sync"], c["tip"], c["legacy_sync"]))
            got = "rebuilds dest" if f["plan_reproduces_dest"] else "does not rebuild dest"
        except GitError as e:
            got = f"refused ({str(e).split(': ', 1)[-1][:70]})"
        good = got == "rebuilds dest" if wrong is None else got != "rebuilds dest"
        bad += not good
        print(f"{'ok  ' if good else 'BAD '} witness     {(wrong or 'pinned')[:12]:<25} want "
              f"{'rebuilds dest' if wrong is None else 'refused'} got {got}", flush=True)
    return bad


def attribution_controls():
    """Line counts are (original's parent, original, landed parent, landed). A preexisting line that only the
    landed commit removed, (1,1,1,0), needs a finding of any kind. An upstream addition removed, (0,0,1,0),
    needs a lost-line flag, so an intent flag alone must fail. A file that upstream or the original renamed
    is one file under both names. A copy of a repeated line that goes, or that the original removed and comes
    back, needs a finding that quotes the line. A copy that moves needs none."""
    import tempfile
    tmp = tempfile.mkdtemp(prefix="replaycheck-attribution-")
    gd = os.path.join(tmp, "repo.git")
    env = dict(BASE_ENV, GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@invalid", GIT_AUTHOR_DATE="1000000000 +0000",
               GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@invalid", GIT_COMMITTER_DATE="1000000000 +0000")
    subprocess.run(["git", "init", "-q", "--bare", gd], check=True, env=env, capture_output=True)
    g = Git(gd, env)

    def commit(text, *parents, name="f.go"):
        """A commit of one file, or of none when text is None."""
        entry = ""
        if text is not None:
            blob = g.run("hash-object", "-w", "--stdin", input=text.encode()).stdout.decode().strip()
            entry = f"100644 blob {blob}\t{name}\n"
        tree = g.run("mktree", input=entry.encode()).stdout.decode().strip()
        return g.out("commit-tree", tree, *(a for p in parents for a in ("-p", p)), "-m", "c")

    base = commit("a\npre\nz\n")
    original = commit("a\npre\nmine\nz\n", base)
    parent = commit("a\npre\nup\nz\n", base)
    drop_pre = commit("a\nup\nmine\nz\n", parent)  # pre: (1,1,1,0)
    drop_up = commit("a\npre\nmine\nz\n", parent)  # up: (0,0,1,0)
    intent = [{"name": "intent-preserved", "result": "flag", "kind": "outside-original", "path": "f.go"}]
    lost = [{"name": "upstream-preserved", "result": "flag", "kind": "lost", "path": "f.go"}]
    deleted, gone = commit(None, base), commit(None, parent)
    moved = commit("a\npre\nz\n", base, name="g.go")  # upstream renamed f.go
    moved_up = commit("a\npre\nup\nz\n", base, name="g.go")
    renamed = commit("a\npre\nmine\nz\n", base, name="g.go")  # the original renamed f.go
    kept = commit("a\npre\nup\nmine\nz\n", parent, name="g.go")
    lost_up = commit("a\npre\nmine\nz\n", parent, name="g.go")
    at_new_name = [dict(lost[0], path="g.go")]
    twice = commit("a\nend\nb\nend\nz\n")
    edit = commit("a\nend\nb\nmine\nend\nz\n", twice)
    once = commit("a\nend\nb\nz\n", twice)  # the original removed a copy
    onto_twice = commit("a\nend\nup\nb\nend\nz\n", twice)
    copy_gone = commit("a\nup\nb\nmine\nend\nz\n", onto_twice)
    copy_moved = commit("a\nup\nend\nb\nmine\nend\nz\n", onto_twice)
    bad = 0
    for name, orig, onto, landed, checks, want in (
            ("preexisting-intent-flag", original, parent, drop_pre, intent, set()),
            ("preexisting-no-finding", original, parent, drop_pre, [], {"unreviewed_deletion"}),
            ("upstream-intent-flag", original, parent, drop_up, intent, {"unflagged_loss"}),
            ("upstream-lost-flag", original, parent, drop_up, lost, set()),
            ("deletion-follows-rename", deleted, moved, gone, [], set()),
            ("deletion-of-renamed-change", original, moved_up, gone, [], {"unflagged_loss", "unreviewed_deletion"}),
            ("rename-keeps-upstream", renamed, parent, kept, [], set()),
            ("rename-loses-upstream", renamed, parent, lost_up, [], {"unflagged_loss"}),
            ("rename-loss-at-new-name", renamed, parent, lost_up, at_new_name, set()),
            ("copy-gone-no-finding", edit, onto_twice, copy_gone, [], {"miscounted_copies"}),
            ("copy-gone-other-finding", edit, onto_twice, copy_gone, intent, {"miscounted_copies"}),
            ("copy-gone-quoted", edit, onto_twice, copy_gone, [dict(intent[0], lines=["end"])], set()),
            ("copy-moved", edit, onto_twice, copy_moved, [], set()),
            ("copy-back-no-finding", once, onto_twice, commit("a\nend\nup\nb\nmore\nend\nz\n", onto_twice), [],
             {"miscounted_copies"}),
            ("copy-removed", once, onto_twice, commit("a\nend\nup\nb\nz\n", onto_twice), [], set())):
        v = Verdict({"id": name})
        check_losses(v, name, line_counts(g, onto, landed, orig, g.changed(onto, landed)), checks)
        codes = {c for c, _ in v.failures}
        good = codes == want
        bad += not good
        print(f"{'ok  ' if good else 'BAD '} attribution {name:<25} want {sorted(want) or 'PASS'} got "
              f"{sorted(codes) or 'PASS'}", flush=True)
    g.close()
    shutil.rmtree(tmp)
    return bad


def throwaway_fork(tmp, name, extra="carry new"):
    """A fork whose last sync landed one of its two carries, lost the other and brought an extra commit.
    Returns its audit case."""
    src = os.path.join(tmp, name + ".git")
    env = dict(BASE_ENV, GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@invalid", GIT_AUTHOR_DATE="1000000000 +0000",
               GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@invalid", GIT_COMMITTER_DATE="1000000000 +0000")
    subprocess.run(["git", "init", "-q", "--bare", "-b", "main", src], check=True, env=env, capture_output=True)
    g = Git(src, env)

    def commit(subject, files, *parents):
        entries = ""
        for name in files.split():
            blob = g.run("hash-object", "-w", "--stdin", input=f"{name}\n".encode()).stdout.decode().strip()
            entries += f"100644 blob {blob}\t{name}\n"
        tree = g.run("mktree", input=entries.encode()).stdout.decode().strip()
        return g.out("commit-tree", tree, *(a for p in parents for a in ("-p", p)), "-m", subject)

    old = commit("upstream 0", "up0")
    mid = commit("upstream 1", "up0 up1", old)
    new = commit("upstream 2", "up0 up1 up2", mid)
    fork = commit("carry kept", "kept up0", old)
    first = commit("merge upstream/main into main", "up0 up1", fork, mid)
    kept = commit("carry kept", "kept up0 up1", first)
    dest = commit("Merge pull request 1", "kept lost up0 up1", fork, commit("carry lost", "kept lost up0 up1", kept))
    sync = commit("merge upstream/main into main", "up0 up1 up2", dest, new)
    kept = commit("carry kept", "kept up0 up1 up2", sync)
    new_carry = commit(extra, "kept new up0 up1 up2", kept)
    tip = commit("Merge pull request 2", "kept new up0 up1 up2", dest, new_carry)
    g.run("update-ref", "refs/heads/main", tip)
    return {"id": name + "-audit", "repo": name, "mode": "audit", "sync": sync, "tip": tip}


def runner_controls():
    """Runs the checker itself on a throwaway fork, so these controls need no corpus repository."""
    import tempfile, types
    tmp = tempfile.mkdtemp(prefix="replaycheck-runner-")
    case, twin, again = throwaway_fork(tmp, "fork"), throwaway_fork(tmp, "twin", "carry kept"), throwaway_fork(tmp, "again", "carry lost")
    args = types.SimpleNamespace(repo=[f"{c['repo']}={os.path.join(tmp, c['repo'])}.git" for c in (case, twin, again)],
                                 repos_dir=None, work=os.path.join(tmp, "work"))
    corpus = Corpus(args)
    bad = 0

    def report(name, want, got):
        nonlocal bad
        bad += got != want
        print(f"{'ok  ' if got == want else 'BAD '} runner      {name:<25} want {want} got {got}", flush=True)

    def run(bin_cmd, timeout=1200, mutation="none", **changed):
        v = run_case(corpus, dict(case, **changed), bin_cmd, [], timeout, {"FAKEBOT_MUTATION": mutation})
        return sorted({c for c, _ in v.failures}) or "PASS"

    fakebot = [sys.executable, os.path.join(HERE, "fakebot.py")]
    report("correct-audit", "PASS", run(fakebot))
    report("recheck-correct-audit", "PASS", run(None))
    for mutation in ("audit-unlanded-note", "audit-unlanded-silent", "audit-unlanded-unlisted", "audit-new-silent"):
        report(mutation, ["inventory"], run(fakebot, mutation=mutation))
    # The new commit has the subject and author of the kept carry, which the audit pairs with its own copy.
    report("audit-twin-flagged", "PASS", run(fakebot, mutation="audit-original-form", **twin))
    report("audit-twin-silent", ["inventory"], run(fakebot, mutation="audit-twin-silent", **twin))
    # It has those of the lost carry, which the second audit reports as Dropped.
    report("audit-again", "PASS", run(fakebot, **again))
    report("audit-dropped-silent", ["inventory"], run(fakebot, mutation="audit-dropped-silent", **again))
    for name, bin_cmd, changed, want in (
            ("hang", [sys.executable, "-c", "import time; time.sleep(60)"], {}, ["timeout"]),
            ("no-json", [sys.executable, "-c", "print('not json')"], {}, ["stdout"]),
            ("fixture-drift", fakebot, {"pinned": {"carries": []}}, ["fixture_drift"])):
        run(fakebot)  # leaves a correct report for the next run to replace
        report(name, want, run(bin_cmd, 1 if name == "hang" else 1200, **changed))
        report(name + "-verdict", "FAIL",
               json.load(open(os.path.join(corpus.work, "runs", case["id"], "verdict.json")))["verdict"])
        report(name + "-recheck", ["stdout"] if name == "no-json" else ["unverified"], run(None))
    run(fakebot)
    whole, corpus.env = corpus.env, dict(corpus.env, GIT_INDEX_FILE=os.path.join(tmp, "gone", "index"))
    try:
        got = run(fakebot)
    except subprocess.CalledProcessError:
        got = "error"
    corpus.env = whole
    report("no-checkout", "error", got)
    report("no-checkout-recheck", ["unverified"], run(None))

    def printed(cmd, **options):
        text = io.StringIO()
        with contextlib.redirect_stdout(text):
            try:
                cmd(types.SimpleNamespace(**vars(args), name="fork", **options))
            except (GitError, SystemExit) as e:
                return str(e)
        return text.getvalue()

    listed = printed(cmd_discover, tip="main", limit=9)
    report("discover-branch", True, f"\n{case['sync']}\t" in listed)
    entry = printed(cmd_pin, tip="main", sync=[case["sync"][:12]], modes="audit", tag=None, pin_pending=False)
    report("pin-branch-and-short-id", True, all(f'"{k}": "{case[k]}"' in entry for k in ("sync", "tip")))
    for repo in sorted({j["repo"] for j in load_judged()}):
        tagged = {c["sync"] for c in load_cases(CASES, [f"judged-{repo}"])}
        report("judged-" + repo, [], sorted({j["sync"] for j in load_judged() if j["repo"] == repo} - tagged))
    report("unknown-control", "no control matches ['audit-mis-tls']",
           printed(cmd_controls, select=["tls-audit", "audit-mis-tls"], cases=CASES, timeout=1200))
    report("unknown-case", f"no case in {CASES} matches ['tls-adit']",
           printed(cmd_pins, select=["aws-tls-audit", "tls-adit"], cases=CASES, update=False))
    report("discover-unknown-branch", f"'gone' is not a commit in {corpus.path('fork')}", printed(cmd_discover, tip="gone", limit=9))
    shutil.rmtree(tmp)
    return bad


def cmd_controls(args):
    """Prove the checker accepts a correct result and rejects each planted wrong one for the right reason."""
    groups = {"safety", "attribution", "runner", "witness"}
    unknown = sorted(set(args.select) - groups - {word for tag, mutation, _ in CONTROLS for word in (tag, mutation)})
    if unknown:
        raise SystemExit(f"no control matches {unknown}")
    bad = safety_controls() if not args.select or "safety" in args.select else 0
    bad += attribution_controls() if not args.select or "attribution" in args.select else 0
    bad += runner_controls() if not args.select or "runner" in args.select else 0
    if not args.select or "witness" in args.select:
        bad += witness_controls(Corpus(args), {c["id"]: c for c in load_cases(args.cases, None)})
    if args.select and set(args.select) <= groups:
        print(f"\n{'all controls behave' if not bad else f'{bad} controls misbehave'}")
        return 1 if bad else 0
    corpus, judged = Corpus(args), load_judged()
    by_tag = {}
    for c in load_cases(args.cases, None):
        for t in c.get("tags", []):
            by_tag.setdefault(t, c)
    for tag, mutation, want in CONTROLS:
        if args.select and tag not in args.select and mutation not in args.select:
            continue
        case = dict(by_tag[tag], id=f"control-{tag}-{mutation}")
        v = run_case(corpus, case, [sys.executable, os.path.join(HERE, "fakebot.py")], judged, args.timeout,
                     {"FAKEBOT_MUTATION": mutation})
        codes = {c for c, _ in v.failures}
        good = (v.ok and not want) or (not v.ok and want and want <= codes)
        bad += not good
        print(f"{'ok  ' if good else 'BAD '} {tag:<14} {mutation:<30} want {sorted(want) or 'PASS'} got "
              f"{sorted(codes) or 'PASS'}", flush=True)
        if not good:
            for code, msg in v.failures[:4]:
                print(f"       {code}: {msg}")
    print(f"\n{'all controls behave' if not bad else f'{bad} controls misbehave'}")
    return 1 if bad else 0


def cmd_pins(args):
    """Recompute Git's facts for every selected case and report, or with --update rewrite, pinned blocks that drift."""
    corpus = Corpus(args)
    drifted, pinned = 0, {}
    for c in load_cases(args.cases, args.select):
        f = corpus.facts(c["repo"], c["sync"], c["tip"], c.get("legacy_sync"))
        now = pin_summary(f)
        diff = [k for k in now if c.get("pinned", {}).get(k) != now[k]]
        warn = [] if f["plan_reproduces_dest"] else ["plan does not rebuild dest"]
        warn += [f"{len(f['merges_with_own_changes'])} merges with own changes"] if f["merges_with_own_changes"] else []
        print(f"{'DRIFT' if diff else 'same '} {c['id']} carries={len(f['carries'])} landed={len(f['landed'])} "
              f"{' '.join(diff)} {'; '.join(warn)}", flush=True)
        drifted += bool(diff)
        pinned[pin_key(c)] = now
    if args.update:
        all_cases, written = json.load(open(args.cases)), set()
        for c in all_cases:
            key = pin_key(c)
            if key in written:
                c.pop("pinned", None)
            elif key in pinned:
                c["pinned"] = pinned[key]
                written.add(key)
        json.dump(all_cases, open(args.cases, "w"), indent=1)
        open(args.cases, "a").write("\n")
    return 1 if drifted and not args.update else 0


def cmd_discover(args):
    """List synthetic sync merges on a tip with the facts that decide whether they make a good case."""
    corpus = Corpus(args)
    g = corpus.oracle(args.name)
    tip = corpus.commit(args.name, args.tip)
    rows = [l.split() for l in g.lines("log", "--merges", "--first-parent", "--format=%H %T %P", tip)]
    merges = [r[0] for r in rows if len(r) == 4 and g.tree(r[3]) == r[1]]
    syncs = []
    for m in merges:  # landing merges bring the synthetic merge in through their second parent
        p2 = g.parents(m)[1]
        for s in g.lines("log", "--merges", "--format=%H %T %P", p2, f"^{g.parents(m)[0]}"):
            h, t, *ps = s.split()
            if len(ps) == 2 and g.tree(ps[1]) == t and not g.is_ancestor(ps[0], ps[1]):
                syncs.append(h)
    print("sync\tdate\tcarries\tconflicted\treproduces\tequals_landed\town_change_merges\tgaps\tsubject")
    for s in syncs[:args.limit]:
        try:
            f = corpus.facts(args.name, s, tip)
        except GitError as e:
            print(f"{s}\terror: {e}", flush=True)
            continue
        print("\t".join(map(str, [s, g.out("show", "-s", "--format=%cs", s), len(f["carries"]),
                                  sum(not x["clean"] for x in f["fresh"]), f["plan_reproduces_dest"],
                                  f["fresh_equals_landed"], len(f["merges_with_own_changes"]), len(f["plan_gaps"]),
                                  g.out("show", "-s", "--format=%s", s)[:60]])), flush=True)


def cmd_pin(args):
    """Print case entries for the given syncs with their pinned facts, ready to add to cases.json."""
    corpus = Corpus(args)
    out, tip = [], corpus.commit(args.name, args.tip)
    for sync in [corpus.commit(args.name, s) for s in args.sync]:
        f = corpus.facts(args.name, sync, tip)
        for i, mode in enumerate(args.modes.split(",")):
            case = {"id": f"{args.name}-{sync[:10]}-{mode}", "repo": args.name, "mode": mode,
                    "sync": sync, "tip": f["tip"], "tags": args.tag or [], "expect": {}}
            if mode == "sync" and corpus.oracle(args.name).is_ancestor(f["onto"], f["dest"]):
                case["expect"]["outcome"] = "up-to-date"
            elif mode != "audit":
                case["expect"]["outcome"] = "ready" if f["fresh_clean"] else "needs-resolver"
                if f["fresh_clean"] and f["fresh_equals_landed"]:
                    case["expect"]["final_equals_landed"] = True
                # Pin the first content conflict only: every side has the file, so no built-in rule settles it.
                g = corpus.oracle(args.name)
                pend = {s["carry"]: [p for p in s["conflicts"] if all(g.blob(t, p) is not None for t in
                                                                      (f"{s['carry']}^", s["parent_tree"], s["carry"]))]
                        for s in f["fresh"] if not s["clean"]}
                pend = {c: ps for c, ps in pend.items() if ps}
                if pend and args.pin_pending:
                    case["expect"]["pending"] = dict(list(pend.items())[:1])
            if i == 0:  # load_cases shares it with the other modes
                case["pinned"] = pin_summary(f)
            out.append(case)
    json.dump(out, sys.stdout, indent=1)
    print()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--repos-dir", help="directory holding the corpus repositories (NAME or NAME.git)")
    ap.add_argument("--repo", action="append", metavar="NAME=PATH", help="location of one corpus repository")
    ap.add_argument("--work", default=".scratch/replay-corpus", help="scratch directory (default: %(default)s)")
    ap.add_argument("--cases", default=CASES)
    sub = ap.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("run", help="drive the CLI over pinned cases and check every result")
    r.add_argument("--bin", help="rebasebot binary, or a quoted command line")
    r.add_argument("--recheck", action="store_true", help="verify the reports saved by the last run instead of running a CLI")
    r.add_argument("--timeout", type=int, default=1200)
    r.add_argument("--max-failures", type=int, default=6)
    r.add_argument("select", nargs="*", help="case ids or tags (default: all)")
    r.set_defaults(fn=cmd_run)
    c = sub.add_parser("controls", help="run fakebot.py corruptions and check each is caught")
    c.add_argument("--timeout", type=int, default=1200)
    c.add_argument("select", nargs="*", help="control tags or mutations (default: all)")
    c.set_defaults(fn=cmd_controls)
    q = sub.add_parser("pins", help="recompute every case's Git facts and report drift from its pinned block")
    q.add_argument("--update", action="store_true", help="rewrite drifted pinned blocks")
    q.add_argument("select", nargs="*")
    q.set_defaults(fn=cmd_pins)
    d = sub.add_parser("discover", help="list a repository's sync merges with case-selection facts")
    d.add_argument("name")
    d.add_argument("--tip", required=True)
    d.add_argument("--limit", type=int, default=20)
    d.set_defaults(fn=cmd_discover)
    p = sub.add_parser("pin", help="emit cases.json entries for chosen syncs")
    p.add_argument("name")
    p.add_argument("--tip", required=True)
    p.add_argument("--modes", default="sync")
    p.add_argument("--tag", action="append")
    p.add_argument("--pin-pending", action="store_true")
    p.add_argument("sync", nargs="+")
    p.set_defaults(fn=cmd_pin)
    args = ap.parse_args()
    try:
        sys.exit(args.fn(args))
    except Unsafe as e:
        sys.exit(f"replaycheck: {e}")


if __name__ == "__main__":
    main()
