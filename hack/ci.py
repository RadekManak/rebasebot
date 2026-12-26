"""Select a check profile and historical coverage for a GitHub Actions run."""

import os
import subprocess
import sys
import unittest

DOCS = {"README.md", "AGENTS.md", "ARCHITECTURE.md", "LICENSE",
        "docs/work-log.tsv", "hack/replay-corpus/README.md"}
DEEP = ("cmd/", "internal/", ".github/", ".golangci.", "hack/budget",
        "hack/testreport/", "hack/ci.py", "hack/check.sh", "hack/lint.sh",
        "architecture_test.go", "go.mod", "go.sum")
HISTORY = ("cmd/rebasebot/", "internal/engine/", "internal/git/",
           "internal/pathmatch/", "internal/plan/", "internal/policy/",
           "internal/replay/", "internal/report/", "internal/verify/",
           "hack/replay-corpus/", "hack/check.sh", "hack/ci.py",
           ".github/workflows/", "go.mod", "go.sum")


def classify(event, paths):
    if event in ("schedule", "workflow_dispatch") or not paths:
        return "deep", True
    code = [p for p in paths
            if p not in DOCS and not (p.startswith("docs/") and p.endswith(".md"))]
    if not code:
        return "quick", False
    profile = "deep" if any(p.startswith(DEEP) for p in code) else "full"
    return profile, any(p.startswith(HISTORY) for p in code)


def plan():
    event = os.environ["GITHUB_EVENT_NAME"]
    # A PR runs on the synthetic merge commit. Its first parent is the
    # target that actually participated in this merge.
    base = {"push": os.getenv("BEFORE"), "merge_group": os.getenv("QUEUE_BASE")}.get(event, "HEAD^1")
    if not base:
        sys.exit("missing base commit")
    new_branch = base == "0" * 40
    if new_branch:
        base = "HEAD^1"
    sha = subprocess.check_output(
        ["git", "rev-parse", "--verify", "--end-of-options", base + "^{commit}"],
        text=True).strip()
    diff = subprocess.check_output(
        ["git", "diff", "-z", "--no-renames", "--name-only", sha, "HEAD", "--"])
    paths = os.fsdecode(diff).split("\0")[:-1]
    profile, history = classify(event, [] if new_branch else paths)
    print(f"base={sha}")
    print(f"profile={profile}")
    print(f"history={str(history).lower()}")


class ProfileTests(unittest.TestCase):
    def test_paths(self):
        for paths, profile, history in [
            (["docs/guide.md", "ARCHITECTURE.md"], "quick", False),
            (["docs/tool.go"], "full", False),
            (["packaging/Containerfile"], "full", False),
            (["hack/replay-corpus/cases.json"], "full", True),
            (["hack/testreport/main.go"], "deep", False),
            (["internal/forge/github/send.go"], "deep", False),
            (["internal/verify/verify.go", "docs/note.md"], "deep", True),
            ([".github/workflows/quality.yml"], "deep", True),
            ([], "deep", True),
        ]:
            with self.subTest(paths=paths):
                self.assertEqual(classify("pull_request", paths), (profile, history))

    def test_periodic(self):
        for event in ("schedule", "workflow_dispatch"):
            self.assertEqual(classify(event, ["README.md"]), ("deep", True))


if __name__ == "__main__":
    if sys.argv[1:] == ["plan"]:
        plan()
    else:
        unittest.main()
