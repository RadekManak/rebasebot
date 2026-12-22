package main

import (
	"slices"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// The fork once added a line and took it out again, so its delta does not
// touch that line. Upstream then adds it. Replaying the old removal takes
// upstream's line out, with no conflict and no resolver, and someone has
// to be told.
func TestRevertedCarryTakesUpstreamsLineOut(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	const check = "checkCertificate()"
	with := numbered(12, map[int]string{5: "line 5\n" + check})
	r.commit("base", map[string]string{"tls.go": numbered(12, nil)})
	r.git("branch", "upstream")
	r.commit("UPSTREAM: 7: check the certificate", map[string]string{"tls.go": with})
	r.commit("Revert \"UPSTREAM: 7: check the certificate\"", map[string]string{"tls.go": numbered(12, nil)})
	r.git("checkout", "-q", "upstream")
	r.commit("Check the certificate (#7)", map[string]string{"tls.go": with})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if r.blob(rep.Head, "tls.go") == with {
		return
	}
	said := func(c report.Check) bool { return c.Result != report.Pass && slices.Contains(c.Lines, check) }
	for _, res := range rep.Results {
		if slices.ContainsFunc(res.Checks, said) {
			return
		}
	}
	if !slices.ContainsFunc(rep.FinalChecks, said) {
		t.Errorf("upstream's %q is gone and nothing says so: exit %d, outcome %s (%s)", check, code, rep.Outcome, rep.Reason)
	}
}

// A sync lands as a squash, so upstream's changes are a commit of the
// fork's, and then a person merges upstream. The fork's delta since that
// upstream does not have those changes. When upstream removes a file, the
// squash brings it back, and someone has to be told.
func TestSquashedSyncBringsBackWhatUpstreamRemoved(t *testing.T) {
	t.Parallel()
	r := newRepo(t)
	r.commit("base", map[string]string{"up.txt": lines("up")})
	r.git("branch", "upstream")
	carry := map[string]string{"fork.txt": lines("fork")}
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "upstream")
	r.commit("add gone.txt", map[string]string{"gone.txt": lines("gone")})
	r.git("checkout", "-q", "-b", "bot", r.syncMerge("main", "upstream"))
	r.commit("carry: fork file", carry)
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--squash", "bot")
	r.git("commit", "-q", "-m", "Merge upstream/main into main (#1)")
	r.mergeNoFF("upstream", "Merge branch 'upstream'")
	r.git("checkout", "-q", "upstream")
	r.commit("remove gone.txt", map[string]string{"gone.txt": ""})
	r.git("checkout", "-q", "main")

	rep, code := r.json("sync", "--onto", "upstream", "--no-publish")
	if r.git("ls-tree", rep.Head, "gone.txt") == "" {
		return
	}
	if !slices.ContainsFunc(failing(rep), func(c report.Check) bool { return c.Path == "gone.txt" && slices.Contains(c.Lines, "gone") }) {
		t.Errorf("gone.txt is back: exit %d, outcome %s (%s), final checks %+v", code, rep.Outcome, rep.Reason, rep.FinalChecks)
	}
}
