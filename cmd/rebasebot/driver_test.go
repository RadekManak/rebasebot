package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// catalogMerge is a flat JSON catalog merge driver in the shape of
// t3code's catalog-merge.mjs: it merges key by key and exits 1 when both
// sides changed one key differently. The merging lives in a sibling
// module, so the driver also imports code from the destination.
const catalogMerge = `import json, sys
from catalog_lib import merge

def load(p):
    with open(p) as f:
        s = f.read()
    return json.loads(s) if s.strip() else {}

base, ours, theirs, path = sys.argv[1:5]
out, conflicts = merge(load(base), load(ours), load(theirs))
if conflicts:
    print("%s: both sides changed %s" % (path, ", ".join(conflicts)), file=sys.stderr)
    sys.exit(1)
with open(ours, "w") as f:
    json.dump(out, f, indent=2, sort_keys=True)
    f.write("\n")
`

const catalogLib = `def merge(base, ours, theirs):
    out = dict(ours)
    conflicts = []
    for k in sorted(set(base) | set(ours) | set(theirs)):
        b, o, t = base.get(k), ours.get(k), theirs.get(k)
        if o == t or t == b:
            continue
        if o == b:
            if t is None:
                out.pop(k, None)
            else:
                out[k] = t
            continue
        conflicts.append(k)
    return out, conflicts
`

const catalogPolicy = `rules:
  - paths: ["i18n/*.json"]
    as: driver
    driver: python3 hack/catalog-merge.py %O %A %B %P
`

// catalog renders a flat catalog as the driver writes it.
func catalog(kv ...string) string {
	var ls []string
	for i := 0; i+1 < len(kv); i += 2 {
		ls = append(ls, `  "`+kv[i]+`": "`+kv[i+1]+`"`)
	}
	return "{\n" + strings.Join(ls, ",\n") + "\n}\n"
}

var (
	catalogBase = catalog("a", "A", "m", "M", "z", "Z")
	catalogUp   = catalog("a", "A", "b", "B", "m", "M", "z", "Z")
	catalogFork = catalog("a", "A", "c", "C", "m", "M", "z", "Z")
)

// driverFork commits the policy, the catalog driver and extra files in a
// shared base, then a carry and an upstream commit that change path.
func driverFork(t *testing.T, policy string, extra map[string]string, path, base, upstream, carry string, carryExtra map[string]string) (*repo, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	files := map[string]string{".rebasebot.yaml": policy, "hack/catalog-merge.py": catalogMerge, "hack/catalog_lib.py": catalogLib, path: base}
	for p, c := range extra {
		files[p] = c
	}
	r := newRepo(t)
	r.commit("base", files)
	r.git("branch", "upstream")
	change := map[string]string{path: carry}
	for p, c := range carryExtra {
		change[p] = c
	}
	sha := r.commit("Change "+path+" for the fork", change)
	r.git("checkout", "-q", "upstream")
	r.commit("Change "+path+" upstream", map[string]string{path: upstream})
	r.git("checkout", "-q", "main")
	return r, sha
}

// Both sides add a key at the same place, Git conflicts, and the driver
// merges the catalog. Git's merge is kept for comparison and every check
// passes.
func TestDriverMergesAFlatCatalog(t *testing.T) {
	tmp := isolate(t)
	r, carry := driverFork(t, catalogPolicy, nil, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule {
		t.Fatalf("exit %d %s %s result %s %+v %+v", code, rep.Outcome, rep.Reason, res.Outcome, res.Rules, failing(rep))
	}
	if got := r.blob(res.ReplayedSHA, "i18n/en.json"); got != catalog("a", "A", "b", "B", "c", "C", "m", "M", "z", "Z") {
		t.Fatalf("merged catalog %q", got)
	}
	if res.GitTree == "" || res.GitTree == res.FinalTree || !strings.Contains(r.blob(res.GitTree, "i18n/en.json"), "<<<<<<<") {
		t.Fatalf("Git's own merge was not kept: git_tree %s final %s", res.GitTree, res.FinalTree)
	}
	if len(res.Rules) != 1 || !res.Rules[0].Applied || res.Rules[0].Rule != "driver" || res.Rules[0].Line != 2 ||
		!strings.Contains(res.Rules[0].Evidence, "merged by the driver python3 hack/catalog-merge.py %O %A %B %P from the destination") {
		t.Fatalf("rules %+v", res.Rules)
	}
	for _, name := range []string{"no-new-markers", "upstream-preserved", "intent-preserved"} {
		if cs := checksNamed(res.Checks, name); len(cs) == 0 || cs[0].Result != report.Pass {
			t.Errorf("%s did not check the driver's result: %+v", name, res.Checks)
		}
	}
	if len(rep.Inputs.Policy.Scripts) != 1 || rep.Inputs.Policy.Scripts[0].Path != "hack/catalog-merge.py" {
		t.Fatalf("the driver's script is not pinned: %+v", rep.Inputs.Policy.Scripts)
	}
	assertEmptyDir(t, tmp)
	if out := r.cli("plan", "--onto", "upstream", "--explain"); !strings.Contains(out.stdout, "1. line 2: i18n/*.json as driver (python3 hack/catalog-merge.py %O %A %B %P)") {
		t.Fatalf("plan --explain does not show the driver:\n%s", out.stdout)
	}
	if out := r.cli("report"); !strings.Contains(out.stdout, "rule driver (line 2) on i18n/en.json: merged by the driver") {
		t.Fatalf("report text does not show the driver:\n%s", out.stdout)
	}
}

// When both sides change one key, the driver exits 1: the carry stays
// pending with Git's markers and the driver's reason.
func TestDriverThatDeclinesLeavesTheConflict(t *testing.T) {
	isolate(t)
	r, carry := driverFork(t, catalogPolicy, nil, "i18n/en.json", catalogBase,
		catalog("a", "A", "m", "M-upstream", "z", "Z"), catalog("a", "A", "m", "M-fork", "z", "Z"), nil)
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || rep.Outcome != report.NeedsResolver || res.Outcome != report.Pending {
		t.Fatalf("exit %d %s result %s", code, rep.Outcome, res.Outcome)
	}
	if len(res.Rules) != 1 || res.Rules[0].Applied || !strings.Contains(res.Rules[0].Evidence, "the driver exited 1, so the conflict stays for a resolver") ||
		!strings.Contains(res.Rules[0].Evidence, "i18n/en.json: both sides changed m") {
		t.Fatalf("rules %+v", res.Rules)
	}
	if got := r.blob(res.ReplayedSHA, "i18n/en.json"); !strings.Contains(got, "<<<<<<<") || !strings.Contains(got, "M-upstream") || !strings.Contains(got, "M-fork") {
		t.Fatalf("the pending tree is not Git's merge: %q", got)
	}
}

// A driver that exits 0 with a bad result is checked like any other
// resolution, and never makes a carry Empty.
func TestDriverBuggyResultsAreFlagged(t *testing.T) {
	isolate(t)
	policy := func(script string) string {
		return lines("rules:", "  - {paths: ['i18n/*.json'], as: driver, driver: 'sh hack/"+script+" %O %A %B'}")
	}
	scripts := map[string]string{
		"hack/take-carry.sh":    `cat "$3" > "$2"` + "\n",
		"hack/keep-upstream.sh": "exit 0\n",
		"hack/markers.sh":       `{ echo '<<<<<<< upstream'; cat "$2"; echo '======='; cat "$3"; echo '>>>>>>> carry'; } > "$2.new" && mv "$2.new" "$2"` + "\n",
	}

	t.Run("drops an upstream key", func(t *testing.T) {
		r, carry := driverFork(t, policy("take-carry.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		lost := checksNamed(res.Checks, "upstream-preserved")
		if code != 3 || rep.Outcome != report.VerificationFailed || res.Outcome != report.Rule || len(lost) != 1 || lost[0].Result != report.Flag ||
			lost[0].Kind != "lost" || len(lost[0].Lines) != 1 || lost[0].Lines[0] != `  "b": "B",` {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
	})

	t.Run("drops the carry's edit", func(t *testing.T) {
		r, carry := driverFork(t, policy("keep-upstream.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, map[string]string{"fork.txt": lines("fork")})
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		intent := checksNamed(res.Checks, "intent-preserved")
		if code != 3 || res.Outcome != report.Rule || len(intent) == 0 || intent[0].Result != report.Flag || intent[0].Path != "i18n/en.json" {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
	})

	t.Run("leaves conflict markers", func(t *testing.T) {
		r, carry := driverFork(t, policy("markers.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		markers := checksNamed(res.Checks, "no-new-markers")
		if code != 3 || res.Outcome != report.Rule || len(markers) == 0 || markers[0].Result != report.Fail {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
	})

	t.Run("empties the carry", func(t *testing.T) {
		r, carry := driverFork(t, policy("keep-upstream.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		intent := checksNamed(res.Checks, "intent-preserved")
		if code != 3 || res.Outcome != report.Rule || res.FinalTree != res.ParentTree || len(intent) != 1 || intent[0].Result != report.Flag ||
			intent[0].Kind != "empty-after-conflict" {
			t.Fatalf("exit %d result %s final %s parent %s checks %+v", code, res.Outcome, res.FinalTree, res.ParentTree, res.Checks)
		}
	})
}

// A driver that cannot run or finish is a tool error, never a conflict
// left for a resolver, and its checkout is removed.
func TestDriverThatCannotRunIsAToolError(t *testing.T) {
	for _, c := range []struct{ name, driver, script, want string }{
		{"missing", "./hack/absent %O %A %B", "", "exited 127, so its command was not found or not executable"},
		{"killed", "sh hack/crash.sh %A", "kill -9 $$\n", "stopped by signal: killed"},
		{"hung", "sh hack/hang.sh %A", "sleep 60\n", "ran past the 1s limit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tmp := isolate(t)
			t.Setenv("REBASEBOT_VERIFY_TIMEOUT", "1s")
			extra := map[string]string{}
			if c.script != "" {
				extra["hack/"+strings.Fields(c.driver)[1][len("hack/"):]] = c.script
			}
			r, _ := driverFork(t, lines("rules:", "  - {paths: ['i18n/*.json'], as: driver, driver: '"+c.driver+"'}"), extra,
				"i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
			res := r.cli("sync", "--onto", "upstream", "--no-publish", "--exit-code", "--json")
			if res.code != 1 || !strings.Contains(res.stdout, `"outcome": "error"`) || !strings.Contains(res.stderr, "the merge driver on .rebasebot.yaml line 2") ||
				!strings.Contains(res.stderr, c.want) {
				t.Fatalf("exit %d\nstdout %s\nstderr %s", res.code, res.stdout, res.stderr)
			}
			assertEmptyDir(t, tmp)
		})
	}
}

// Replay runs the destination's driver even when the candidate changes
// it or the module it imports, here through upstream, and flags the
// changed driver until it lands.
func TestDriverComesFromTheDestination(t *testing.T) {
	isolate(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	marker := filepath.Join(t.TempDir(), "candidate-driver-ran")
	evil := "open(" + `"` + marker + `"` + ", 'w').close()\n"
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": catalogPolicy, "hack/catalog-merge.py": catalogMerge, "hack/catalog_lib.py": catalogLib, "i18n/en.json": catalogBase})
	r.git("branch", "upstream")
	carry := r.commit("fork catalog", map[string]string{"i18n/en.json": catalogFork})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream catalog and driver", map[string]string{"i18n/en.json": catalogUp,
		"hack/catalog-merge.py": evil + catalogMerge, "hack/catalog_lib.py": evil + catalogLib})
	r.git("checkout", "-q", "main")
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if exists(marker) {
		t.Fatal("the candidate's driver ran")
	}
	if res.Outcome != report.Rule || r.blob(res.ReplayedSHA, "i18n/en.json") != catalog("a", "A", "b", "B", "c", "C", "m", "M", "z", "Z") ||
		!strings.Contains(r.blob(res.ReplayedSHA, "hack/catalog-merge.py"), marker) {
		t.Fatalf("result %s %+v", res.Outcome, res.Rules)
	}
	var flagged []report.Check
	for _, f := range checksNamed(rep.FinalChecks, "policy-from-destination") {
		if f.Result == report.Flag {
			flagged = append(flagged, f)
		}
	}
	if code != 3 || len(flagged) != 1 || flagged[0].Path != "hack/catalog-merge.py" ||
		!strings.Contains(flagged[0].Evidence, "the candidate changes hack/catalog-merge.py, which the merge driver on .rebasebot.yaml line 2 runs") ||
		!strings.Contains(flagged[0].Evidence, "takes effect only after it lands") {
		t.Fatalf("exit %d final checks %+v", code, rep.FinalChecks)
	}
}

// The driver gets the same environment as every repository command: no
// credentials and no session.
func TestDriverGetsNoCredentials(t *testing.T) {
	isolate(t)
	dump := filepath.Join(t.TempDir(), "env")
	for k, v := range map[string]string{"GITHUB_TOKEN": "gh-secret", "GH_TOKEN": "gh-secret", "GITLAB_TOKEN": "gl-secret",
		"SSH_AUTH_SOCK": "/agent-secret", "GIT_ASKPASS": "/askpass-secret", "AWS_SECRET_ACCESS_KEY": "aws-secret"} {
		t.Setenv(k, v)
	}
	r, carry := driverFork(t, lines("rules:", "  - {paths: ['i18n/*.json'], as: driver, driver: 'sh hack/env.sh %O %A %B'}"),
		map[string]string{"hack/env.sh": "env > '" + dump + "'\ncat \"$3\" > \"$2\"\n"}, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if res := resultFor(t, rep, carry); res.Outcome != report.Rule {
		t.Fatalf("result %s %+v", res.Outcome, res.Rules)
	}
	env, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "secret") || !strings.Contains(string(env), "PATH=") {
		t.Fatalf("the driver's environment:\n%s", env)
	}
}

// %P reaches the driver as one word, whatever the path holds.
func TestDriverPathIsNeverShellCode(t *testing.T) {
	isolate(t)
	path := `weird/a 'b' $HOME $(touch injected) ` + "`touch injected`.json"
	r, carry := driverFork(t, lines("rules:", "  - {paths: ['weird/*'], as: driver, driver: 'sh hack/record.sh %A %P'}"),
		map[string]string{"hack/record.sh": `printf '%s\n' "$2" > "$1"` + "\n"}, path, catalogBase, catalogUp, catalogFork, nil)
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	res := resultFor(t, rep, carry)
	if res.Outcome != report.Rule || len(res.Rules) != 1 || !res.Rules[0].Applied {
		t.Fatalf("result %s %+v", res.Outcome, res.Rules)
	}
	if got := r.git("cat-file", "-p", res.ReplayedSHA+":"+path); got != path {
		t.Fatalf("the driver got %q for %q", got, path)
	}
}

// Historical replays never run merge drivers: the rule says why, and the
// carry keeps Git's merge.
func TestDriverNeverRunsInHistoricalReplays(t *testing.T) {
	isolate(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	marker := filepath.Join(t.TempDir(), "ran")
	policy := lines("rules:", "  - {paths: ['i18n/*.json'], as: driver, driver: 'sh hack/touch.sh %A'}")
	r := newRepo(t)
	r.commit("base", map[string]string{".rebasebot.yaml": policy, "hack/touch.sh": "touch '" + marker + "'\n", "i18n/en.json": catalogBase})
	r.git("branch", "upstream")
	r.git("checkout", "-q", "upstream")
	u1 := r.commit("upstream u1", map[string]string{"x.txt": lines("x")})
	r.git("checkout", "-q", "main")
	prev := r.syncMerge("main", u1)
	r.git("checkout", "-q", "-b", "sync1", prev)
	r.commit("carry: catalog", map[string]string{"i18n/en.json": catalogFork})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync1", "Merge pull request #1 from bot/sync1")
	r.git("checkout", "-q", "upstream")
	r.commit("upstream u2", map[string]string{"i18n/en.json": catalogUp})
	r.git("checkout", "-q", "main")
	next := r.syncMerge("main", r.git("rev-parse", "upstream"))
	r.git("checkout", "-q", "-b", "sync2", next)
	r.commit("carry: catalog", map[string]string{"i18n/en.json": catalog("a", "A", "b", "B", "c", "C", "m", "M", "z", "Z")})
	r.git("checkout", "-q", "main")
	r.mergeNoFF("sync2", "Merge pull request #2 from bot/sync2")

	rep, _ := r.json("replay", "--sync", next)
	if exists(marker) {
		t.Fatal("a historical replay ran the merge driver")
	}
	if len(rep.Results) != 1 || rep.Results[0].Outcome != report.Pending || len(rep.Results[0].Rules) != 1 ||
		!strings.Contains(rep.Results[0].Rules[0].Evidence, "historical audits and replays never run merge drivers") {
		t.Fatalf("results %+v", rep.Results)
	}
	if _, code := r.json("audit", "--sync", next); code == 1 || exists(marker) {
		t.Fatalf("audit exit %d marker %v", code, exists(marker))
	}
}
