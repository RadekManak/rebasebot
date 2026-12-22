package main

import (
	"os/exec"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// vendorPolicy's regenerate rebuilds vendor/ from mods/, one file per
// module. The files differ only in the first line.
var vendorPolicy = lines(
	"rules:",
	"  - {paths: ['vendor/**'], as: generated}",
	"regenerate:",
	"  run: 'rm -rf vendor && for m in $(cd mods && find . -type f); do mkdir -p $(dirname vendor/$m) && { basename $m; tail -n +2 LICENSE; } > vendor/$m; done'",
	"  outputs: ['vendor/**']",
)

// vendorFork is a fork and an upstream that each change the vendored
// modules. Their files are so alike that Git reads a module removed and
// another added as a rename.
func vendorFork(t *testing.T, base, upstream, fork []string, more map[string]string) (*repo, string) {
	t.Helper()
	license := func(m string) string { return numbered(20, map[int]string{1: path.Base(m)}) }
	r := newRepo(t)
	vendor := func(msg string, mods []string, more map[string]string) string {
		files := map[string]string{".rebasebot.yaml": vendorPolicy, "LICENSE": license("fork")}
		for _, m := range mods {
			files["mods/"+m] = lines("module " + m)
			files["vendor/"+m] = license(m)
		}
		for p, c := range more {
			files[p] = c
		}
		r.git("rm", "-rqf", "--ignore-unmatch", "vendor", "mods")
		return r.commit(msg, files)
	}
	vendor("base", base, nil)
	r.git("branch", "upstream")
	carry := vendor("carry: change the vendored modules", fork, more)
	r.git("checkout", "-q", "upstream")
	vendor("change the vendored modules", upstream, nil)
	r.git("checkout", "-q", "main")
	return r, carry
}

// gitMessages is what Git says when it replays carry onto parent.
func (r *repo) gitMessages(carry, parent string) string {
	cmd := exec.Command("git", "merge-tree", "--write-tree", "--messages", "--merge-base="+carry+"^", parent, carry)
	cmd.Dir, cmd.Env = r.dir, r.env()
	out, _ := cmd.Output() // it exits 1 on a conflict
	return string(out)
}

func (r *repo) vendored(rev string) []string {
	r.t.Helper()
	var ms []string
	for _, p := range strings.Fields(r.git("ls-tree", "-r", "--name-only", rev, "vendor/")) {
		ms = append(ms, strings.TrimPrefix(p, "vendor/"))
	}
	return ms
}

// Swapping vendored modules makes Git pair unrelated files as renames.
// Such a conflict in a path regenerate rebuilds is no work for a person:
// the replay takes exactly the files upstream has there, and regenerate
// rebuilds them.
func TestGeneratedSettlesRenameConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, typ                  string
		base, upstream, fork, want []string
	}{
		{"fork renames what upstream deletes", "CONFLICT (rename/delete)",
			[]string{"keep", "old"}, []string{"keep"}, []string{"keep", "new"}, []string{"keep", "new"}},
		{"upstream renames what the fork deletes", "CONFLICT (rename/delete)",
			[]string{"keep", "old"}, []string{"keep", "new"}, []string{"keep"}, []string{"keep", "new"}},
		{"both rename one file", "CONFLICT (rename/rename)",
			[]string{"keep", "old"}, []string{"keep", "theirs"}, []string{"keep", "ours"}, []string{"keep", "ours", "theirs"}},
		{"a file lands in a renamed directory", "CONFLICT (file location)",
			[]string{"old/a", "old/b"}, []string{"new/a", "new/b", "new/c"}, []string{"old/a", "old/b", "old/d"}, []string{"new/a", "new/b", "new/c", "old/d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, carry := vendorFork(t, tc.base, tc.upstream, tc.fork, map[string]string{"main.go": lines("fork")})
			rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
			res := resultFor(t, rep, carry)
			if said := r.gitMessages(carry, "upstream"); !strings.Contains(said, tc.typ) {
				t.Fatalf("Git reports no %s:\n%s", tc.typ, said)
			}
			for _, ru := range res.Rules {
				if !ru.Applied {
					t.Errorf("%s: %s", ru.Path, ru.Evidence)
				}
			}
			if code != 0 || rep.Outcome != report.Ready {
				t.Fatalf("exit %d outcome %s (%s): %+v", code, rep.Outcome, rep.Reason, failing(rep))
			}
			if got, want := r.vendored(res.ReplayedSHA), r.vendored("upstream"); !slices.Equal(got, want) {
				t.Errorf("the replay has vendor %v, want upstream's %v", got, want)
			}
			if got := r.vendored(rep.Head); !slices.Equal(got, tc.want) {
				t.Errorf("the candidate has vendor %v, want %v", got, tc.want)
			}
		})
	}
}

// A rename that leaves the generated paths is not regenerate's to settle:
// the file outside them is the fork's own, so a person decides.
func TestGeneratedLeavesARenameOutOfItsPaths(t *testing.T) {
	t.Parallel()
	r, carry := vendorFork(t, []string{"keep", "old"}, []string{"keep"}, []string{"keep"}, map[string]string{"docs/LICENSE": numbered(20, map[int]string{1: "old"})})
	rep, code := r.json("sync", "--onto", "upstream", "--no-publish", "--exit-code")
	res := resultFor(t, rep, carry)
	if code != 2 || res.Outcome != report.Pending || len(res.Conflicts) != 1 || res.Conflicts[0].Path != "docs/LICENSE" {
		t.Fatalf("exit %d outcome %s conflicts %+v", code, res.Outcome, res.Conflicts)
	}
}
