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

// mark makes a driver note when it starts and ends, and peak reads the
// largest number that ran at once. The marks go beside the checkout.
const mark = `
echo start >> ../marks; sleep 0.3; cat "$3" > "$2"; echo end >> ../marks
`

func peak(t *testing.T, d *Drivers) int {
	t.Helper()
	f := filepath.Join(d.box.root, "marks")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	now, most := 0, 0
	for _, l := range strings.Fields(string(b)) {
		if l == "start" {
			now++
		} else {
			now--
		}
		most = max(most, now)
	}
	return most
}

func mustMerge(t *testing.T, d *Drivers, b repoBlobs, jobs []Job, want ...string) {
	t.Helper()
	ms, err := d.MergeAll(b, jobs)
	if got := contents(t, b, ms); err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
}

// A driver runs alone only the first time. Later calls run every job at
// once, and still notice a write to the checkout.
func TestMergeAllWarmsUpADriverOnce(t *testing.T) {
	d, b, jobs, runs := mergeAllFixture(t, `
[ "$(cat "$3")" = write ] && echo x > left
[ -e left ] && [ "$(cat "$3")" = look ] && { printf saw > "$2"; exit 0; }`+mark,
		"a", "b", "c", "d", "e", "f", "g", "write", "look", "h")
	mustMerge(t, d, b, jobs[:4], "a", "b", "c", "d")
	if got := peak(t, d); got != 3 {
		t.Fatalf("%d drivers at once in the first call, want 3 after one alone", got)
	}
	box, watch := d.box, d.watch
	mustMerge(t, d, b, jobs[4:7], "e", "f", "g")
	if got := peak(t, d); got != 3 {
		t.Fatalf("%d drivers at once in the second call, want all 3", got)
	}
	if d.box != box || d.watch != watch || d.serial {
		t.Fatal("the second call did not reuse the checkout and its watch")
	}
	before := runs()
	mustMerge(t, d, b, jobs[7:], "write", "saw", "h")
	if !d.serial || d.box == box {
		t.Fatal("a write in a later call went unnoticed")
	}
	if got := peak(t, d); got != 1 {
		t.Fatalf("%d drivers at once after a write, want 1", got)
	}
	if got := runs() - before; got != 6 {
		t.Fatalf("%d driver runs, want 3 at once and 3 again", got)
	}
}

// A second driver has a first run of its own, whatever calls came before,
// so a file it writes once does not make later runs serial.
func TestMergeAllWarmsUpEachDriver(t *testing.T) {
	for _, single := range []bool{false, true} {
		d, b, jobs, _ := mergeAllFixture(t, `
[ "$5" = second ] && { [ -e cached ] || echo x > cached; }`+mark,
			"a", "b", "c", "d", "e", "f", "g", "h", "i", "j")
		for i := 3; i < 7; i++ {
			jobs[i].Rule.Driver = "./hack/merge %O %A %B %P second"
		}
		mustMerge(t, d, b, jobs[:3], "a", "b", "c")
		peak(t, d)
		if single {
			mustMerge(t, d, b, jobs[3:4], "d")
			mustMerge(t, d, b, jobs[7:], "h", "i", "j")
			if d.serial {
				t.Fatal("the first write of a single job made later drivers serial")
			}
			continue
		}
		mustMerge(t, d, b, jobs[3:7], "d", "e", "f", "g")
		if got := peak(t, d); got != 3 || d.serial {
			t.Fatalf("%d of the second driver at once, serial %v, want 3 after one alone", got, d.serial)
		}
		mustMerge(t, d, b, jobs[7:], "h", "i", "j")
		if got := peak(t, d); got != 3 || d.serial {
			t.Fatalf("%d at once back on the first driver, serial %v, want 3", got, d.serial)
		}
	}
}

func TestWatchNoticesChanges(t *testing.T) {
	for name, change := range map[string]func(root string) error{
		"nothing":            func(string) error { return nil },
		"added file":         func(r string) error { return os.WriteFile(filepath.Join(r, "a/b/new"), nil, 0o644) },
		"added directory":    func(r string) error { return os.Mkdir(filepath.Join(r, "a/empty/new"), 0o755) },
		"removed file":       func(r string) error { return os.Remove(filepath.Join(r, "a/b/file")) },
		"removed directory":  func(r string) error { return os.Remove(filepath.Join(r, "a/empty")) },
		"changed size":       func(r string) error { return os.WriteFile(filepath.Join(r, "a/b/file"), []byte("longer"), 0o644) },
		"same size":          func(r string) error { return os.WriteFile(filepath.Join(r, "a/b/file"), []byte("new"), 0o644) },
		"file mode":          func(r string) error { return os.Chmod(filepath.Join(r, "a/b/file"), 0o755) },
		"directory mode":     func(r string) error { return os.Chmod(filepath.Join(r, "a/empty"), 0o700) },
		"directory time":     func(r string) error { return os.Chtimes(filepath.Join(r, "a/empty"), time.Now(), time.Now()) },
		"file in the root":   func(r string) error { return os.WriteFile(filepath.Join(r, "new"), nil, 0o644) },
		"replaced dead link": func(r string) error { l := filepath.Join(r, "link"); os.Remove(l); return os.Symlink("elsewhere", l) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, err := range []error{
				os.MkdirAll(filepath.Join(root, "a/b"), 0o755),
				os.Mkdir(filepath.Join(root, "a/empty"), 0o755),
				os.WriteFile(filepath.Join(root, "a/b/file"), []byte("old"), 0o644),
				os.Symlink("nowhere", filepath.Join(root, "link")),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			past := time.Now().Add(-time.Hour)
			for _, p := range []string{"a/b/file", "a/b", "a/empty", "a", "."} {
				if err := os.Chtimes(filepath.Join(root, p), past, past); err != nil {
					t.Fatal(err)
				}
			}
			w, err := newWatch(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(w.paths) != 6 || len(w.seen) != 6 {
				t.Fatalf("watched %q", w.paths)
			}
			if err := change(root); err != nil {
				t.Fatal(err)
			}
			if got, want := w.changed(), name != "nothing"; got != want {
				t.Fatalf("changed = %v, want %v", got, want)
			}
		})
	}
	if _, err := newWatch(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Fatal("no error for a missing directory")
	}
}
