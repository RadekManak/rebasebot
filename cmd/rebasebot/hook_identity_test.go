package main

import (
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A repository's command can commit with the identity the job gave Git.
// docs/packaging.md names git config and Git's environment variables, and
// the converter prints git config in the checkout.
func TestCommandsHaveTheJobsGitIdentity(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"environment", "checkout"} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			isolate(t)
			// The hooks of the Python tool commit by themselves.
			policy := lines(
				"regenerate:",
				"  run: 'echo gen > gen.txt && git add gen.txt && git -c user.useConfigOnly=true commit -qm generated'",
				"  outputs: [gen.txt]",
			)
			r, _ := prepFork(t, policy, nil,
				map[string]string{"fork.txt": lines("fork")},
				map[string]string{"u.txt": lines("u")})
			if from == "checkout" {
				r.git("config", "user.name", "Bot")
				r.git("config", "user.email", "bot@example.com")
			}
			rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
			if rep.Outcome != report.Ready {
				t.Errorf("outcome %s: %+v", rep.Outcome, failing(rep))
			}
		})
	}
}
