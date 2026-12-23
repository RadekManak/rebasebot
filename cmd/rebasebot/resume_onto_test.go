package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The job leaves a repaired PR alone when upstream moves and prints the
// command that brings the PR up to date. Upstream is another repository, so a
// fresh clone of the fork lacks its newest commit. There the command fetches
// it from where the clone or the policy says upstream is, or prints the git
// fetch that is missing.
func TestPrintedResumeOntoInAFreshClone(t *testing.T) {
	t.Parallel()
	f, _, _ := resolvedPR(t)
	upstream := filepath.Join(t.TempDir(), "upstream.git")
	f.git("init", "-q", "--bare", "-b", "main", upstream)
	f.git("checkout", "-q", "-f", "upstream")
	onto := f.commit("Document the service", map[string]string{"README": lines("service")})
	f.git("push", "-q", upstream, "upstream:main")
	f.git("checkout", "-q", "main")

	// printed runs the job and returns the resume command it prints.
	printed := func(want ...string) []string {
		t.Helper()
		job := f.cli("sync", "--onto", "upstream", "--to", "origin/rebase-main")
		_, command, _ := strings.Cut(job.stdout, "rebasebot resume ")
		command, _, _ = strings.Cut(command, "\n")
		for _, w := range want {
			if job.code != 0 || !strings.Contains(command, w) {
				t.Fatalf("the job: exit %d, printed %q without %s\n%s%s", job.code, command, w, job.stdout, job.stderr)
			}
		}
		return append([]string{"resume"}, strings.Fields(command)...)
	}
	resumed := func(c *repo, command []string) {
		t.Helper()
		if rep, code := c.json(command...); code != 0 || rep.Inputs.Onto != onto || rep.Session == nil {
			t.Fatalf("%v: exit %d onto %s: %s", command, code, rep.Inputs.Onto, rep.Reason)
		}
	}
	// refused checks that command saves nothing and returns the git command
	// it prints.
	refused := func(c *repo, command []string) string {
		t.Helper()
		res := c.cli(command...)
		_, fetch, ok := strings.Cut(res.stderr, "git fetch --no-tags ")
		fetch, _, _ = strings.Cut(fetch, "\n")
		if res.code != 1 || !ok || !strings.Contains(fetch, onto) {
			t.Fatalf("%v: exit %d, and no word on what to fetch: %s", command, res.code, res.stderr)
		}
		if left, _ := filepath.Glob(filepath.Join(c.dir, ".git", "rebasebot", "*", "report.json")); len(left) > 0 {
			t.Errorf("%v saved %v", command, left)
		}
		return fetch
	}

	command := printed("--onto " + onto)
	unknown := f.clone()
	if fetch := refused(unknown, command); !strings.Contains(fetch, "<upstream-url>") {
		t.Errorf("nothing says where upstream is, but the command is git fetch --no-tags %s", fetch)
	}
	unknown.git("fetch", "-q", "--no-tags", upstream, onto)
	resumed(unknown, command)

	remote := f.clone()
	remote.git("remote", "add", "up", upstream)
	resumed(remote, command)
	if rep, code := remote.json("publish"); code != 0 || rep.Publish == nil || rep.Publish.Action != "pushed" {
		t.Errorf("publish after the resume: exit %d %s %+v", code, rep.Reason, rep.Publish)
	}

	// That publication brought the commit to the fork, so take a newer one.
	f.git("checkout", "-q", "-f", "upstream")
	onto = f.commit("Document the client", map[string]string{"README": lines("service", "client")})
	f.git("push", "-q", upstream, "upstream:main")
	f.git("checkout", "-q", "main")
	dest := f.advanceMain("Say where upstream is", map[string]string{".rebasebot.yaml": lines("upstream: " + upstream)})
	f.git("pull", "-q", "origin", "main")
	command = printed("--dest "+dest, "--onto "+onto)
	resumed(f.clone(), command)

	moved := upstream + ".moved"
	if err := os.Rename(upstream, moved); err != nil {
		t.Fatal(err)
	}
	gone := f.clone()
	if fetch := refused(gone, command); !strings.Contains(fetch, upstream+" "+onto) {
		t.Errorf("the policy names %s, but the command is git fetch --no-tags %s", upstream, fetch)
	}
	f.git("push", "-q", "origin", onto+":refs/kept/upstream")
	resumed(gone, command)
}
