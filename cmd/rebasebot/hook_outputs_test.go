package main

import (
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A command's declared outputs reach the candidate even where .gitignore
// matches them, for regenerate and refresh alike, and a rerun gives the
// same commit. Hooks written for the Python tool use git add --force for
// vendored files under such names. An ignored file that the command added
// to Git but does not declare stays out, and the report and the PR say so.
func TestIgnoredOutputsAreNotLostInSilence(t *testing.T) {
	t.Parallel()
	const (
		taken = "Committed because outputs: names them, although .gitignore matches them: vendor/x/bin/tool.go"
		left  = "Not committed, because .gitignore matches them and outputs: does not name them: x.sum"
	)
	for _, name := range []string{"regenerate", "refresh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			policy := lines(
				name+":",
				"  run: 'mkdir -p vendor/x/bin bin && echo a > vendor/x/a.go && echo tool > vendor/x/bin/tool.go && echo s > x.sum && echo cache > bin/cache && git add --force vendor x.sum'",
				"  outputs: ['vendor/**']",
			)
			r, _ := prepFork(t, policy,
				map[string]string{".gitignore": lines("bin/", "*.sum")},
				map[string]string{"fork.txt": lines("fork")},
				map[string]string{"u.txt": lines("u")})
			f := attachBareRemote(t, r)
			rep, _ := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
			if rep.Outcome != report.Ready {
				t.Fatalf("outcome %s: %+v", rep.Outcome, failing(rep))
			}
			tree := r.git("ls-tree", "-r", "--name-only", rep.Head)
			if want := lines(".gitignore", ".rebasebot.yaml", "fork.txt", "u.txt", "vendor/x/a.go", "vendor/x/bin/tool.go"); tree+"\n" != want {
				t.Errorf("tree\n%s\nwant\n%s", tree, want)
			}
			for where, text := range map[string]string{"report": r.cli("report").stdout, "PR": f.pr(1).Body} {
				for _, want := range []string{taken, left} {
					if !strings.Contains(text, want) {
						t.Errorf("the %s does not say %q:\n%s", where, want, text)
					}
				}
				if strings.Contains(text, "bin/cache") {
					t.Errorf("the %s mentions a build cache:\n%s", where, text)
				}
			}
			if name == "regenerate" {
				ver, _ := r.json("verify", "--regenerate")
				if cs := checksNamed(ver.FinalChecks, "regenerate-reproducible"); len(cs) != 1 || cs[0].Result != report.Pass {
					t.Errorf("a rerun does not reproduce the commit: %+v", cs)
				}
			}
		})
	}
}
