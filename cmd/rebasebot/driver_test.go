package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	t.Parallel()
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
	t.Parallel()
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

// On paths a driver rule settles, upstream-preserved and intent-preserved
// findings are advisory notes that keep the outcome ready, while markers
// still fail no-new-markers and emptying a carry still flags.
func TestDriverBuggyResultsProduceNotesAndMarkersFail(t *testing.T) {
	t.Parallel()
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
		t.Parallel()
		r, carry := driverFork(t, policy("take-carry.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		lost := checksNamed(res.Checks, "upstream-preserved")
		if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule || len(lost) != 1 || lost[0].Result != report.Note ||
			lost[0].Kind != "lost" || len(lost[0].Lines) != 1 || lost[0].Lines[0] != `  "b": "B",` ||
			!strings.Contains(lost[0].Evidence, "driver rule (line 2)") {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
		finalLost := checksNamed(rep.FinalChecks, "upstream-preserved")
		if len(finalLost) != 1 || finalLost[0].Result != report.Note || finalLost[0].Path != "i18n/en.json" {
			t.Fatalf("final checks %+v", rep.FinalChecks)
		}
		show := r.cli("show", carry[:10])
		if show.code != 0 || !strings.Contains(show.stdout, "Advisory notes on ") || !strings.Contains(show.stdout, "note upstream-preserved (lost) i18n/en.json") {
			t.Fatalf("show did not display advisory note:\n%s%s", show.stdout, show.stderr)
		}
	})

	t.Run("drops the carry's edit", func(t *testing.T) {
		t.Parallel()
		r, carry := driverFork(t, policy("keep-upstream.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, map[string]string{"fork.txt": lines("fork")})
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		intent := checksNamed(res.Checks, "intent-preserved")
		if code != 0 || rep.Outcome != report.Ready || res.Outcome != report.Rule || len(intent) == 0 || intent[0].Result != report.Note || intent[0].Path != "i18n/en.json" {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
		finalIntent := checksNamed(rep.FinalChecks, "intent-preserved")
		if len(finalIntent) == 0 || finalIntent[0].Result != report.Note || finalIntent[0].Path != "i18n/en.json" {
			t.Fatalf("final checks %+v", rep.FinalChecks)
		}
	})

	t.Run("leaves conflict markers", func(t *testing.T) {
		t.Parallel()
		r, carry := driverFork(t, policy("markers.sh"), scripts, "i18n/en.json", catalogBase, catalogUp, catalogFork, nil)
		rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
		res := resultFor(t, rep, carry)
		markers := checksNamed(res.Checks, "no-new-markers")
		if code != 3 || rep.Outcome != report.VerificationFailed || res.Outcome != report.Rule || len(markers) == 0 || markers[0].Result != report.Fail {
			t.Fatalf("exit %d %s result %s checks %+v", code, rep.Outcome, res.Outcome, res.Checks)
		}
	})

	t.Run("empties the carry", func(t *testing.T) {
		t.Parallel()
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
// left for a resolver, and its checkout is removed. A shell that waits for
// the killed program reports it by its own exit status.
func TestDriverThatCannotRunIsAToolError(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, driver, script, want string }{
		{"missing", "./hack/absent %O %A %B", "", "exited 127, so its command was not found or not executable"},
		{"killed", "exec sh hack/driver.sh %A", "kill -9 $$\n", "stopped by signal: killed"},
		{"killed below a shell", "sh hack/driver.sh %A || exit", "kill -9 $$\n", "exited 137, as a process killed by a signal does"},
		{"hung", "sh hack/driver.sh %A", "sleep 60\n", "ran past the 1s limit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tmp := isolate(t)
			setenv(t, "REBASEBOT_VERIFY_TIMEOUT", "1s")
			extra := map[string]string{}
			if c.script != "" {
				extra["hack/driver.sh"] = c.script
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
	t.Parallel()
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
	t.Parallel()
	isolate(t)
	dump := filepath.Join(t.TempDir(), "env")
	for k, v := range map[string]string{"GITHUB_TOKEN": "gh-secret", "GH_TOKEN": "gh-secret", "GITLAB_TOKEN": "gl-secret",
		"SSH_AUTH_SOCK": "/agent-secret", "GIT_ASKPASS": "/askpass-secret", "AWS_SECRET_ACCESS_KEY": "aws-secret"} {
		setenv(t, k, v)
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
	t.Parallel()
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
	t.Parallel()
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

// A carry with both an uncovered code conflict and a driver-mergeable
// catalog conflict settles the catalog per path, leaves only the code
// path conflicted for repair, and does not block a later catalog-only
// carry.
func TestDriverSettlesCatalogAlongsideCodeConflictAndUnblocksLaterCarry(t *testing.T) {
	t.Parallel()
	isolate(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	r := newRepo(t)
	r.commit("base", map[string]string{
		".rebasebot.yaml":       catalogPolicy,
		"hack/catalog-merge.py": catalogMerge,
		"hack/catalog_lib.py":   catalogLib,
		"app.go":                lines("package app", "const mode = \"base\""),
		"i18n/en.json":          catalogBase,
	})
	r.git("branch", "upstream")
	c1 := r.commit("carry 1: code and catalog", map[string]string{
		"app.go":       lines("package app", "const mode = \"fork\""),
		"i18n/en.json": catalogFork,
	})
	c2 := r.commit("carry 2: catalog only", map[string]string{
		"i18n/en.json": catalog("a", "A", "c", "C", "d", "D", "m", "M", "z", "Z"),
	})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: code and catalog", map[string]string{
		"app.go":       lines("package app", "const mode = \"upstream\""),
		"i18n/en.json": catalogUp,
	})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver {
		t.Fatalf("sync: exit %d outcome %s (%s)", code, rep.Outcome, rep.Reason)
	}

	res1 := resultFor(t, rep, c1)
	if res1.Outcome != report.Pending {
		t.Fatalf("carry 1 outcome %s, want pending", res1.Outcome)
	}
	if len(res1.Conflicts) != 1 || res1.Conflicts[0].Path != "app.go" {
		t.Fatalf("carry 1 conflicts %+v, want only app.go", res1.Conflicts)
	}
	if len(res1.Rules) != 1 || !res1.Rules[0].Applied || res1.Rules[0].Path != "i18n/en.json" || res1.Rules[0].Rule != "driver" {
		t.Fatalf("carry 1 rules %+v", res1.Rules)
	}
	want1 := catalog("a", "A", "b", "B", "c", "C", "m", "M", "z", "Z")
	if got := r.blob(res1.ReplayedSHA, "i18n/en.json"); got != want1 {
		t.Fatalf("carry 1 catalog %q, want %q", got, want1)
	}
	if got := r.blob(res1.ReplayedSHA, "app.go"); !strings.Contains(got, "<<<<<<<") {
		t.Fatalf("carry 1 app.go should keep conflict markers: %q", got)
	}
	if res1.GitTree == "" || !strings.Contains(r.blob(res1.GitTree, "i18n/en.json"), "<<<<<<<") {
		t.Fatalf("carry 1 git_tree %q did not preserve Git's merge of i18n/en.json", res1.GitTree)
	}

	res2 := resultFor(t, rep, c2)
	if res2.Outcome != report.Clean && res2.Outcome != report.Rule {
		t.Fatalf("carry 2 outcome %s (%s) conflicts %+v rules %+v checks %+v", res2.Outcome, res2.Evidence, res2.Conflicts, res2.Rules, res2.Checks)
	}
	if len(res2.BlockedBy) != 0 {
		t.Fatalf("carry 2 unexpectedly blocked by %v", res2.BlockedBy)
	}
	want2 := catalog("a", "A", "b", "B", "c", "C", "d", "D", "m", "M", "z", "Z")
	if got := r.blob(res2.ReplayedSHA, "i18n/en.json"); got != want2 {
		t.Fatalf("carry 2 catalog %q, want %q", got, want2)
	}
	if cs := checksNamed(res2.Checks, "no-new-markers"); len(cs) == 0 || cs[0].Result != report.Pass {
		t.Fatalf("carry 2 no-new-markers: %+v", res2.Checks)
	}

	show := r.cli("show", c1[:10])
	if show.code != 0 || !strings.Contains(show.stdout, "rule driver (line 2) on i18n/en.json") {
		t.Fatalf("show did not report the settled rule:\n%s%s", show.stdout, show.stderr)
	}

	opened, code := r.json("next")
	if code != 0 || opened.Repair == nil || !slices.Equal(opened.Repair.Conflicted, []string{"app.go"}) {
		t.Fatalf("next: exit %d repair %+v", code, opened.Repair)
	}
	if opened.Focus == nil || len(opened.Focus.Rules) != 1 || !opened.Focus.Rules[0].Applied {
		t.Fatalf("next focus rules: %+v", opened.Focus)
	}
	if got := r.read(filepath.Join(opened.Repair.Worktree, "i18n/en.json")); got != want1 {
		t.Fatalf("repair worktree i18n/en.json %q, want %q", got, want1)
	}
	if !slices.ContainsFunc(opened.Summary, func(s string) bool {
		return strings.Contains(s, "Policy rules already settled 1 other conflicted path") && strings.Contains(s, "i18n/en.json (driver)")
	}) {
		t.Fatalf("next summary does not note the settled catalog: %q", opened.Summary)
	}

	r.write(filepath.Join(opened.Repair.Worktree, "app.go"), lines("package app", "const mode = \"upstream\"", "const mode = \"fork\""))
	done, code := r.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d outcome %s (%s) failing %+v", code, done.Outcome, done.Reason, failing(done))
	}
	if got := r.blob(done.Head, "i18n/en.json"); got != want2 {
		t.Fatalf("final catalog %q, want %q", got, want2)
	}
}

// Per-path driver application keeps paths the driver settled when
// another path declines (exit 1), and still runs verifier checks on the
// driver's output even when the carry stays pending on another path.
func TestDriverPartialDeclineAndBuggyOutputStillChecked(t *testing.T) {
	t.Parallel()
	isolate(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	r := newRepo(t)
	r.commit("base", map[string]string{
		".rebasebot.yaml":       catalogPolicy,
		"hack/catalog-merge.py": catalogMerge,
		"hack/catalog_lib.py":   catalogLib,
		"i18n/en.json":          catalogBase,
		"i18n/de.json":          catalogBase,
	})
	r.git("branch", "upstream")
	carry := r.commit("carry: two catalogs", map[string]string{
		"i18n/en.json": catalogFork,
		"i18n/de.json": catalog("a", "A", "m", "M-fork", "z", "Z"),
	})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: two catalogs", map[string]string{
		"i18n/en.json": catalogUp,
		"i18n/de.json": catalog("a", "A", "m", "M-upstream", "z", "Z"),
	})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || res.Outcome != report.Pending {
		t.Fatalf("partial decline: exit %d outcome %s", code, res.Outcome)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "i18n/de.json" {
		t.Fatalf("partial decline conflicts %+v, want only i18n/de.json", res.Conflicts)
	}
	if got := r.blob(res.ReplayedSHA, "i18n/en.json"); got != catalog("a", "A", "b", "B", "c", "C", "m", "M", "z", "Z") {
		t.Fatalf("settled i18n/en.json %q", got)
	}
	if got := r.blob(res.ReplayedSHA, "i18n/de.json"); !strings.Contains(got, "<<<<<<<") {
		t.Fatalf("declined i18n/de.json should keep markers: %q", got)
	}
	// Resolving the declined catalog by dropping upstream's line must still
	// flag, because the driver did not settle i18n/de.json.
	openedDe, code := r.json("next")
	if code != 0 || openedDe.Repair == nil || !slices.Equal(openedDe.Repair.Conflicted, []string{"i18n/de.json"}) {
		t.Fatalf("next on declined catalog: exit %d repair %+v", code, openedDe.Repair)
	}
	r.write(filepath.Join(openedDe.Repair.Worktree, "i18n/de.json"), catalog("a", "A", "m", "M-fork", "z", "Z"))
	resDe, code := r.json("continue")
	if code != 3 || resDe.Outcome != report.VerificationFailed {
		t.Fatalf("declined catalog drop should flag: exit %d outcome %s checks %+v", code, resDe.Outcome, resultFor(t, resDe, carry).Checks)
	}
	if !slices.ContainsFunc(checksNamed(resultFor(t, resDe, carry).Checks, "upstream-preserved"), func(c report.Check) bool {
		return c.Path == "i18n/de.json" && c.Result == report.Flag && c.Kind == "lost"
	}) {
		t.Fatalf("declined catalog drop was not flagged: %+v", resultFor(t, resDe, carry).Checks)
	}

	// A buggy driver that drops upstream's lines on i18n/en.json while
	// app.go is still pending produces an advisory note (not a flag), keeps
	// that note after app.go is resolved without editing i18n/en.json, and
	// flips back to a flag if a resolver manually edits i18n/en.json.
	r2 := newRepo(t)
	r2.commit("base", map[string]string{
		".rebasebot.yaml":    lines("rules:", "  - {paths: ['i18n/*.json'], as: driver, driver: 'sh hack/take-carry.sh %O %A %B'}"),
		"hack/take-carry.sh": `cat "$3" > "$2"` + "\n",
		"app.go":             lines("package app", "const mode = \"base\""),
		"i18n/en.json":       catalogBase,
	})
	r2.git("branch", "upstream")
	cBug := r2.commit("carry: code and catalog", map[string]string{
		"app.go":       lines("package app", "const mode = \"fork\""),
		"i18n/en.json": catalogFork,
	})
	r2.git("checkout", "-q", "upstream")
	r2.commit("upstream: code and catalog", map[string]string{
		"app.go":       lines("package app", "const mode = \"upstream\""),
		"i18n/en.json": catalogUp,
	})
	r2.git("checkout", "-q", "main")

	rep2, code2 := r2.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res2 := resultFor(t, rep2, cBug)
	if code2 != 2 || res2.Outcome != report.Pending {
		t.Fatalf("buggy partial: exit %d outcome %s", code2, res2.Outcome)
	}
	var notedCatalog bool
	for _, c := range checksNamed(res2.Checks, "upstream-preserved") {
		if c.Path == "i18n/en.json" && c.Result == report.Note && c.Kind == "lost" {
			notedCatalog = true
		}
	}
	if !notedCatalog {
		t.Fatalf("buggy driver output on i18n/en.json was not reported as a note while app.go was pending: %+v", res2.Checks)
	}
	nextText := r2.cli("next")
	if nextText.code != 0 || !strings.Contains(nextText.stdout, "Advisory notes on ") || !strings.Contains(nextText.stdout, "note upstream-preserved (lost) i18n/en.json") {
		t.Fatalf("next text did not show advisory note:\n%s%s", nextText.stdout, nextText.stderr)
	}
	opened2, code2 := r2.json("next")
	if code2 != 0 || opened2.Repair == nil || !slices.Equal(opened2.Repair.Conflicted, []string{"app.go"}) {
		t.Fatalf("next2: exit %d repair %+v", code2, opened2.Repair)
	}
	r2.write(filepath.Join(opened2.Repair.Worktree, "app.go"), lines("package app", "const mode = \"upstream\"", "const mode = \"fork\""))
	done2, code2 := r2.json("continue")
	if code2 != 0 || done2.Outcome != report.Ready {
		t.Fatalf("continue after resolving app.go: exit %d outcome %s (%s) failing %+v", code2, done2.Outcome, done2.Reason, failing(done2))
	}
	if !slices.ContainsFunc(checksNamed(resultFor(t, done2, cBug).Checks, "upstream-preserved"), func(c report.Check) bool {
		return c.Path == "i18n/en.json" && c.Result == report.Note
	}) {
		t.Fatalf("driver note lost after resolving app.go: %+v", resultFor(t, done2, cBug).Checks)
	}
	// Manually editing i18n/en.json drops driver credit, so the lost key flags.
	edited2, code2 := r2.json("edit", cBug[:10])
	if code2 != 0 || edited2.Repair == nil {
		t.Fatalf("edit: exit %d repair %+v", code2, edited2.Repair)
	}
	r2.write(filepath.Join(edited2.Repair.Worktree, "i18n/en.json"), catalog("a", "A", "c", "C", "m", "M", "x", "X", "z", "Z"))
	flagged2, code2 := r2.json("continue")
	if code2 != 3 || flagged2.Outcome != report.VerificationFailed {
		t.Fatalf("manual edit to catalog should flag: exit %d outcome %s", code2, flagged2.Outcome)
	}
	if !slices.ContainsFunc(checksNamed(resultFor(t, flagged2, cBug).Checks, "upstream-preserved"), func(c report.Check) bool {
		return c.Path == "i18n/en.json" && c.Result == report.Flag && c.Kind == "lost"
	}) {
		t.Fatalf("manual catalog edit was not flagged: %+v", resultFor(t, flagged2, cBug).Checks)
	}
}
