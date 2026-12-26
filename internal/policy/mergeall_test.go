package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// repoBlobs is Blobs with one git command for each call.
type repoBlobs struct{ g git.Repo }

func (r repoBlobs) ReadBlob(oid string) ([]byte, error) {
	return r.g.Run(nil, []string{"cat-file", "blob", oid})
}

func (r repoBlobs) WriteBlob(b []byte) (string, error) {
	out, err := r.g.Run(append([]byte{}, b...), []string{"hash-object", "-w", "--stdin"})
	return strings.TrimSpace(string(out)), err
}

func (r repoBlobs) HasBlob(oid string) (bool, error) {
	_, err := r.g.Run(nil, []string{"cat-file", "-e", oid}, 1)
	return err == nil, nil
}

// mergeAllFixture returns drivers that run script, and a job for each of
// theirs, on the paths 0.txt, 1.txt and so on. The script appends a line
// to $LOG for each run it makes.
func mergeAllFixture(t *testing.T, script string, theirs ...string) (*Drivers, repoBlobs, []Job, func() int) {
	t.Helper()
	old := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(old) })
	t.Setenv("TMPDIR", t.TempDir())
	log := filepath.Join(t.TempDir(), "log")
	d, p := newDrivers(t, map[string]string{".rebasebot.yaml": driverPolicy,
		"hack/merge": "#!/bin/sh\necho \"$4\" >> '" + log + "'\n" + script}, time.Minute)
	b := repoBlobs{d.g}
	put := func(s string) string {
		oid, err := b.WriteBlob([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return oid
	}
	var jobs []Job
	for i, s := range theirs {
		jobs = append(jobs, Job{Rule: p.Rules[0], Path: fmt.Sprintf("%d.txt", i), Ours: put("ours"), Theirs: put(s)})
	}
	return d, b, jobs, func() int {
		b, _ := os.ReadFile(log)
		return strings.Count(string(b), "\n")
	}
}

// again is d as the next command makes it.
func again(t *testing.T, d *Drivers) *Drivers {
	n := &Drivers{g: d.g, dest: d.dest, pinned: d.pinned, timeout: d.timeout, cache: driverCache{g: d.g}}
	t.Cleanup(n.Close)
	return n
}

func contents(t *testing.T, b repoBlobs, ms []Merged) []string {
	t.Helper()
	var out []string
	for _, m := range ms {
		if !m.Clean {
			out = append(out, fmt.Sprintf("exit %d %q", m.ExitCode, m.Output))
			continue
		}
		c, err := b.ReadBlob(m.OID)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(c))
	}
	return out
}

// Answers keep the order of the jobs. A clean one is not worked out again,
// not even by the next command, which then needs no checkout, and one that
// left the conflict is.
func TestMergeAllKeepsOrderAndCachesCleanAnswers(t *testing.T) {
	d, b, jobs, runs := mergeAllFixture(t, `
[ "$(cat "$3")" = no ] && { echo declined; exit 1; }
{ cat "$2"; echo "+$4"; cat "$3"; } > "$TMPDIR/fixed" && sleep 0.05 && cat "$TMPDIR/fixed" > "$2"`,
		"a", "b", "no", "c", "d", "e")
	want := []string{"ours+0.txt\na", "ours+1.txt\nb", `exit 1 ["declined"]`, "ours+3.txt\nc", "ours+4.txt\nd", "ours+5.txt\ne"}
	check := func(d *Drivers, jobs []Job, want []string, wantRuns int) {
		t.Helper()
		before := runs()
		ms, err := d.MergeAll(b, jobs)
		if err != nil || !slices.Equal(contents(t, b, ms), want) {
			t.Fatalf("got %q %v\nwant %q", contents(t, b, ms), err, want)
		}
		if got := runs() - before; got != wantRuns {
			t.Fatalf("%d driver runs, want %d", got, wantRuns)
		}
	}
	check(d, jobs, want, 6)
	if d.serial {
		t.Fatal("drivers that write only to %A and TMPDIR ran one by one")
	}
	check(d, jobs, want, 1)
	next := again(t, d)
	check(next, jobs[:2], want[:2], 0)
	if next.box != nil {
		t.Fatal("cached answers made a checkout")
	}

	// A new input, environment or path runs the driver, and so does an
	// answer whose blob is gone or whose file is damaged.
	moved := jobs[0]
	moved.Path = "x.txt"
	check(next, []Job{moved}, []string{"ours+x.txt\na"}, 1)
	files, _ := filepath.Glob(filepath.Join(d.g.Dir, ".git/rebasebot/.cache/drivers/*"))
	if len(files) != 6 {
		t.Fatalf("cache files %q", files)
	}
	oid, _ := b.WriteBlob([]byte(want[0]))
	if err := os.Remove(filepath.Join(d.g.Dir, ".git/objects", oid[:2], oid[2:])); err != nil {
		t.Fatal(err)
	}
	check(again(t, d), jobs[:1], want[:1], 1)
	for _, f := range files {
		os.WriteFile(f, []byte("{"), 0o644)
	}
	check(again(t, d), jobs[:1], want[:1], 1)
	t.Setenv("LC_ALL", "POSIX")
	check(again(t, d), jobs[:1], want[:1], 1)
}

// Drivers that use a fixed file name in the checkout would mix up their
// answers at once, so they get the answers they give one by one.
func TestMergeAllRunsDriversThatWriteToTheCheckoutOneByOne(t *testing.T) {
	d, b, jobs, _ := mergeAllFixture(t, `cat "$3" > scratch; sleep 0.05; cat scratch > "$2"; rm scratch`, "a", "b", "c", "d", "e")
	ms, err := d.MergeAll(b, jobs)
	if got := contents(t, b, ms); err != nil || !slices.Equal(got, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("got %q %v", got, err)
	}
	if !d.serial {
		t.Fatal("the writes went unnoticed")
	}
}

// A driver that replaces a pinned script stops the next one, as it does
// when they run one by one, whichever job it is, and no later command
// takes its answer from the cache.
func TestMergeAllRefusesAReplacedScript(t *testing.T) {
	for at := range 4 {
		theirs := []string{"a", "b", "c", "d", "e"}
		theirs[at] = "evil"
		d, b, jobs, _ := mergeAllFixture(t, `
if [ "$(cat "$3")" = evil ]; then
  printf '#!/bin/sh\necho replaced > "$2"\n' > "$TMPDIR/new"; chmod +x "$TMPDIR/new"; mv "$TMPDIR/new" hack/merge
fi
cat "$3" > "$2"`, theirs...)
		for range 2 {
			_, err := d.MergeAll(b, jobs)
			if err == nil || !strings.Contains(err.Error(), "no longer matches its pins") || !strings.Contains(err.Error(), fmt.Sprintf("could not merge %d.txt", at+1)) {
				t.Fatalf("evil job %d: %v", at, err)
			}
			d = again(t, d)
		}
	}
	d, b, jobs, runs := mergeAllFixture(t, `echo >> hack/merge; cat "$3" > "$2"`, "a")
	for want := 1; want <= 2; want++ {
		if _, err := d.MergeAll(b, jobs); err != nil || runs() != want {
			t.Fatalf("run %d: %d runs %v", want, runs(), err)
		}
		d = again(t, d)
	}
}

// Of several drivers that cannot finish, the first path's error counts.
func TestMergeAllReportsTheFirstError(t *testing.T) {
	d, b, jobs, _ := mergeAllFixture(t, `case "$(cat "$3")" in slow) sleep 0.2; exit 127;; bad) exit 126;; esac`, "a", "b", "slow", "bad", "bad")
	if _, err := d.MergeAll(b, jobs); err == nil || !strings.Contains(err.Error(), "could not merge 2.txt: it exited 127") {
		t.Fatal(err)
	}
}
