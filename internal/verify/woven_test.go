package verify

import (
	"strings"
	"testing"
)

// The fork adds blocks that end in the same line as a block that upstream
// takes out. A digit stands for a line of its own and a letter for one that
// repeats. The diffs pair the copies as they like, but the first result has
// the changes of both sides. The second lacks a line of the fork's.
func TestBothSidesAppliedRaiseNoFinding(t *testing.T) {
	t.Parallel()
	split := func(s string) []string { return strings.Split(s, "") }
	mode := entry{mode: "100644"}
	for result, quiet := range map[string]bool{"2a3a": true, "2aa": false} {
		q := &quad{e: [4]entry{mode, mode, mode, mode}, b: split("12a"), c: split("2aa3a"), p: split("12"), r: split(result)}
		if got := editsPresent("f", q); (len(got) == 0) != quiet {
			t.Errorf("%s: found %+v, want none: %v", result, got, quiet)
		}
	}
}
