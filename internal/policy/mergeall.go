package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// Job is one path for a driver to merge. Base, Ours and Theirs are blob
// IDs as in Merge, empty for a side without the path.
type Job struct {
	Rule               Rule
	Path               string
	Base, Ours, Theirs string
}

// Blobs reads and writes blobs of the caller's repository. ReadBlob must
// be safe for concurrent use.
type Blobs interface {
	ReadBlob(oid string) ([]byte, error)
	WriteBlob(b []byte) (string, error)
	HasBlob(oid string) (bool, error)
}

// MergeAll merges jobs and returns their answers in order, each clean one
// with its blob. It gives what running the drivers one after the other
// gives, with the error of the first job that fails, but takes an answer
// it has seen before from the cache and runs several drivers at once.
//
// Drivers share a checkout, so one that writes there could disturb the
// others. MergeAll looks for such writes, and where it finds one it drops
// the answers and merges the jobs again one by one in a new checkout.
func (d *Drivers) MergeAll(blobs Blobs, jobs []Job) ([]Merged, error) {
	out := make([]Merged, len(jobs))
	keys := make([]string, len(jobs))
	var todo []int
	for i, j := range jobs {
		if scripts, err := d.scripts(j.Rule.Driver); err == nil {
			keys[i] = driverKey(d.dest, j, scripts)
			m, ok, err := d.cache.get(blobs, keys[i])
			if err != nil {
				return nil, err
			}
			if ok {
				out[i] = m
				continue
			}
		}
		todo = append(todo, i)
	}
	if err := d.runAll(blobs, jobs, todo, out); err != nil {
		return nil, err
	}
	for _, i := range todo {
		if !out[i].Clean {
			continue
		}
		oid, err := blobs.WriteBlob(out[i].Content)
		if err != nil {
			return nil, err
		}
		out[i].OID = oid
		if out[i].intact && !d.serial {
			d.cache.put(keys[i], out[i])
		}
	}
	return out, nil
}

// runAll runs the drivers of the jobs that todo names and puts their
// answers in out.
func (d *Drivers) runAll(blobs Blobs, jobs []Job, todo []int, out []Merged) error {
	one := func(ctx context.Context, i int) error {
		j := jobs[i]
		var sides [3][]byte
		for k, oid := range []string{j.Base, j.Ours, j.Theirs} {
			if oid == "" {
				continue
			}
			b, err := blobs.ReadBlob(oid)
			if err != nil {
				return err
			}
			sides[k] = b
		}
		m, err := d.merge(ctx, j.Rule, j.Path, sides[0], sides[1], sides[2])
		out[i] = m
		return err
	}
	inTurn := func(todo []int) error {
		for _, i := range todo {
			if err := one(context.Background(), i); err != nil {
				return err
			}
		}
		return nil
	}
	warm := d.watch != nil && !slices.ContainsFunc(todo, func(i int) bool { return !d.warmed[jobs[i].Rule.Driver] })
	rest := todo
	if !warm {
		rest = todo[min(1, len(todo)):]
	}
	workers := min(driverWorkers(), len(rest))
	if d.serial || workers < 2 {
		if !warm {
			// What a new driver writes here is not a write by a later one.
			d.watch = nil
		}
		return inTurn(todo)
	}
	if !warm {
		// The first run of a driver is alone, so what it writes once for
		// all later runs, such as Python's __pycache__, does not count.
		if err := inTurn(todo[:1]); err != nil {
			return err
		}
		if d.watch == nil || d.watch.changed() {
			w, err := newWatch(d.box.src)
			if err != nil {
				return err
			}
			d.watch = w
		}
		if d.warmed == nil {
			d.warmed = map[string]bool{}
		}
		d.warmed[jobs[todo[0]].Rule.Driver] = true
	}
	err := atOnce(workers, rest, one)
	if errors.Is(err, ErrDriverInterrupted) {
		return err
	}
	if d.watch.changed() {
		d.Close()
		d.serial = true
		return inTurn(todo)
	}
	if err == nil {
		// Each of these drivers ran without a write to the checkout.
		for _, i := range rest {
			d.warmed[jobs[i].Rule.Driver] = true
		}
	}
	return err
}

// driverWorkers is how many drivers run at once. It is half as many again
// as there are processors, because a driver also waits for its files and a
// few jobs more than processors would otherwise need a second round.
func driverWorkers() int {
	n := runtime.GOMAXPROCS(0)
	return n + n/2
}

// atOnce calls one for each of todo on several workers and returns the
// error that comes first in todo's order. After an error or a signal it
// starts no more. Jobs start in order, so each one before a failed one ran.
func atOnce(workers int, todo []int, one func(context.Context, int) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make([]error, len(todo))
	var next atomic.Int64
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for !failed.Load() && ctx.Err() == nil {
				k := int(next.Add(1)) - 1
				if k >= len(todo) {
					return
				}
				if errs[k] = one(ctx, todo[k]); errs[k] != nil {
					failed.Store(true)
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ErrDriverInterrupted
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// watch notices writes to a directory tree by the size, mode and time of
// everything in it. A new or removed file changes its directory's time.
type watch struct {
	paths []string
	seen  []stamp
}

type stamp struct {
	mode fs.FileMode
	size int64
	time int64
}

func stampOf(fi fs.FileInfo) stamp {
	return stamp{fi.Mode(), fi.Size(), fi.ModTime().UnixNano()}
}

// newWatch walks the tree one level at a time. It stamps a directory
// before it reads its entries, so a file added in between shows later.
func newWatch(root string) (*watch, error) {
	fi, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	w := &watch{paths: []string{root}, seen: []stamp{stampOf(fi)}}
	type level struct {
		watch
		dirs []string
		err  error
	}
	for dirs := []string{root}; len(dirs) > 0; {
		found := make([]level, len(dirs))
		each(len(dirs), func(i int) {
			l := &found[i]
			var entries []fs.DirEntry
			entries, l.err = os.ReadDir(dirs[i])
			for _, e := range entries {
				p := filepath.Join(dirs[i], e.Name())
				var st stamp
				if fi, err := e.Info(); err == nil {
					st = stampOf(fi)
				}
				l.paths = append(l.paths, p)
				l.seen = append(l.seen, st)
				if e.IsDir() {
					l.dirs = append(l.dirs, p)
				}
			}
		})
		dirs = nil
		for _, l := range found {
			if l.err != nil {
				return nil, l.err
			}
			w.paths = append(w.paths, l.paths...)
			w.seen = append(w.seen, l.seen...)
			dirs = append(dirs, l.dirs...)
		}
	}
	return w, nil
}

// changed reports whether anything in the tree differs from what newWatch
// saw.
func (w *watch) changed() bool {
	var changed atomic.Bool
	each(len(w.paths), func(i int) {
		if changed.Load() {
			return
		}
		var now stamp
		if fi, err := os.Lstat(w.paths[i]); err == nil {
			now = stampOf(fi)
		}
		if now != w.seen[i] {
			changed.Store(true)
		}
	})
	return changed.Load()
}

// each calls f for 0 to n-1 on as many workers as there are processors.
func each(n int, f func(int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), n) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				f(i)
			}
		})
	}
	wg.Wait()
}

// cacheAge is how long a driver's answer is kept.
const cacheAge = 30 * 24 * time.Hour

// driverCache keeps clean answers of merge drivers, in memory and in files
// below the common git directory. An answer that cannot be kept or read
// back only costs another run.
type driverCache struct {
	g   git.Repo
	mem map[string]Merged
	dir string
}

// cacheEntry is the file that holds an answer.
type cacheEntry struct {
	Blob   string   `json:"blob"`
	Output []string `json:"output,omitempty"`
}

// driverKey names everything a run is given: the destination, the driver
// and its pinned scripts, the path, the three versions and the
// environment. Quoting keeps the parts apart, whatever bytes they hold.
func driverKey(dest string, j Job, scripts []Script) string {
	h := sha256.New()
	fmt.Fprintf(h, "driver 1\n%q\n%q\n%q\n%q\n", dest, j.Rule.Driver, []string{j.Path, j.Base, j.Ours, j.Theirs}, passed())
	for _, s := range scripts {
		fmt.Fprintf(h, "%q\n", s.Path)
		for _, l := range s.Chain {
			fmt.Fprintf(h, " %q\n", []string{l.Path, l.Mode, l.OID})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// folder is the directory of the files, or "". Its name starts with a dot
// because every other directory beside it is taken for a session.
func (c *driverCache) folder() string {
	if c.dir == "" {
		if d, err := c.g.GitDir(); err == nil {
			c.dir = filepath.Join(d, "rebasebot", ".cache", "drivers")
		}
	}
	return c.dir
}

// get returns the answer for key if its blob is still in the repository.
func (c *driverCache) get(blobs Blobs, key string) (Merged, bool, error) {
	m, ok := c.mem[key]
	if !ok {
		dir := c.folder()
		if dir == "" {
			return Merged{}, false, nil
		}
		var e cacheEntry
		b, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil || json.Unmarshal(b, &e) != nil || !git.IsObjectID(e.Blob) {
			return Merged{}, false, nil
		}
		m = Merged{Clean: true, OID: e.Blob, Output: e.Output}
	}
	ok, err := blobs.HasBlob(m.OID)
	return m, ok, err
}

func (c *driverCache) put(key string, m Merged) {
	dir := c.folder()
	if c.mem == nil {
		c.mem = map[string]Merged{}
		c.prune()
	}
	m.Content = nil
	c.mem[key] = m
	b, err := json.Marshal(cacheEntry{Blob: m.OID, Output: m.Output})
	if err != nil || dir == "" || os.MkdirAll(dir, 0o755) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if errors.Join(err, f.Close()) != nil || os.Rename(f.Name(), filepath.Join(dir, key)) != nil {
		os.Remove(f.Name())
	}
}

// prune removes old files.
func (c *driverCache) prune() {
	if c.folder() == "" {
		return
	}
	entries, _ := os.ReadDir(c.folder())
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > cacheAge {
			os.Remove(filepath.Join(c.folder(), e.Name()))
		}
	}
}
