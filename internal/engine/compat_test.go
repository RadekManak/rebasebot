package engine_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// earlier unpacks testdata/<name>/session.tar.gz, which its make.sh wrote
// with an earlier build, and returns its fork and the session record in it.
// Files that name the directory it was written in name the new one, and the
// record's checksum follows.
func earlier(t *testing.T, name string) (string, *report.Report) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name, "session.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var was []byte
	var record string
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, h.Name)
		if h.Typeflag == tar.TypeDir {
			mkdir(t, path)
			continue
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "root" {
			was = b
			continue
		}
		b = bytes.ReplaceAll(b, was, []byte(root))
		if err := os.WriteFile(path, b, h.FileInfo().Mode().Perm()); err != nil {
			t.Fatal(err)
		}
		if filepath.Base(path) == "report.json" {
			record = path
		}
	}
	b := readFile(t, record)
	writeFile(t, record+".sha256", sha256Hex(b))
	var r report.Report
	if err := json.Unmarshal([]byte(b), &r); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "repo"), &r
}

// sameDecisions checks that got still holds every decision of was, in the
// same state.
func sameDecisions(t *testing.T, when string, was, got *report.Report) {
	t.Helper()
	if len(got.Decisions) < len(was.Decisions) {
		t.Fatalf("%s: %d decisions, had %d", when, len(got.Decisions), len(was.Decisions))
	}
	for i, d := range was.Decisions {
		if now := got.Decisions[i]; !reflect.DeepEqual(now, d) {
			t.Errorf("%s: decision changed from\n%+v\nto\n%+v", when, d, now)
		}
	}
}

// finish resolves the last conflict of the fixture and publishes. edit is
// written to the open repair first, unless it holds one already.
func finish(t *testing.T, dir, edit string, was *report.Report) {
	t.Helper()
	if edit != "" {
		n := must(t, dir, "next")
		writeFile(t, filepath.Join(n.Repair.Worktree, "c.txt"), edit)
	}
	r := must(t, dir, "continue")
	sameDecisions(t, "continue", was, r)
	if len(r.Decisions) != len(was.Decisions)+1 || !strings.Contains(run(t, dir, nil, "show", r.Head+":c.txt"), "upstream c, fork c") {
		t.Errorf("continue did not record the edit: %d decisions", len(r.Decisions))
	}
	r = must(t, dir, "publish")
	sameDecisions(t, "publish", was, r)
	if r.Publication.Revision != 2 || r.Publication.Number != 1 {
		t.Errorf("published revision %d of PR #%d, want revision 2 of PR #1", r.Publication.Revision, r.Publication.Number)
	}
	record := filepath.Join(r.Session.Dir, "report.json")
	if sum := readFile(t, record+".sha256"); sum != sha256Hex(readFile(t, record)) {
		t.Errorf("the checksum file holds %q, which an earlier build does not read", sum)
	}
}

// The sessions that build 1d428a3 saved and published hold their decisions
// in every later build: the t3code fork publishes with whatever build its
// workflow finds.
func TestSessionOfAnEarlierBuild(t *testing.T) {
	t.Parallel()
	const build = "session-1d428a3"
	// clone replaces the fork by a fresh clone of the repository it
	// published to, so only the published session is left.
	clone := func(t *testing.T) (string, *report.Report) {
		dir, was := earlier(t, build)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		run(t, filepath.Dir(dir), nil, "clone", "-q", "origin.git", "repo")
		return dir, was
	}
	const edit = "upstream c, fork c\n"

	t.Run("saved", func(t *testing.T) {
		t.Parallel()
		dir, was := earlier(t, build)
		if len(was.Decisions) != 3 || was.Repair == nil {
			t.Fatalf("the fixture holds %d decisions and repair %v", len(was.Decisions), was.Repair)
		}
		got, err := engine.LoadReport(dir, "")
		if err != nil {
			t.Fatal(err)
		}
		if digest(got) != digest(was) {
			t.Errorf("loading changed the session from\n%s\nto\n%s", digest(was), digest(got))
		}
		for _, c := range []string{"verify", "resume", "sync"} {
			r := must(t, dir, c)
			sameDecisions(t, c, was, r)
			if c == "sync" {
				r.Publication = was.Publication // A sync that does not publish starts without one.
			}
			if digest(r) != digest(was) {
				t.Errorf("%s changed the session from\n%s\nto\n%s", c, digest(was), digest(r))
			}
		}
		finish(t, dir, "", was)
	})
	t.Run("published", func(t *testing.T) {
		t.Parallel()
		dir, was := clone(t)
		r := must(t, dir, "resume")
		sameDecisions(t, "resume", was, r)
		if r.Head != was.Head || r.FinalTree != was.FinalTree {
			t.Errorf("resume gave head %s tree %s, want %s %s", r.Head, r.FinalTree, was.Head, was.FinalTree)
		}
		sameDecisions(t, "verify", was, must(t, dir, "verify"))
		finish(t, dir, edit, was)
	})
	t.Run("published, onto a newer upstream", func(t *testing.T) {
		t.Parallel()
		dir, was := clone(t)
		run(t, dir, nil, "branch", "-q", "upstream", "origin/upstream")
		newerUpstream(t, dir)
		r := must(t, dir, "resume", "upstream")
		sameDecisions(t, "resume", was, r)
		if len(r.Decisions) != len(was.Decisions) || r.Inputs.Onto == was.Inputs.Onto {
			t.Errorf("%d decisions onto %s", len(r.Decisions), r.Inputs.Onto)
		}
		finish(t, dir, edit, was)
	})
}

// A session of build 6a7647d has an accepted answer to a question that this
// build does not ask. Its resolution and its other answers hold, and the PR
// keeps its commits.
func TestSessionWithAnAnswerToAQuestionThatIsGone(t *testing.T) {
	t.Parallel()
	const build = "session-6a7647d"
	for _, from := range []string{"saved", "published"} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			dir, was := earlier(t, build)
			if from == "published" {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				run(t, filepath.Dir(dir), nil, "clone", "-q", "origin.git", "repo")
				run(t, dir, nil, "branch", "-q", "upstream", "origin/upstream")
			}
			if len(was.Decisions) != 6 || was.Outcome != report.Ready {
				t.Fatalf("the fixture is %s with %d decisions", was.Outcome, len(was.Decisions))
			}
			sameDecisions(t, "resume", was, must(t, dir, "resume"))
			i := slices.IndexFunc(was.Decisions, func(d report.Decision) bool { return d.Flag != nil && d.Flag.Kind == "merged-itself-differs" })
			was.Decisions[i].Status, was.Decisions[i].Note = report.DecisionStale, report.NotReported
			holds := func(args ...string) *report.Report {
				t.Helper()
				r := must(t, dir, args...)
				sameDecisions(t, strings.Join(args, " "), was, r)
				if r.Outcome != report.Ready || r.FinalTree != was.FinalTree {
					t.Errorf("%s: %s (%s) with tree %s, want %s ready", args, r.Outcome, r.Reason, r.FinalTree, was.FinalTree)
				}
				return r
			}
			holds("verify")
			if r := holds("publish"); r.Head != was.Head || r.Publication.PublishedHead != was.Head || r.Publication.Number != 1 {
				t.Errorf("published %s as PR #%d, want %s as PR #1", r.Publication.PublishedHead, r.Publication.Number, was.Head)
			}
			newerUpstream(t, dir)
			holds("resume", "upstream")
			if r := holds("publish"); r.Head == was.Head || r.Publication.PublishedHead != r.Head || r.Publication.Number != 1 {
				t.Errorf("published %s as PR #%d, want %s as PR #1", r.Publication.PublishedHead, r.Publication.Number, r.Head)
			}
		})
	}
}
