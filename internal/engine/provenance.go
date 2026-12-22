package engine

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// tracer checks the locations an analyzer cites and says where each cited
// line came from and where it is in the candidate head. It reads Git only
// for the files and lines cited.
type tracer struct {
	g     git.Repo
	r     *report.Report
	files map[[2]string]file
	moves map[[2]string][]hunk
	// known says which commits it can name, built at the first use.
	known *known
}

// file is a cited file's blob and lines, or why it cannot be cited.
type file struct {
	oid, why string
	lines    []string
}

// known sorts the candidate's commits by what they hold.
type known struct {
	// carries maps a commit to the original downstream commits in it.
	carries map[string][]string
	// replay holds the commits a replay wrote on its synthetic merge.
	replay map[string]bool
	// upstream is the range being synced, and downstream the destination
	// commits outside upstream.
	upstream, downstream map[string]bool
	// shallow holds commits whose parents this clone does not have, which
	// blame would name for every older line.
	shallow map[string]bool
}

func newTracer(g git.Repo, r *report.Report) *tracer {
	return &tracer{g: g, r: r, files: map[[2]string]file{}, moves: map[[2]string][]hunk{}}
}

// foreign returns the IDs that do not name a commit the head contains.
// The head contains every pinned input and everything the sync wrote.
func (t *tracer) foreign(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	b, err := t.g.Run([]byte(strings.Join(ids, "\n")+"\n"), []string{"cat-file", "--batch-check=%(objecttype)"})
	if err != nil {
		return nil, err
	}
	var commits []string
	for i, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "commit" {
			commits = append(commits, ids[i])
		} else {
			out[ids[i]] = true
		}
	}
	b, err = t.g.Run([]byte(strings.Join(commits, "\n")+"\n^"+t.r.Head+"\n"), []string{"rev-list", "--stdin"})
	if err != nil {
		return nil, err
	}
	for _, c := range strings.Fields(string(b)) {
		if slices.Contains(commits, c) {
			out[c] = true
		}
	}
	return out, nil
}

// maxCitedFile bounds the files a note can cite.
const maxCitedFile = 16 << 20

// at reads a file as a commit has it.
func (t *tracer) at(commit, path string) (file, error) {
	key := [2]string{commit, path}
	if f, ok := t.files[key]; ok {
		return f, nil
	}
	f, err := t.read(commit, path)
	if err == nil {
		t.files[key] = f
	}
	return f, err
}

func (t *tracer) read(commit, path string) (file, error) {
	missing := file{why: fmt.Sprintf("cites %s, but %s has no file %s", quoted(path), short(commit), quoted(path))}
	if !repoPath(path) {
		return missing, nil
	}
	entry, err := policy.Entry(t.g, commit, path)
	if err != nil {
		return file{}, err
	}
	fs := strings.Fields(entry)
	if len(fs) != 3 || fs[1] != "blob" || fs[0] == "120000" {
		return missing, nil
	}
	size, err := t.g.Out("cat-file", "-s", fs[2])
	if err != nil {
		return file{}, err
	}
	if n, _ := strconv.Atoi(size); n > maxCitedFile {
		return file{why: fmt.Sprintf("cites %s, which is %d bytes; at most %d are read", quoted(path), n, maxCitedFile)}, nil
	}
	b, err := t.g.Run(nil, []string{"cat-file", "blob", fs[2]})
	if err != nil {
		return file{}, err
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return file{why: "cites lines of " + quoted(path) + ", which is a binary file"}, nil
	}
	f := file{oid: fs[2]}
	if len(b) > 0 {
		f.lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	return f, nil
}

// check explains why a location does not exist, or returns empty.
func (t *tracer) check(c report.Cite) (string, error) {
	f, err := t.at(c.Commit, c.Path)
	if err != nil || f.why != "" {
		return f.why, err
	}
	if c.EndLine > len(f.lines) {
		return fmt.Sprintf("cites line %d of %s, which has %d lines in %s", c.EndLine, quoted(c.Path), len(f.lines), short(c.Commit)), nil
	}
	return "", nil
}

// trace fills in where a valid location's lines came from and where they
// are in the head.
func (t *tracer) trace(c *report.Cite) error {
	if err := t.load(); err != nil {
		return err
	}
	c.Origins = t.origins(*c)
	head, err := t.inHead(*c)
	c.Head = head
	return err
}

// load sorts the commits blame can name.
func (t *tracer) load() error {
	if t.known != nil {
		return nil
	}
	r := t.r
	k := &known{carries: map[string][]string{}, shallow: map[string]bool{}}
	for _, c := range r.Plan.Carries {
		if c.Kind != report.KindMerge {
			k.carries[c.SHA] = []string{c.SHA}
		}
	}
	if !r.Plan.Merge() {
		for _, s := range survivors(r) {
			k.carries[s.Replayed] = append(k.carries[s.Replayed], s.Original)
		}
	}
	set := func(args ...string) (map[string]bool, error) {
		ls, err := t.g.Lines(append([]string{"rev-list"}, args...)...)
		m := make(map[string]bool, len(ls))
		for _, l := range ls {
			m[l] = true
		}
		return m, err
	}
	var err error
	if k.replay, err = set(r.SyncMerge + ".." + r.Head); err != nil {
		return err
	}
	if k.upstream, err = set(r.Inputs.Onto, "^"+r.Plan.SourceOld); err != nil {
		return err
	}
	if k.downstream, err = set(r.Inputs.DestTip, "^"+r.Inputs.Onto); err != nil {
		return err
	}
	path, err := t.g.Out("rev-parse", "--path-format=absolute", "--git-path", "shallow")
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(path); err == nil {
		for _, l := range strings.Fields(string(b)) {
			k.shallow[l] = true
		}
	}
	t.known = k
	return nil
}

// origins groups a location's lines by the commit Git blame names. Lines
// blame cannot trace are unknown.
func (t *tracer) origins(c report.Cite) []report.Span {
	unknown := []report.Span{{Line: c.Line, EndLine: c.EndLine, Origin: report.OriginUnknown}}
	r := t.r
	rev, replayed := c.Commit, false
	if !r.Plan.Merge() {
		// The synthetic merge of a replay has upstream's tree but both
		// parents, so blame stops there and goes on from upstream alone.
		if rev == r.SyncMerge {
			rev = r.Inputs.Onto
		} else if t.known.replay[rev] {
			rev, replayed = r.SyncMerge+".."+rev, true
		}
	}
	ls, err := t.blame(rev, c.Path, c.Line, c.EndLine)
	if err != nil {
		return unknown
	}
	var out []report.Span
	for i, l := range ls {
		if replayed && l.commit == r.SyncMerge {
			older, err := t.blame(r.Inputs.Onto, l.path, l.line, l.line)
			if err != nil {
				l = blamed{}
			} else {
				l = older[0]
			}
		}
		s := t.name(l.commit)
		s.Line, s.EndLine = c.Line+i, c.Line+i
		if n := len(out); n > 0 && out[n-1].Origin == s.Origin && out[n-1].Commit == s.Commit {
			out[n-1].EndLine = s.EndLine
			continue
		}
		out = append(out, s)
	}
	return out
}

// name says what kind of commit wrote a line.
func (t *tracer) name(commit string) report.Span {
	r, k := t.r, t.known
	s := report.Span{Commit: commit}
	switch {
	case commit == "" || k.shallow[commit]:
		return report.Span{Origin: report.OriginUnknown}
	case commit == r.RegenCommit:
		s.Origin = report.OriginRegenerate
	case commit == r.RefreshCommit:
		s.Origin = report.OriginRefresh
	case commit == r.SyncMerge:
		s.Origin = report.OriginMerge
	case k.carries[commit] != nil:
		s.Origin, s.Carries = report.OriginCarry, k.carries[commit]
	case k.upstream[commit]:
		s.Origin = report.OriginUpstream
	case r.Plan.Merge() && k.downstream[commit]:
		// A merge plans no carries, so the downstream commit stands for
		// itself.
		s.Origin, s.Carries = report.OriginCarry, []string{commit}
	case k.downstream[commit] && t.isMerge(commit):
		s.Origin = report.OriginMerge
	default:
		s.Origin = report.OriginHistory
	}
	return s
}

func (t *tracer) isMerge(commit string) bool {
	ls, err := t.g.Lines("rev-list", "--no-walk", "--parents", "-n1", commit)
	return err == nil && len(ls) == 1 && len(strings.Fields(ls[0])) > 2
}

// blamed is the commit that last changed a line, and the line's place
// there.
type blamed struct {
	commit, path string
	line         int
}

// blame traces lines from to to of a file. It ignores the caller's own
// blame settings and text converters.
func (t *tracer) blame(rev, path string, from, to int) ([]blamed, error) {
	b, err := t.g.Run(nil, []string{"-c", "blame.ignoreRevsFile=", "blame", "--no-textconv", "--line-porcelain", "-L", fmt.Sprintf("%d,%d", from, to), rev, "--", path})
	if err != nil {
		return nil, err
	}
	var out []blamed
	var cur blamed
	for _, l := range strings.Split(string(b), "\n") {
		switch f := strings.Fields(l); {
		case strings.HasPrefix(l, "\t"):
			out = append(out, cur)
			cur = blamed{}
		case cur.commit == "" && len(f) >= 3 && fullID.MatchString(f[0]):
			cur.commit = f[0]
			if cur.line, err = strconv.Atoi(f[1]); err != nil {
				return nil, err
			}
		case strings.HasPrefix(l, "filename "):
			cur.path = strings.TrimPrefix(l, "filename ")
		}
	}
	if len(out) != to-from+1 {
		return nil, fmt.Errorf("git blame traced %d of %d lines", len(out), to-from+1)
	}
	return out, nil
}

// hunk is one change between two versions of a file: old lines from+1 to
// from+cut become new lines to+1 to to+added.
type hunk struct{ from, cut, to, added int }

// inHead finds a location's lines in the head's version of the file. It
// answers only when all of them are there unchanged and together, and the
// lines beside them leave one place they can be. Text that repeats could
// be matched elsewhere, so it names no place then.
func (t *tracer) inHead(c report.Cite) (*report.Place, error) {
	here := &report.Place{Path: c.Path, Line: c.Line, EndLine: c.EndLine}
	was, err := t.at(c.Commit, c.Path)
	if err != nil {
		return nil, err
	}
	now, err := t.at(t.r.Head, c.Path)
	if err != nil || now.why != "" {
		return nil, err
	}
	if was.oid == now.oid {
		return here, nil
	}
	hs, err := t.diff(was.oid, now.oid)
	if err != nil {
		return nil, err
	}
	// lo and hi bound the unchanged run of old lines around the range.
	lo, hi, shift := 1, len(was.lines), 0
	for _, h := range hs {
		if h.from+h.cut < c.Line {
			lo, shift = h.from+h.cut+1, h.to+h.added-h.from-h.cut
			continue
		}
		hi = h.from
		break
	}
	if c.Line < lo || c.EndLine > hi {
		return nil, nil
	}
	for _, run := range [][]string{was.lines[lo-1 : c.EndLine], was.lines[c.Line-1 : hi]} {
		if times(was.lines, run) != 1 || times(now.lines, run) != 1 {
			return nil, nil
		}
	}
	here.Line, here.EndLine = c.Line+shift, c.EndLine+shift
	return here, nil
}

// times counts where run occurs in lines, up to two.
func times(lines, run []string) int {
	n := 0
	for i := 0; i+len(run) <= len(lines) && n < 2; i++ {
		if slices.Equal(lines[i:i+len(run)], run) {
			n++
		}
	}
	return n
}

// diff lists the changes between two blobs.
func (t *tracer) diff(was, now string) ([]hunk, error) {
	key := [2]string{was, now}
	if hs, ok := t.moves[key]; ok {
		return hs, nil
	}
	b, err := t.g.Run(nil, []string{"diff", "-U0", "--text", "--no-ext-diff", "--no-textconv", "--no-color", "--diff-algorithm=histogram", "--inter-hunk-context=0", was, now})
	if err != nil {
		return nil, err
	}
	hs := []hunk{}
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(l, "@@ -") {
			continue
		}
		f := strings.Fields(l)
		if len(f) < 4 {
			return nil, fmt.Errorf("cannot read the hunk header %q", l)
		}
		var h hunk
		for _, side := range []struct {
			s        string
			at, size *int
		}{{f[1][1:], &h.from, &h.cut}, {f[2][1:], &h.to, &h.added}} {
			at, size, sized := strings.Cut(side.s, ",")
			n := 1
			if sized {
				if n, err = strconv.Atoi(size); err != nil {
					return nil, err
				}
			}
			a, err := strconv.Atoi(at)
			if err != nil {
				return nil, err
			}
			// An empty side names the line before the change.
			if n > 0 {
				a--
			}
			*side.at, *side.size = a, n
		}
		hs = append(hs, h)
	}
	t.moves[key] = hs
	return hs, nil
}
