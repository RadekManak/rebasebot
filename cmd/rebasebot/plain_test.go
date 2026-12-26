package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// conflictingFork has one carry and one upstream change to the same line
// of x, so plain Git conflicts on x.
func conflictingFork(t *testing.T, files map[string]string) (*repo, string) {
	r := newRepo(t)
	base := map[string]string{"x": lines("base")}
	maps.Copy(base, files)
	r.commit("base", base)
	r.git("branch", "upstream")
	carry := r.commit("carry: edit x", map[string]string{"x": lines("fork")})
	r.upstreamHas("upstream: edit x", map[string]string{"x": lines("upstream")})
	return r, carry
}

// The caller's merge drivers and hooks are part of their environment, not
// of the fork. A driver that reports success without merging would make a
// live carry look empty, so none of them may run.
func TestConfiguredMergeDriversAndHooksNeverRun(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"custom", "a=b"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testDriverNeverRuns(t, name)
		})
	}
}

func testDriverNeverRuns(t *testing.T, name string) {
	r, carry := conflictingFork(t, map[string]string{".gitattributes": "x merge=" + name + "\n"})
	ran := filepath.Join(r.home, "ran")
	r.git("config", "merge."+name+".driver", "echo driver >> '"+ran+"'; true")
	r.git("config", "merge.default", name)
	hook := filepath.Join(r.dir, ".git", "hooks", "reference-transaction")
	program(t, hook, "#!/bin/sh\necho hook >> '"+ran+"'\n")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	if code != 2 || rep.Outcome != report.NeedsResolver {
		t.Fatalf("exit %d outcome %s (%s), want needs-resolver", code, rep.Outcome, rep.Reason)
	}
	if res := resultFor(t, rep, carry); res.Outcome != report.Pending {
		t.Fatalf("carry is %s (%s), want pending on x", res.Outcome, res.Evidence)
	}
	for _, args := range [][]string{
		{"plan", "--onto", "upstream"},
		{"replay", "--sync", rep.SyncMerge, "--landed", rep.Head},
		{"audit", "--sync", rep.SyncMerge, "--landed", rep.Head},
	} {
		if res := r.cli(args...); res.code == 1 {
			t.Fatalf("%v exit 1\n%s", args, res.stderr)
		}
	}
	if b, err := os.ReadFile(ran); err == nil {
		t.Fatalf("the caller's driver or hook ran:\n%s", b)
	}
}

// Attributes come from the destination tip. An uncommitted .gitattributes
// in the checkout must not turn the conflict into a union merge.
func TestWorkingTreeAttributesAreIgnored(t *testing.T) {
	t.Parallel()
	r, carry := conflictingFork(t, nil)
	r.write(".gitattributes", "x merge=union\n")
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if res := resultFor(t, rep, carry); res.Outcome != report.Pending {
		t.Fatalf("sync: carry is %s, want pending", res.Outcome)
	}
	merge := r.syncMerge(rep.Inputs.DestTip, rep.Inputs.Onto)
	r.git("checkout", "-q", "--detach", merge)
	landed := r.commit("carry: edit x", map[string]string{"x": lines("upstream", "fork")})
	audit, _ := r.json("audit", "--sync", merge, "--landed", landed)
	if res := resultFor(t, audit, carry); len(res.Conflicts) == 0 {
		t.Fatalf("audit: plain Git's replay of %s merged cleanly, so it read the working tree's attributes", carry)
	}
}

// A git command that outlives the timeout is killed and reported, and a
// timeout that does not parse is refused.
func TestGitTimeoutIsAnError(t *testing.T) {
	t.Parallel()
	r, _ := conflictingFork(t, nil)
	for _, v := range []string{"90", "soon", "-5s", "0"} {
		setenv(t, "REBASEBOT_GIT_TIMEOUT", v)
		r.refuses(`REBASEBOT_GIT_TIMEOUT="`+v+`" is not a positive duration such as 90s`, "sync", "--onto", "upstream", "--no-publish")
	}
	setenv(t, "REBASEBOT_GIT_TIMEOUT", "1ns")
	res := r.cli("sync", "--onto", "upstream", "--no-publish", "--json")
	if res.code != 1 || !strings.Contains(res.stdout, `"outcome": "error"`) || !strings.Contains(res.stdout, "timed out") {
		t.Fatalf("exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
}
