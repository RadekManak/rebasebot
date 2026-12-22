package engine_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A person whose Git writes CRLF into working trees settles conflicts with
// Git in the repair worktree. What they commit elsewhere from such a file has
// the line endings of the side they took, and so must the resolution. A file
// they left alone keeps its bytes.
func TestResolutionKeepsLineEndingsWithAutocrlf(t *testing.T) {
	t.Parallel()
	lf := func(edits map[int]string) file { return text("line", 20, edits) }
	crlf := func(edits map[int]string) file {
		f := lf(edits)
		f.data = strings.ReplaceAll(f.data, "\n", "\r\n")
		return f
	}
	up, down := map[int]string{3: "upstream"}, map[int]string{3: "fork"}
	base := tree{"lf.txt": lf(nil), "crlf.txt": crlf(nil), "both.txt": crlf(nil), "alone.txt": crlf(nil)}
	onto := base.with(tree{"lf.txt": lf(up), "crlf.txt": crlf(up), "both.txt": crlf(map[int]string{1: "upstream"})})
	fork := base.with(tree{"lf.txt": lf(down), "crlf.txt": crlf(down), "both.txt": crlf(map[int]string{18: "fork"})})
	for _, settings := range [][]string{{"core.autocrlf=true"}, {"core.autocrlf=input"}, {"core.autocrlf=true", "core.safecrlf=true"}, {}} {
		dir := repository(t, base, []tree{onto}, []tree{fork})
		for _, s := range settings {
			k, v, _ := strings.Cut(s, "=")
			run(t, dir, nil, "config", k, v)
		}
		must(t, dir, "sync")
		n := must(t, dir, "next")
		// run ignores the person's settings, so call Git as they would.
		c := exec.Command("git", "checkout", "--theirs", "lf.txt", "crlf.txt")
		c.Dir, c.Env = n.Repair.Worktree, append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", settings, err, out)
		}
		r := must(t, dir, "continue")
		want := onto.with(tree{"lf.txt": lf(down), "crlf.txt": crlf(down), "both.txt": crlf(map[int]string{1: "upstream", 18: "fork"})})
		for p, f := range want {
			if got := run(t, dir, nil, "show", r.Results[0].FinalTree+":"+p); got != f.data {
				t.Errorf("%v: %s has %d CRLF line endings, want %d", settings, p, strings.Count(got, "\r\n"), strings.Count(f.data, "\r\n"))
			}
		}
	}
}
