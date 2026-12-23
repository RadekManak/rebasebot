package plan

import (
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// takesUpstream matches the subjects of merges that take upstream into a
// fork: a sync's, the merge this tool makes for strategy: merge, the title
// of the Python rebasebot's PRs, and what Git writes for a branch named
// upstream, a branch of a remote with that name, and a tag.
var takesUpstream = regexp.MustCompile(squashSubject.String() +
	`|^Merge upstream \S+ \([0-9a-f]{7,64}\) into \S|^Merge (?:remote-tracking )?branch '(?:remotes/)?upstream['/]|^Merge tag '`)

// ownSubject matches the subjects OpenShift forks give their own commits.
var ownSubject = regexp.MustCompile(`^UPSTREAM: *(?:<\w+>|\d+) *:`)

// Taken is a merge that by its subject took upstream into the fork, with
// those of that upstream's commits that the plan replays as the fork's.
type Taken struct {
	Merge, Subject, Upstream string
	Commits                  []report.CarryRef
}

// FindTaken finds, oldest first, the merges since the previous sync that
// took an upstream whose commits the new upstream lacks. Such a merge is no
// sync that the plan starts from: a person made it, or the fork had nothing
// of its own yet. Nothing shows whose the commits are, so a person has to
// say. A commit counts for the first merge that has it, unless the fork has
// taken its change out again. The fork's own copies of what it had before do
// not count, nor does a subject that only forks use. Upstream's side can also
// hold the fork's, when a person merged the fork there first. Then only what
// this merge brought counts.
func FindTaken(g git.Repo, p report.Plan) ([]Taken, error) {
	if p.SourceOld == "" || len(p.Carries) == 0 {
		return nil, nil
	}
	s, err := lastSync(g, p)
	if err != nil {
		return nil, err
	}
	since := []string{p.DestTip, "^" + p.SourceNew, "^" + p.SourceOld}
	if s != (Sync{}) {
		since = append(since, "^"+s.Dest)
	}
	out, err := g.Run(nil, append([]string{"log", "--merges", "--topo-order", "--reverse", "-z", "--format=%H %P%x1f%s"}, since...))
	if err != nil {
		return nil, err
	}
	var all []Taken
	from := map[string]string{} // The destination each of them merged into.
	for _, rec := range strings.Split(git.Text(out), "\x00") {
		head, subject, _ := strings.Cut(rec, "\x1f")
		if f := strings.Fields(head); len(f) == 3 && takesUpstream.MatchString(subject) {
			all = append(all, Taken{Merge: f[0], Subject: subject, Upstream: f[2]})
			from[f[0]] = f[1]
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	carried := map[string]string{}
	for _, c := range each(p.Carries) {
		if c.Kind == report.KindCommit {
			carried[c.SHA] = c.Subject
		}
	}
	var found []Taken
	seen := map[string]bool{}
	for _, t := range all {
		// A branch that holds such a merge landed what that merge took.
		inner, err := g.Lines("rev-list", "--merges", t.Upstream, "^"+from[t.Merge], "^"+p.SourceNew)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(inner, func(m string) bool {
			return m == p.PreviousSync || slices.ContainsFunc(all, func(x Taken) bool { return x.Merge == m })
		}) {
			continue
		}
		dest := from[t.Merge]
		mixed, err := g.IsAncestor(dest, t.Upstream)
		if err != nil {
			return nil, err
		}
		mixed = mixed && len(inner) > 0
		// Merges too: a person who replays by hand picks one as a commit.
		had := map[string]bool{}
		err = eachIdentity(g, "", []string{dest, "^" + t.Upstream, "^" + p.SourceNew}, func(_ string, id identity) {
			had[id.dated()], had[id.titled()] = true, true
		})
		if err != nil {
			return nil, err
		}
		brought := []string{t.Upstream, "^" + p.SourceNew, "^" + p.SourceOld}
		if mixed {
			brought = append(brought, "^"+dest)
		}
		theirs, err := authoredCarries(g, brought...)
		if err != nil {
			return nil, err
		}
		var cs []report.Carry
		for _, x := range theirs {
			if _, ok := carried[x.carry.SHA]; !ok && !p.Merge() || seen[x.carry.SHA] || had[x.id.dated()] || had[x.id.titled()] || ownSubject.MatchString(x.id.subject) {
				continue
			}
			seen[x.carry.SHA] = true
			cs = append(cs, x.carry)
		}
		in, err := applied(g, cs, p.DestTip)
		if err != nil {
			return nil, err
		}
		for i, c := range cs {
			if in[i] != changes {
				t.Commits = append(t.Commits, report.CarryRef{SHA: c.SHA, Subject: c.Subject})
			}
		}
		if len(t.Commits) > 0 {
			found = append(found, t)
		}
	}
	return found, nil
}
