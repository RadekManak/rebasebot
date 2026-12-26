package main

import (
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// A repository's command can commit with the identity that the job gave Git
// in the environment.
func TestCommandsHaveTheJobsGitIdentity(t *testing.T) {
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
	rep, _ := r.json("sync", "--onto", "upstream", "--no-publish")
	if rep.Outcome != report.Ready {
		t.Errorf("outcome %s: %+v", rep.Outcome, failing(rep))
	}
}
