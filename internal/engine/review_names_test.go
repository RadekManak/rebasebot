package engine_test

import (
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A rule that settles a conflict leaves nothing to decide, whatever bytes
// the file's name holds. The saved session, which cannot hold that name,
// checks out the same.
func TestSettledConflictOnAFileNameThatIsNotUTF8(t *testing.T) {
	t.Parallel()
	const name = "gen/caf\xe9.txt"
	body := func(edits map[int]string) file { return text("line", 20, edits) }
	base := tree{name: body(nil)}
	up := base.with(tree{name: body(map[int]string{3: "upstream"})})
	for _, policy := range []string{
		"rules:\n- {paths: ['gen/**'], as: owned}\n",
		"rules:\n- {paths: ['gen/**'], as: generated}\nregenerate:\n  run: 'true'\n  outputs: ['gen/**']\n",
		"rules:\n- {paths: ['gen/**'], as: driver, driver: 'cp %B %A'}\n",
	} {
		fork := base.with(tree{name: body(map[int]string{3: "fork"}), ".rebasebot.yaml": file{modeFile, policy}})
		dir := repository(t, base, []tree{up}, []tree{fork})
		r, err := engine.Sync(dir, "upstream", "sync", engine.SyncOptions{})
		if err != nil {
			t.Errorf("%s%v", policy, err)
		} else if r.Outcome != report.Ready {
			t.Errorf("%s%s: %s", policy, r.Outcome, r.Reason)
		} else if v, err := engine.Verify(dir, "", false); err != nil {
			t.Errorf("%sthe saved session does not verify: %v", policy, err)
		} else if v.Outcome != report.Ready {
			t.Errorf("%sthe saved session verifies as %s: %s\n%s", policy, v.Outcome, v.Reason, evidence(v))
		}
	}
}
