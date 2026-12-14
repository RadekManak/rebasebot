package replay

import (
	"fmt"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/report"
)

// Squash and fixup join the group before them; everything else starts a
// group, and so does a fold with no group before it.
func TestGroups(t *testing.T) {
	pick, reword, squash, fixup := Shape{Op: report.ArrangePick}, Shape{Op: report.ArrangeReword}, Shape{Op: report.ArrangeSquash}, Shape{Op: report.ArrangeFixup}
	for _, tc := range []struct {
		shapes []Shape
		n      int
		want   string
	}{
		{nil, 3, "[[0] [1] [2]]"},
		{[]Shape{pick, fixup, squash, reword, squash}, 5, "[[0 1 2] [3 4]]"},
		{[]Shape{fixup, pick}, 2, "[[0] [1]]"},
		{[]Shape{pick, squash}, 3, "[[0 1] [2]]"},
	} {
		if got := fmt.Sprint(Groups(tc.shapes, tc.n)); got != tc.want {
			t.Errorf("Groups(%v, %d) = %s, want %s", tc.shapes, tc.n, got, tc.want)
		}
	}
}
