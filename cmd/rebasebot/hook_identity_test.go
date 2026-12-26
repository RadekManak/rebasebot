package main

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// rebasebot and a repository's command commit with the identity that the job
// gave Git, in the environment or with git config.
func TestCommandsHaveTheJobsGitIdentity(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ from, committer string }{{"environment", "Bot"}, {"config", "Job"}} {
		t.Run(c.from, func(t *testing.T) {
			t.Parallel()
			// The hooks of the Python tool commit by themselves.
			policy := lines(
				"regenerate:",
				"  run: 'echo gen > gen.txt && git add gen.txt && git -c user.useConfigOnly=true commit -qm generated'",
				"  outputs: [gen.txt]",
			)
			r, _ := prepFork(t, policy, nil,
				map[string]string{"fork.txt": lines("fork")},
				map[string]string{"u.txt": lines("u")})
			args := []string{"sync", "--onto", "upstream", "--no-publish", "--json", "--full"}
			cmd := exec.Command(binary, args...)
			if c.from == "config" {
				r.git("config", "user.name", c.committer)
				r.git("config", "user.email", "job@example.com")
				cmd.Env = slices.DeleteFunc(r.env(), func(kv string) bool {
					return strings.HasPrefix(kv, "GIT_COMMITTER_") || strings.HasPrefix(kv, "GIT_AUTHOR_")
				})
			}
			var rep report.Report
			decodeOne(t, args, r.run(cmd), &rep)
			if rep.Outcome != report.Ready {
				t.Fatalf("outcome %s (%s): %+v", rep.Outcome, rep.Reason, failing(rep))
			}
			if got := r.git("log", "-1", "--format=%cn", rep.Head); got != c.committer {
				t.Errorf("the result is committed by %q, want %q", got, c.committer)
			}
		})
	}
}
