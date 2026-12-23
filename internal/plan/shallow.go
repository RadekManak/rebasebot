package plan

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Shallow refuses a clone whose history ends too early for the plan.
type Shallow struct{ Why string }

func (s *Shallow) Error() string {
	return "this clone is shallow, and " + s.Why + ", so upstream's commits could count as the fork's"
}

// Whole returns a Shallow error when the clone is shallow and ends where p
// needs more. Only then can a plan be wrong: a commit that both sides hold
// looks like one side's when the other's history is cut before it. Such a
// commit is older than the cut, and so is any commit beyond a cut on its
// own side. A clone deep enough for the last sync therefore passes.
func Whole(g git.Repo, p report.Plan) error {
	cut, err := g.Shallow()
	if err != nil || len(cut) == 0 {
		return err
	}
	own := make([]string, 0, len(p.Carries))
	for _, c := range p.Carries {
		own = append(own, c.SHA)
	}
	if p.Merge() {
		if own, err = g.Lines("rev-list", p.DestTip, "^"+p.SourceNew); err != nil {
			return err
		}
	}
	if err := whole(g, cut, own, p.SourceNew, p.SourceOld); err != nil {
		return err
	}
	// What only the old upstream has leaves the fork, so it is told apart too.
	old, err := g.Lines("rev-list", p.SourceOld, "^"+p.SourceNew)
	if err != nil {
		return err
	}
	return whole(g, cut, old, p.SourceNew)
}

// parted returns a Shallow error when the clone ends before the two sides of
// a merge meet. What the merge took out of one of them does not show then.
func parted(g git.Repo, s Sync) error {
	cut, err := g.Shallow()
	if err != nil || len(cut) == 0 {
		return err
	}
	own, err := g.Lines("rev-list", s.Dest, "^"+s.Upstream)
	if err != nil {
		return err
	}
	return whole(g, cut, own, s.Upstream)
}

// whole checks commits that upstream, the history of revs, seems to lack.
func whole(g git.Repo, cut, commits []string, revs ...string) error {
	if len(commits) == 0 {
		return nil
	}
	ends := map[string]bool{}
	for _, c := range cut {
		ends[c] = true
	}
	newest, end := int64(0), ""
	err := eachDate(g, "", revs, func(sha string, date int64) error {
		if ends[sha] && date > newest {
			newest, end = date, sha
		}
		return nil
	})
	if err != nil {
		return err
	}
	return eachDate(g, strings.Join(commits, "\n")+"\n", []string{"--no-walk=unsorted", "--stdin"}, func(sha string, date int64) error {
		switch {
		case ends[sha]:
			return Unplannable{ended(sha)}
		case date <= newest:
			return Unplannable{&Shallow{fmt.Sprintf("upstream's history ends at %s, which is newer than %s in the plan", short(end), short(sha))}}
		}
		return nil
	})
}

// hidden turns err into a Shallow error when dest's history ends before it
// meets onto's. What no plan reads there can be upstream's own history.
func hidden(g git.Repo, dest, onto string, err error) error {
	if !errors.As(err, new(Unplannable)) || errors.As(err, new(*Shallow)) {
		return err
	}
	cut, serr := g.Shallow()
	if serr != nil || len(cut) == 0 {
		return errors.Join(err, serr)
	}
	own, serr := g.Lines("rev-list", dest, "^"+onto)
	if serr != nil {
		return serr
	}
	for _, c := range own {
		if slices.Contains(cut, c) {
			return Unplannable{ended(c)}
		}
	}
	return err
}

func ended(sha string) *Shallow {
	return &Shallow{"the destination's history ends at " + short(sha) + " before it meets upstream's"}
}

// eachDate reads the commit date of each commit git log lists.
func eachDate(g git.Repo, stdin string, args []string, do func(sha string, date int64) error) error {
	out, err := g.Run([]byte(stdin), append([]string{"log", "--format=%H %ct"}, args...))
	if err != nil {
		return err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		sha, at, _ := strings.Cut(l, " ")
		date, err := strconv.ParseInt(at, 10, 64)
		if err != nil {
			return fmt.Errorf("git log: unexpected record %q", l)
		}
		if err := do(sha, date); err != nil {
			return err
		}
	}
	return nil
}

// apart is the error for two commits with no common history. A shallow
// clone can hide it.
func apart(g git.Repo, a, b string) error {
	cut, err := g.Shallow()
	if err != nil {
		return err
	}
	if len(cut) > 0 {
		return Unplannable{&Shallow{fmt.Sprintf("the histories of %s and %s end before they meet", short(a), short(b))}}
	}
	return Unplannable{fmt.Errorf("dest %s and onto %s share no history", short(a), short(b))}
}
