package replay

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// files maps paths to contents. A tree in a stack is the one before it
// with these changes, and the content "-" deletes the path.
type files map[string]string

// stack writes a tree per step and returns them as carries on the first.
func stack(t *testing.T, steps ...files) (git.Repo, string, []report.Carry) {
	t.Helper()
	g := git.Repo{Dir: t.TempDir()}
	run := func(stdin string, args ...string) string {
		out, err := g.RunEnv([]string{"GIT_INDEX_FILE=" + filepath.Join(g.Dir, "index")}, []byte(stdin), args)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	run("", "init", "-q", "--bare", "--object-format=sha1")
	var trees []string
	for _, step := range steps {
		for path, body := range step {
			if body == "-" {
				run("0 0000000000000000000000000000000000000000\t"+path+"\n", "update-index", "--index-info")
			} else {
				run("", "update-index", "--add", "--cacheinfo", "100644,"+run(body, "hash-object", "-w", "--stdin")+","+path)
			}
		}
		trees = append(trees, run("", "write-tree"))
	}
	var cs []report.Carry
	for i, tree := range trees[1:] {
		cs = append(cs, report.Carry{SHA: fmt.Sprintf("c%d", i+1), BaseTree: trees[i], Tree: tree})
	}
	return g, trees[0], cs
}

// lines joins its words into one line each.
func lines(words string) string {
	return strings.Join(strings.Fields(words), "\n") + "\n"
}

// The first carry is always the one left out.
func TestWithout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []files
		want  files
		over  string
	}{
		{
			name:  "neighbouring lines are told apart",
			steps: []files{{"f": lines("a b c d")}, {"f": lines("a B c d")}, {"f": lines("a B C d")}},
			want:  files{"f": lines("a b C d")},
			over:  "[]",
		},
		{
			name:  "an added line below a changed one",
			steps: []files{{"f": lines("a b")}, {"f": lines("a B")}, {"f": lines("a B c")}},
			want:  files{"f": lines("a b c")},
			over:  "[]",
		},
		{
			name:  "a file whose last line has no newline",
			steps: []files{{"f": "a\nb\nc"}, {"f": "a\nB\nc"}, {"f": "a\nB\nC"}},
			want:  files{"f": "a\nb\nC"},
			over:  "[]",
		},
		{
			name:  "an addition below a last line that got its newline",
			steps: []files{{"f": "a\nb"}, {"f": lines("a b")}, {"f": lines("a b x")}},
			want:  files{"f": lines("a b x")},
			over:  "[]",
		},
		{
			name:  "additions below a last line without a newline",
			steps: []files{{"f": "a\nb"}, {"f": lines("a b d")}, {"f": lines("a b d x")}},
			want:  files{"f": lines("a b x")},
			over:  "[]",
		},
		{
			name:  "a line both changed",
			steps: []files{{"f": lines("a b c d e"), "g": "1\n"}, {"f": lines("a B c D e"), "g": "2\n"}, {"f": lines("a BB c D e")}},
			want:  files{"f": lines("a BB c d e"), "g": "1\n"},
			over:  "[{c2 [f] map[f:[b BB]]}]",
		},
		{
			name:  "additions one below the other",
			steps: []files{{"f": lines("a b")}, {"f": lines("a b x")}, {"f": lines("a b x y")}},
			want:  files{"f": lines("a b y")},
			over:  "[]",
		},
		{
			name:  "an addition where the left-out carry deleted",
			steps: []files{{"f": lines("a b c")}, {"f": lines("a c")}, {"f": lines("a x c")}},
			want:  files{"f": lines("a x c")},
			over:  "[{c2 [f] map[f:[b x]]}]",
		},
		{
			name:  "a change to a file the left-out carry added",
			steps: []files{{"g": "1\n"}, {"f": lines("a b"), "g": "2\n"}, {"f": lines("a B")}},
			want:  files{"f": lines("a B"), "g": "1\n"},
			over:  "[{c2 [f] map[]}]",
		},
		{
			name:  "a deletion of a file the left-out carry changed",
			steps: []files{{"f": lines("a b"), "g": "1\n"}, {"f": lines("a B"), "g": "2\n"}, {"f": "-"}},
			want:  files{"g": "1\n"},
			over:  "[{c2 [f] map[]}]",
		},
		{
			name: "a rename of a file the left-out carry added",
			steps: []files{
				{"g": "1\n"},
				{"old": lines("a b c d e f g h"), "g": "2\n"},
				{"old": "-", "new": lines("a b c d e f g H")},
			},
			want: files{"new": lines("a b c d e f g H"), "g": "1\n"},
			over: "[{c2 [new old] map[]}]",
		},
		{
			name: "a file in a directory the left-out carry renamed",
			steps: []files{
				{"d/1": lines("a b c d"), "d/2": lines("e f g h"), "g": "1\n"},
				{"d/1": "-", "d/2": "-", "n/1": lines("a b c d"), "n/2": lines("e f g h"), "g": "2\n"},
				{"n/3": lines("i j k l")},
			},
			want: files{"d/1": lines("a b c d"), "d/2": lines("e f g h"), "n/3": lines("i j k l"), "g": "1\n"},
			over: "[{c2 [d/3 n/3] map[]}]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, start, cs := stack(t, tc.steps...)
			tree, over, err := Without(g, start, cs, func(c report.Carry) bool { return c.SHA == "c1" })
			if err != nil {
				t.Fatal(err)
			}
			got := files{}
			out, err := g.Lines("ls-tree", "-r", "--name-only", tree)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range out {
				b, err := g.Run(nil, []string{"cat-file", "blob", tree + ":" + p})
				if err != nil {
					t.Fatal(err)
				}
				got[p] = string(b)
			}
			if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", tc.want) {
				t.Errorf("tree has %q, want %q", got, tc.want)
			}
			if fmt.Sprint(over) != tc.over {
				t.Errorf("overlaps are %v, want %s", over, tc.over)
			}
		})
	}
}

// Leaving nothing out rebuilds the last carry's tree.
func TestWithoutNothing(t *testing.T) {
	g, start, cs := stack(t, files{"f": lines("a b c")}, files{"f": lines("a B c")}, files{"f": lines("a BB c"), "g": "1\n"})
	tree, over, err := Without(g, start, cs, func(report.Carry) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if tree != cs[1].Tree || len(over) != 0 {
		t.Errorf("got %s with overlaps %v, want %s", tree, over, cs[1].Tree)
	}
}

func TestCombine(t *testing.T) {
	base := []string{"a\n", "b\n", "c\n"}
	for _, tc := range []struct {
		name              string
		ours, theirs      []edit
		merged, contested string
	}{
		{"no edits", nil, nil, "a b c", ""},
		{"neighbours", []edit{{1, 2, []string{"B\n"}}}, []edit{{0, 1, []string{"A\n"}}}, "A B c", ""},
		{"an insertion between two changes", []edit{{0, 1, []string{"A\n"}}, {1, 2, []string{"B\n"}}}, []edit{{1, 1, []string{"x\n"}}}, "A x B c", ""},
		{"the same edit", []edit{{1, 2, []string{"B\n"}}}, []edit{{1, 2, []string{"B\n"}}}, "a B c", ""},
		{"one line two ways", []edit{{1, 2, []string{"B\n"}}}, []edit{{1, 2, []string{"BB\n"}}}, "a BB c", "B BB"},
		{"overlapping", []edit{{0, 2, []string{"A\n"}}}, []edit{{1, 3, []string{"C\n"}}}, "a C", "A c a C"},
		{"two insertions at one place", []edit{{3, 3, []string{"x\n"}}}, []edit{{3, 3, []string{"y\n"}}}, "a b c y", "x y"},
		{"an insertion inside a deletion", []edit{{0, 3, nil}}, []edit{{1, 1, []string{"x\n"}}}, "a x b c", "a x b c"},
		{"an insertion at the edge of a clash", []edit{{1, 2, []string{"B\n"}}}, []edit{{1, 1, []string{"x\n"}}, {1, 2, []string{"BB\n"}}}, "a x BB c", "B BB"},
		{"a clash beside a neighbour", []edit{{0, 1, []string{"A\n"}}, {2, 3, []string{"C\n"}}}, []edit{{2, 3, []string{"CC\n"}}}, "A b CC", "C CC"},
	} {
		merged, contested := combine(base, tc.ours, tc.theirs)
		if got := strings.Join(strings.Fields(strings.Join(merged, "")), " "); got != tc.merged || strings.Join(contested, " ") != tc.contested {
			t.Errorf("%s: merged %q with %q contested, want %q with %q", tc.name, got, contested, tc.merged, tc.contested)
		}
	}
}
