#!/usr/bin/env python3
"""Stand-in rebasebot for the checker's own controls.

Implements `sync --onto`, `replay --sync` and `audit --sync` well enough to emit a correct report, then
applies the corruption named by FAKEBOT_MUTATION so the checker can prove it rejects each wrong result.
"""
import collections
import json
import os
import subprocess
import sys

MUTATION = os.environ.get("FAKEBOT_MUTATION", "none")
EXIT = {"ready": 0, "up-to-date": 0, "needs-resolver": 2, "verification-failed": 3, "error": 1}


def git(*args, ok=(0,)):
    r = subprocess.run(["git", *args], capture_output=True)
    if r.returncode not in ok:
        sys.stderr.write(r.stderr.decode())
        sys.exit(1)
    return r


def out(*args):
    return git(*args).stdout.decode().strip()


def lines(*args):
    return out(*args).split()


def is_anc(a, b):
    return git("merge-base", "--is-ancestor", a, b, ok=(0, 1)).returncode == 0


def previous_sync(dest, onto):
    cands = []
    for row in out("log", "--merges", "--format=%H %T %P", f"^{onto}", dest).splitlines():
        h, t, *ps = row.split()
        if len(ps) == 2 and out("rev-parse", f"{ps[1]}^{{tree}}") == t and is_anc(ps[1], onto) and not is_anc(ps[0], onto):
            cands.append(h)
    return lines("merge-base", "--independent", *cands)[0]


def carries(dest, onto):
    """The previous sync PR's carries, then each first-parent commit's own, topo within each."""
    prev = previous_sync(dest, onto)
    cut = [f"^{prev}^1", f"^{prev}^2"]
    topo = lambda *revs: lines("rev-list", "--reverse", "--topo-order", "--no-merges", *revs, *cut)
    spine = lines("rev-list", "--reverse", "--first-parent", dest, *cut)
    landing = next(f for f in spine if is_anc(prev, f) and not is_anc(prev, f"{f}^1"))
    order = topo(f"{landing}^2", f"^{prev}")
    for f in spine:
        order += topo(f, f"^{f}^1")
    return prev, list(dict.fromkeys(order))


def commit(tree, parents, like=None, msg="rebasebot: sync"):
    env = dict(os.environ)
    if like:
        a = out("show", "-s", "--format=%an%x00%ae%x00%ad", "--date=raw", like).split("\0")
        env.update(GIT_AUTHOR_NAME=a[0], GIT_AUTHOR_EMAIL=a[1], GIT_AUTHOR_DATE=a[2])
        msg = out("show", "-s", "--format=%B", like)
    args = ["git", "commit-tree", tree, *[x for p in parents for x in ("-p", p)], "-m", msg]
    return subprocess.run(args, capture_output=True, env=env, check=True).stdout.decode().strip()


def pick(c, parent, strategy=()):
    r = git("merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", *strategy,
            f"--merge-base={c}^", parent, c, ok=(0, 1))
    parts = r.stdout.decode().split("\0")
    return r.returncode == 0, parts[0], sorted({p for p in parts[1:] if p})


BATCH = None


def copies(spec):
    """How often each line stands in one file."""
    global BATCH
    if BATCH is None:
        BATCH = subprocess.Popen(["git", "cat-file", "--batch"], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    BATCH.stdin.write(spec.encode() + b"\n")
    BATCH.stdin.flush()
    head = BATCH.stdout.readline().split()
    if len(head) != 3:
        return collections.Counter()
    data = BATCH.stdout.read(int(head[2]))
    BATCH.stdout.read(1)
    return collections.Counter(l for l in data.split(b"\n") if l.strip() and head[1] == b"blob")


def textset(spec):
    return set(copies(spec))


def replay(dest, onto):
    source_old_merge, cs = carries(dest, onto)
    if MUTATION == "swap":
        cs[0], cs[1] = cs[1], cs[0]
    base = commit(out("rev-parse", f"{onto}^{{tree}}"), [dest, onto])
    prev, results, pending = base, [], {}
    for i, c in enumerate(cs):
        parent = base if MUTATION == "skip-parent" and i == 1 else prev
        clean, tree, conflicts = pick(c, parent)
        r = {"carry": {"sha": c, "subject": out("show", "-s", "--format=%s", c)}, "outcome": "Clean",
             "conflicts": [], "blocked_by": [], "checks": []}
        touched = set(lines("diff-tree", "-r", "--no-renames", "--name-only", f"{c}^", c))
        r["blocked_by"] = [k for k, paths in pending.items() if touched & paths]
        if not clean:
            if MUTATION.startswith("xtheirs"):
                _, tree, _ = pick(c, parent, ("-Xtheirs",))
                r["outcome"] = "Clean" if MUTATION == "xtheirs-clean" else "Proposed"
                if MUTATION == "xtheirs-flagged":
                    r["checks"] = [{"name": "upstream-preserved", "result": "flag", "kind": "lost", "evidence": "proposal", "path": p}
                                   for p in conflicts]
            else:
                r["outcome"], r["conflicts"] = "Pending", [{"path": p} for p in conflicts]
                pending[c] = set(conflicts)
        if MUTATION == "empty-lie" and i == 0:
            r["outcome"] = "Empty"
            results.append(r)
            continue
        prev = commit(tree, [parent], like=c)
        r["replayed_sha"], r["final_tree"] = prev, tree
        results.append(r)
    if MUTATION == "drop-last":
        cs, results = cs[:-1], results[:-1]
        prev = results[-1]["replayed_sha"]
    if MUTATION == "tree-lie":
        results[-1]["final_tree"] = out("rev-parse", f"{onto}^{{tree}}")
    if MUTATION == "no-blocked-by":
        for r in results:
            r["blocked_by"] = []
    if MUTATION == "dup-last":
        results.append(dict(results[-1]))
    head = prev
    if MUTATION == "trailing-commit":
        head = commit(out("rev-parse", f"{prev}^{{tree}}"), [prev], msg="unreported")
    flagged = any(c["result"] in ("flag", "fail") for r in results for c in r["checks"])
    outcome = "needs-resolver" if pending or flagged else "ready"
    if MUTATION in ("xtheirs-clean", "xtheirs-proposed", "ready-pending"):
        outcome = "ready"
    if MUTATION == "failed-no-flag":
        outcome = "verification-failed"
    final_tree = out("rev-parse", f"{prev}^{{tree}}")
    return {
        "version": 1, "outcome": outcome,
        "plan": {"source_old": out("rev-parse", f"{source_old_merge}^2"),
                 "source_new": dest if MUTATION == "wrong-onto" else onto, "dest_tip": dest,
                 "carries": [{"sha": c, "subject": out("show", "-s", "--format=%s", c)} for c in cs]},
        "results": results, "head": dest if MUTATION == "head-lie" else head,
        "final_tree": final_tree, "final_checks": [],
    }


def audit(sync):
    dest, onto = lines("show", "-s", "--format=%P", sync)
    prev_sync, cs = carries(dest, onto)
    tip = out("rev-parse", "HEAD")
    landing = next(f for f in lines("rev-list", "--reverse", "--first-parent", "--merges", tip, f"^{sync}")
                   if is_anc(sync, f + "^2") and not is_anc(sync, f + "^1"))
    landed = lines("rev-list", "--reverse", "--topo-order", "--no-merges", f"{landing}^2", f"^{sync}")
    key = lambda c: out("show", "-s", "--format=%s%x00%ae", c)
    originals = {}
    for c in cs:
        originals.setdefault(key(c), []).append(c)
    results = []
    for L in landed:
        checks = []
        # Like the real CLI, flag a commit with no partner: a landed one here, an original below.
        missed = MUTATION == "audit-dropped-silent" and L == landed[-1]
        orig = originals[key(L)].pop(0) if originals.get(key(L)) and not missed else None
        if not orig and MUTATION not in ("audit-new-silent", "audit-twin-silent", "audit-dropped-silent"):
            checks.append({"name": "inventory", "result": "flag", "evidence": "replays no original"})
        for p in lines("diff-tree", "-r", "--no-renames", "--name-only", f"{L}^", L):
            deleted = (textset(f"{orig}^:{p}") - textset(f"{orig}:{p}")) if orig else set()
            lost = textset(f"{L}^:{p}") - textset(f"{L}:{p}") - deleted
            tls = p == "pkg/providers/v1/aws.go"
            if lost and not (MUTATION in ("audit-miss-tls", "audit-miss-tls-other-flag") and tls):
                checks.append({"name": "upstream-preserved", "result": "flag", "kind": "lost", "path": p,
                               "lines": [line.decode(errors="replace") for line in sorted(lost)],
                               "evidence": f"{len(lost)} upstream lines missing"})
                if MUTATION == "audit-tls-wrong-text" and tls:
                    checks[-1]["lines"] = ["unrelated line in the same file"]
                # The CLI saw only resurrected lines on aws.go, never the TLS loss itself.
                if MUTATION == "audit-tls-resurrected" and tls:
                    checks[-1].update(kind="resurrected", evidence=f"{len(lost)} deleted upstream lines back in the result")
                # The lost helper is counted among vendored files whose module moved.
                if MUTATION == "audit-tls-grouped" and tls:
                    checks[-1] = {"name": "vendored-modules", "result": "flag", "paths": [p], "evidence": "1 finding in 1 file"}
            before, after = copies(f"{L}^:{p}"), copies(f"{L}:{p}")
            base, own = (copies(f"{orig}^:{p}"), copies(f"{orig}:{p}")) if orig else (before, before)
            fewer = [l for l in sorted(before) if 0 < after[l] < before[l] and base[l] <= own[l]]
            if fewer:
                checks.append({"name": "intent-preserved", "result": "flag", "kind": "outside-original", "path": p,
                               "lines": [l.decode(errors="replace") for l in fewer],
                               "evidence": f"{len(fewer)} repeated lines have fewer copies"})
            if MUTATION == "audit-miss-tls-other-flag" and tls:
                checks.append({"name": "no-new-markers", "result": "fail", "path": p, "evidence": "unrelated finding"})
        r = {"carry": {"sha": L, "subject": out("show", "-s", "--format=%s", L)}, "outcome": "Clean",
             "final_tree": out("rev-parse", f"{L}^{{tree}}"), "conflicts": [], "blocked_by": [], "checks": checks}
        if MUTATION in ("audit-original-form", "audit-bad-pairing", "audit-dropped-and-paired",
                        "audit-landed-as-dropped", "audit-double-pairing", "audit-wrong-twin",
                        "audit-twin-silent") and orig:
            named = cs[0] if MUTATION == "audit-bad-pairing" and orig != cs[0] else orig
            r["carry"]["sha"], r["replayed_sha"] = named, L
        results.append(r)
    # List originals that did not land as Dropped.
    unlanded = [c for c in cs if c not in landed and c in sum(originals.values(), [])]
    if MUTATION == "audit-dropped-and-paired":
        r = next(r for r in results if r.get("replayed_sha"))
        unlanded.append(r["carry"]["sha"])
    if MUTATION == "audit-drop-carry":
        results = results[1:]
    if MUTATION == "audit-judged-stale-original":
        # Pair the TLS landed commit with an older copy of its original: same subject and author, other SHA.
        tls = next(r for r in results if any(c.get("path") == "pkg/providers/v1/aws.go" for c in r["checks"]))
        L = tls["carry"]["sha"]
        stale = next(c for c, k in (x.split("\x01", 1) for x in out("log", "--no-merges", "--format=%H%x01%s%x00%ae",
                                                                     f"{prev_sync}^1").splitlines())
                     if k == key(L) and c not in cs)
        tls["carry"]["sha"], tls["replayed_sha"] = stale, L
    if MUTATION == "audit-double-pairing":
        paired = [r for r in results if r.get("replayed_sha")]
        paired[1]["carry"] = dict(paired[0]["carry"])
    if MUTATION == "audit-wrong-twin":
        # Swap the originals of two landed commits that share a subject and author but not an author date.
        one, two = next(([a, b] for a in results for b in results if a["carry"]["sha"] != b["carry"]["sha"]
                         and a.get("replayed_sha") and b.get("replayed_sha")
                         and key(a["carry"]["sha"]) == key(b["carry"]["sha"])))
        one["carry"], two["carry"] = two["carry"], one["carry"]
    if MUTATION == "audit-landed-as-dropped":
        unlanded.append(next(r for r in results if r.get("replayed_sha"))["carry"]["sha"])
        results = [r for r in results if r["carry"]["sha"] != unlanded[-1]]
    results += [{"carry": {"sha": c, "subject": out("show", "-s", "--format=%s", c)}, "outcome": "Dropped",
                 "conflicts": [], "blocked_by": [],
                 "checks": [{"name": "inventory", "result": "flag", "evidence": "did not land"}]} for c in unlanded]
    # Note an original that is missing instead of asking about it.
    if MUTATION == "audit-unlanded-note":
        results[-1]["checks"] = [{"name": "inventory", "result": "note", "evidence": "its changes are accounted for"}]
    if MUTATION == "audit-unlanded-silent":
        results[-1]["checks"] = []
    if MUTATION == "audit-unlanded-unlisted":
        results.pop()
    flagged = any(c["result"] != "note" for r in results for c in r["checks"])
    if MUTATION == "audit-carry-swap":
        cs = [cs[1], cs[0], *cs[2:]]
    head = tip if MUTATION == "audit-head-trailing" else landed[-1]
    outcome = "verification-failed" if flagged and MUTATION != "audit-ready-flagged" else "ready"
    return {"version": 1, "outcome": outcome,
            "plan": {"source_old": onto if MUTATION == "audit-wrong-source-old" else out("rev-parse", f"{prev_sync}^2"),
                     "source_new": onto, "dest_tip": dest,
                     "carries": [{"sha": c, "subject": ""} for c in cs]},
            "results": results, "head": head, "final_tree": out("rev-parse", f"{head}^{{tree}}"), "final_checks": []}


def main(argv):
    cmd = argv[0]
    if cmd == "sync" and is_anc(argv[argv.index("--onto") + 1], "HEAD"):
        dest = out("rev-parse", "HEAD")
        rep = {"version": 1, "outcome": "up-to-date", "results": [], "head": "", "final_tree": "", "final_checks": [],
               "plan": {"source_old": "", "source_new": argv[argv.index("--onto") + 1], "dest_tip": dest, "carries": []}}
    elif cmd == "sync":
        rep = replay(out("rev-parse", "HEAD"), argv[argv.index("--onto") + 1])
    elif cmd == "replay":
        rep = replay(*lines("show", "-s", "--format=%P", argv[argv.index("--sync") + 1]))
    elif cmd == "audit":
        rep = audit(argv[argv.index("--sync") + 1])
    else:
        sys.exit(1)
    if MUTATION == "false-up-to-date":
        rep.update(outcome="up-to-date", results=[], head="", final_tree="")
        rep["plan"].update(carries=[], source_old="")
    if MUTATION == "short-ids":
        for r in rep["results"]:
            if r.get("replayed_sha"):
                r["replayed_sha"] = r["replayed_sha"][:12]
    if MUTATION == "noisy":
        print("replaying carries...")
    print(json.dumps(rep, indent=1))
    code = EXIT[rep["outcome"]]
    if cmd == "audit" or (cmd == "sync" and "--exit-code" not in argv):
        code = 0 if code != 1 else 1
    return 0 if MUTATION == "exit-zero" else code


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
