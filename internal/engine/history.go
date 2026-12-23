package engine

import (
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// PastOptions select the past sync audit --sync and replay --sync read.
type PastOptions struct {
	// Sync names the sync merge.
	Sync string
	// Landed names the sync's last commit when no branch shows it, or to
	// count commits the history alone would not.
	Landed string
	// Onto names upstream. One parent of a merge sync is in its history
	// and the other is not, which tells the destination from upstream.
	Onto string
}

// pastSync is a sync merge found in history. dest and onto are its
// parents, in whichever order the merge holds them.
type pastSync struct {
	merge, dest, onto string
	strategy          string
	// why says what told dest from onto.
	why string
	// upstream is the commit --onto or the policy of HEAD names, or "".
	upstream string
	// site is where the merge reached a branch, or nil.
	site *site
}

// site is where a commit reached a branch: either on the branch's own
// first-parent line, or in a PR that a merge on that line brought in.
type site struct {
	ref string
	// via is the merge on ref's own line that brought in the line that
	// merge is on. It is empty when merge is on ref's own line.
	via string
	// merge is the PR's merge and before the branch as it was then. Both
	// are empty when the commit is on the line itself.
	merge, before string
	// tip is the PR's head, and line the last commit of the line the PR
	// landed on. Without a PR both are the end of the line.
	tip, line string
	// way holds every merge that the commit passed through to reach ref,
	// the innermost last.
	way []step
}

// step is a merge that brought tip into a branch, which was at before.
type step struct{ merge, before, tip string }

// siteOn finds where m reached the history of ref, or returns nil when
// ref does not contain m. It follows m into the innermost PR, so a
// release branch that merged main still shows the PR that landed on main.
func siteOn(g git.Repo, m, ref string) (*site, error) {
	tip, err := g.Commit(ref)
	if err != nil {
		return nil, err
	}
	s := &site{ref: ref, tip: tip, line: tip}
	for {
		line, err := parentRows(g, "--first-parent", "--reverse", tip, "^"+m)
		if err != nil {
			return nil, err
		}
		if tip == m || len(line) > 0 && len(line[0]) > 1 && line[0][1] == m {
			return s, nil
		}
		var ferr error
		n := sort.Search(len(line), func(i int) bool {
			ok, err := g.IsAncestor(m, line[i][0])
			ferr = errors.Join(ferr, err)
			return ok
		})
		if ferr != nil {
			return nil, ferr
		}
		if n == len(line) {
			return nil, nil
		}
		row, k := line[n], 2
		for ; k < len(row)-1; k++ {
			if ok, err := g.IsAncestor(m, row[k]); err != nil {
				return nil, err
			} else if ok {
				break
			}
		}
		if k >= len(row) {
			return nil, fmt.Errorf("%s contains %s, but none of its parents does", short(row[0]), short(m))
		}
		if s.merge != "" && s.via == "" {
			s.via = s.merge
		}
		s.merge, s.before, s.line = row[0], row[1], tip
		tip = row[k]
		s.tip = tip
		s.way = append(s.way, step{s.merge, s.before, s.tip})
	}
}

// parentRows lists commits, each followed by its parents.
func parentRows(g git.Repo, args ...string) ([][]string, error) {
	ls, err := g.Lines(append([]string{"rev-list", "--parents"}, args...)...)
	if err != nil {
		return nil, err
	}
	rows := make([][]string, len(ls))
	for i, l := range ls {
		rows[i] = strings.Fields(l)
	}
	return rows, nil
}

// otherSite finds where m landed on a branch other than HEAD. A PR is
// better evidence than a place on a branch's own line, and the PR with
// the fewest commits after m is the one that landed it: a later merge
// carries m along with other work.
func otherSite(g git.Repo, m string) (*site, error) {
	refs, err := g.Lines("for-each-ref", "--contains", m, "--format=%(objectname) %(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return nil, err
	}
	var best *site
	size := 0
	seen := map[string]bool{}
	for _, l := range refs {
		sha, ref, _ := strings.Cut(l, " ")
		if seen[sha] {
			continue
		}
		seen[sha] = true
		s, err := siteOn(g, m, ref)
		if err != nil {
			return nil, err
		}
		if s == nil {
			continue
		}
		n, err := countCommits(g, s.tip, "^"+m)
		if err != nil {
			return nil, err
		}
		if best == nil || best.merge == "" && s.merge != "" || (best.merge == "") == (s.merge == "") && n < size {
			best, size = s, n
		}
	}
	return best, nil
}

func countCommits(g git.Repo, args ...string) (int, error) {
	out, err := g.Out(append([]string{"rev-list", "--count"}, args...)...)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// upstreamRange is the line syncMergeMessage writes into every sync
// merge, whatever its strategy.
var upstreamRange = regexp.MustCompile(`(?m)^Upstream range: [0-9a-f]{40,64}\.\.([0-9a-f]{40,64})$`)

// recordedOnto returns the upstream commit a merge's message records.
func recordedOnto(message string) string {
	if m := upstreamRange.FindStringSubmatch(message); m != nil {
		return m[1]
	}
	return ""
}

// findSync reads the sync merge o names and decides from history which
// parent is the destination and which strategy made it. command is the
// command that asks, for the choices a refusal offers.
func findSync(g git.Repo, command string, o PastOptions) (*pastSync, error) {
	m, err := g.Commit(o.Sync)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve --sync %s: %w", o.Sync, err)
	}
	rows, err := parentRows(g, "--no-walk", "-n1", m)
	if err != nil {
		return nil, err
	}
	ps := rows[0][1:]
	switch {
	case len(ps) < 2:
		what := "one parent"
		if len(ps) == 0 {
			what = "no parent"
		}
		return nil, fmt.Errorf("%s has %s, so it is not a sync merge. A sync landed by squash or rebase is ordinary commits like this one: it does not record which upstream commit it merged, so it cannot be audited or replayed as a merge", short(m), what)
	case len(ps) > 2:
		return nil, fmt.Errorf("%s is not a sync merge: it has %d parents", short(m), len(ps))
	}
	s := &pastSync{merge: m}
	upstreamName := ""
	if s.upstream, upstreamName, err = upstreamOf(g, o.Onto); err != nil {
		return nil, err
	}
	pick := func(dest int, why string) {
		s.dest, s.onto, s.why = ps[dest], ps[1-dest], why
		if dest == 1 {
			s.why += "; the destination is the merge's second parent"
		}
	}
	var in [2]bool
	if s.upstream != "" {
		for i, p := range ps {
			if in[i], err = g.IsAncestor(p, s.upstream); err != nil {
				return nil, err
			}
		}
	}
	msg, err := g.Out("log", "-1", "--format=%B", m)
	if err != nil {
		return nil, err
	}
	recorded := slices.Index(ps, recordedOnto(msg))
	sameTree, err := treesEqual(g, m, ps[1])
	if err != nil {
		return nil, err
	}
	switch {
	case in[0] != in[1]:
		dest := 0
		if in[0] {
			dest = 1
		}
		pick(dest, fmt.Sprintf("%s contains %s and not %s", upstreamName, short(ps[1-dest]), short(ps[dest])))
	case recorded >= 0:
		pick(1-recorded, fmt.Sprintf("the merge records %s as its upstream", short(ps[recorded])))
	case o.Onto != "" && !in[0]:
		return nil, notASync(g, m, ps, s.upstream, upstreamName)
	}
	named := s.dest != ""
	if s.site, err = siteOn(g, m, "HEAD"); err != nil {
		return nil, err
	}
	sites := []*site{s.site}
	if s.site == nil || s.dest == "" && s.site.merge == "" {
		other, err := otherSite(g, m)
		if err != nil {
			return nil, err
		}
		sites = append(sites, other)
		if s.site == nil {
			s.site = other
		}
	}
	for _, at := range sites {
		if s.dest != "" || at == nil || at.merge == "" {
			continue
		}
		dest, why, err := onBranch(g, ps, at)
		if err != nil {
			return nil, err
		}
		if dest >= 0 {
			pick(dest, why)
		}
	}
	if s.dest == "" {
		// A replay sync's merge has upstream's tree, so its order needs
		// no other evidence.
		if !sameTree {
			return nil, undecided(g, command, m, ps)
		}
		pick(0, "the merge has its second parent's tree, as a replay sync's merge does")
	}
	if !named {
		// The merge that lands a PR has the PR's tree too. Auditing it as
		// a sync would find nothing to lose and pass.
		if ff, err := g.IsAncestor(s.dest, s.onto); err != nil {
			return nil, err
		} else if ff {
			return nil, landsAPR(g, m, s.dest, s.onto)
		}
	}
	s.strategy, err = strategyOf(g, s, o.Landed, recorded >= 0)
	return s, err
}

// upstreamOf resolves --onto, or the onto: of HEAD's policy when it is
// set and selects a commit here. Its second result is the name to show.
func upstreamOf(g git.Repo, onto string) (string, string, error) {
	name := onto
	if onto == "" {
		var err error
		if name, err = ontoFor(g, "", ""); err != nil {
			// History may still decide without it.
			return "", "", nil
		}
	}
	c, err := g.Commit(name)
	if err != nil {
		return "", "", fmt.Errorf("cannot resolve --onto %s: %w", onto, err)
	}
	return c, refName(name), nil
}

// refName is a ref as people write it.
func refName(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/tags/", "refs/remotes/"} {
		if n, ok := strings.CutPrefix(ref, p); ok {
			return n
		}
	}
	return ref
}

func treesEqual(g git.Repo, a, b string) (bool, error) {
	at, err := g.Tree(a)
	if err != nil {
		return false, err
	}
	bt, err := g.Tree(b)
	return at == bt, err
}

// onBranch decides which of ps is the destination from the branch a PR
// landed on: the parent the branch already had. It returns -1 when the
// branch does not tell.
func onBranch(g git.Repo, ps []string, at *site) (int, string, error) {
	where := "the branch before merge " + short(at.merge)
	var in, line [2]bool
	var shared [2]string
	for i, p := range ps {
		var err error
		if in[i], err = g.IsAncestor(p, at.before); err != nil {
			return -1, "", err
		}
		if shared[i], err = g.Out("merge-base", p, at.before); err != nil && git.ExitCode(err) != 1 {
			return -1, "", err
		}
		if in[i] {
			rows, err := parentRows(g, "--first-parent", "--reverse", at.before, "^"+p)
			if err != nil {
				return -1, "", err
			}
			line[i] = p == at.before || len(rows) > 0 && len(rows[0]) > 1 && rows[0][1] == p
		}
	}
	for i := range ps {
		other := ps[1-i]
		switch {
		case in[i] && !in[1-i]:
			return i, fmt.Sprintf("%s contains %s and not %s", where, short(ps[i]), short(other)), nil
		case in[0] && in[1] && line[i] && !line[1-i]:
			return i, fmt.Sprintf("%s has %s on its own line, and %s only through a merge", where, short(ps[i]), short(other)), nil
		case !in[0] && !in[1] && shared[i] != "" && shared[i] != shared[1-i]:
			newer := shared[1-i] == ""
			if !newer {
				var err error
				if newer, err = g.IsAncestor(shared[1-i], shared[i]); err != nil {
					return -1, "", err
				}
			}
			if newer {
				return i, fmt.Sprintf("%s shares newer history with %s than with %s", where, short(ps[i]), short(other)), nil
			}
		}
	}
	return -1, "", nil
}

// strategyOf tells a merge sync from the merge that starts a replay sync,
// which has upstream's tree and is followed by the replayed carries. The
// destination's own policy decides when it picks merge. Without one, a
// merge with upstream's tree is still a merge sync when Git's merge gives
// that same tree and no carry follows it. Every replay sync this tool
// made says so by its recorded range.
func strategyOf(g git.Repo, s *pastSync, landed string, recorded bool) (string, error) {
	pol, err := loadPolicy(g, s.dest)
	if err != nil {
		return "", err
	}
	same, err := treesEqual(g, s.merge, s.onto)
	switch {
	case err != nil:
		return "", err
	case pol.Merge() || !same:
		return policy.StrategyMerge, nil
	case recorded:
		return policy.StrategyReplay, nil
	}
	base, err := g.MergeBase(s.dest, s.onto)
	if err != nil {
		return policy.StrategyReplay, nil
	}
	pg := g
	pg.AttrSource = s.dest
	pick, err := gitMergeOf(pg, base, s.onto, s.dest)
	if err != nil {
		return "", err
	}
	tree, err := g.Tree(s.merge)
	if err != nil {
		return "", err
	}
	if !pick.Clean || pick.Tree != tree {
		return policy.StrategyReplay, nil
	}
	tip := landed
	if tip == "" && s.site != nil {
		tip = s.site.tip
	}
	if tip == "" {
		return policy.StrategyMerge, nil
	}
	carries := map[string]bool{}
	own, err := landedCommits(g, s.onto, s.dest)
	if err != nil {
		return "", err
	}
	for _, c := range own {
		carries[c.subject+"\x00"+c.email] = true
		carries[c.date+"\x00"+c.email] = true
	}
	after, err := landedCommits(g, s.merge, tip)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(after, func(c landedCommit) bool { return carries[c.subject+"\x00"+c.email] || carries[c.date+"\x00"+c.email] }) {
		return policy.StrategyReplay, nil
	}
	return policy.StrategyMerge, nil
}

// gitMergeOf is Git's own merge of commits ours and theirs from base,
// with no rules.
func gitMergeOf(g git.Repo, base, ours, theirs string) (replay.Pick, error) {
	var ts [3]string
	for i, c := range []string{base, ours, theirs} {
		var err error
		if ts[i], err = g.Tree(c); err != nil {
			return replay.Pick{}, err
		}
	}
	p, err := replay.NewPicker(g)
	if err != nil {
		return replay.Pick{}, err
	}
	defer p.Close()
	return p.Pick(ts[0], ts[1], ts[2], replay.Labels{})
}

// notASync refuses a merge that brings in nothing of the upstream --onto
// names. When it is the merge of a PR that holds a sync, the refusal
// names that sync.
func notASync(g git.Repo, m string, ps []string, upstream, name string) error {
	msg := fmt.Sprintf("%s is not a sync: %s contains neither parent of %s", short(m), name, short(m))
	rows, err := parentRows(g, "--merges", ps[1], "^"+ps[0], "^"+upstream)
	if err != nil {
		return err
	}
	var inner []string
	for _, r := range rows {
		n := 0
		for _, p := range r[1:] {
			ok, err := g.IsAncestor(p, upstream)
			if err != nil {
				return err
			}
			if ok {
				n++
			}
		}
		if len(r) == 3 && n == 1 {
			inner = append(inner, r[0])
		}
	}
	if len(inner) > 0 {
		return fmt.Errorf("%s; it merges a PR, and the sync merge it landed is %s", msg, shorts(inner))
	}
	return errors.New(msg + "; pass --onto with the upstream it merged, or --sync with another merge")
}

// landsAPR refuses a merge of a commit that already holds the other
// parent, which is what landing an up-to-date PR makes.
func landsAPR(g git.Repo, m, dest, head string) error {
	msg := fmt.Sprintf("%s merges %s, which already contains its other parent %s, so it lands a PR rather than merging upstream", short(m), short(head), short(dest))
	inner, err := g.Lines("rev-list", "--merges", head, "^"+dest)
	if err != nil {
		return err
	}
	if len(inner) > 0 {
		return fmt.Errorf("%s; pass the sync merge in that PR to --sync, one of %s, or name upstream with --onto", msg, shorts(limit(inner, 5)))
	}
	return errors.New(msg + "; if it is a sync, name upstream with --onto")
}

// undecided refuses a merge whose parents nothing but their order tells
// apart, offering the branches that would.
func undecided(g git.Repo, command, m string, ps []string) error {
	var as []report.Action
	for i, p := range ps {
		refs, err := g.Lines("for-each-ref", "--contains", p, "--no-contains", ps[1-i], "--format=%(refname)", "refs/remotes", "refs/heads")
		if err != nil {
			return err
		}
		for _, r := range refs {
			as = append(as, report.Action{Command: fmt.Sprintf("rebasebot %s --sync %s --onto %s", command, short(m), quote(r)),
				Description: fmt.Sprintf("if %s is upstream, which makes %s the destination", refName(r), short(ps[1-i]))})
		}
	}
	return &AmbiguousError{Msg: fmt.Sprintf("cannot tell which parent of %s is the destination, %s or %s: it sits on its branch's own line, so only the order of its parents is left, and people make sync merges in both orders. Pass --onto <ref> to name the upstream branch",
		short(m), short(ps[0]), short(ps[1])), Choices: limit(as, 8)}
}

// landing says how a merge sync reached its branch and which commits
// after the merge belong to it. Everything built on the merge in its PR
// does, up to a further merge of upstream, which is a sync of its own.
// After a merge on the branch's own line only the commits this tool
// wrote do, unless landed names the sync's last commit.
func (s *pastSync) landing(g git.Repo, landed string) (*report.Landing, error) {
	l := &report.Landing{Destination: s.why, Commits: []report.SyncCommit{}}
	if at := s.site; at != nil {
		l.Branch, l.Merge, l.Via = refName(at.ref), at.merge, at.via
		if at.ref == "HEAD" {
			if b, err := g.Out("symbolic-ref", "-q", "--short", "HEAD"); err == nil {
				l.Branch = b
			}
		}
	}
	switch {
	case landed != "":
		tip, err := g.Commit(landed)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve --landed %s: %w", landed, err)
		}
		if ok, err := g.IsAncestor(s.merge, tip); err != nil {
			return nil, err
		} else if !ok {
			return nil, fmt.Errorf("--landed %s does not contain %s", landed, short(s.merge))
		}
		l.Tip = tip
	case s.site == nil:
		return nil, fmt.Errorf("no branch here contains %s; pass the sync's last commit with --landed <commit>", short(s.merge))
	case s.site.merge != "":
		l.Tip = s.site.tip
	default:
		tip, err := toolCommits(g, s.merge, s.site.line)
		if err != nil {
			return nil, err
		}
		l.Tip = tip
	}
	if err := s.belonging(g, l); err != nil {
		return nil, err
	}
	if s.site != nil {
		since := l.Merge
		if since == "" {
			since = l.Tip
		}
		var err error
		if l.Later, err = countCommits(g, "--first-parent", s.site.line, "^"+since); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// toolCommits returns the last of the regenerate and refresh commits this
// tool wrote straight after m on line, or m.
func toolCommits(g git.Repo, m, line string) (string, error) {
	rows, err := parentRows(g, "--first-parent", "--reverse", line, "^"+m)
	if err != nil {
		return "", err
	}
	tip := m
	for _, r := range rows {
		if len(r) != 2 || r[1] != tip {
			break
		}
		kind, err := commitKind(g, r[0])
		if err != nil {
			return "", err
		}
		if kind == report.SyncFollowUp {
			break
		}
		tip = r[0]
	}
	return tip, nil
}

func commitKind(g git.Repo, sha string) (string, error) {
	body, err := g.Out("show", "-s", "--format=%b", sha)
	if err != nil {
		return "", err
	}
	for _, name := range []string{policy.Regenerate, policy.Refresh} {
		if strings.HasPrefix(body, prepNote(name)) {
			if name == policy.Regenerate {
				return report.SyncRegenerate, nil
			}
			return report.SyncRefresh, nil
		}
	}
	return report.SyncFollowUp, nil
}

// belonging lists the commits from the merge to l.Tip that build on the
// merge, and moves l.Tip back when upstream is merged again on the way.
// A merge of the branch into the PR instead moves l.Base forward: what
// the branch gained meanwhile is the fork's own.
func (s *pastSync) belonging(g git.Repo, l *report.Landing) error {
	rows, err := parentRows(g, "--topo-order", "--reverse", "--ancestry-path", l.Tip, "^"+s.merge)
	if err != nil {
		return err
	}
	built := map[string]bool{s.merge: true}
	for _, r := range rows {
		built[r[0]] = true
	}
	for _, r := range rows {
		c := report.SyncCommit{SHA: r[0]}
		if len(r) > 2 {
			c.Kind = report.SyncUpdate
			prev := ""
			var others []string
			for _, p := range r[1:] {
				if !built[p] {
					others = append(others, p)
				} else if prev == "" {
					prev = p
				}
			}
			for _, p := range others {
				again, err := s.isUpstream(g, p)
				if err != nil {
					return err
				}
				if again {
					// Stop at the side that builds on this sync.
					next := report.Landing{Tip: prev, Commits: []report.SyncCommit{}}
					if err := s.belonging(g, &next); err != nil {
						return err
					}
					l.Tip, l.Commits, l.Base, l.NextSync = next.Tip, next.Commits, next.Base, r[0]
					return nil
				}
				base := l.Base
				if base == "" {
					base = s.dest
				}
				if newer, err := g.IsAncestor(base, p); err != nil {
					return err
				} else if newer && p != base {
					l.Base = p
				}
			}
		} else if c.Kind, err = commitKind(g, r[0]); err != nil {
			return err
		}
		out, err := g.Out("show", "-s", "--format=%an <%ae>%x1f%s", r[0])
		if err != nil {
			return err
		}
		c.Author, c.Subject, _ = strings.Cut(out, "\x1f")
		l.Commits = append(l.Commits, c)
	}
	return nil
}

// isUpstream reports whether merging p brings in upstream rather than
// the destination's branch: it has this sync's upstream commit, or is in
// upstream's history, and lacks the destination.
func (s *pastSync) isUpstream(g git.Repo, p string) (bool, error) {
	if has, err := g.IsAncestor(s.dest, p); err != nil || has {
		return false, err
	}
	if has, err := g.IsAncestor(s.onto, p); err != nil || has {
		return has, err
	}
	if s.upstream == "" {
		return false, nil
	}
	return g.IsAncestor(p, s.upstream)
}

// startPast starts a report on a past merge sync. The strategy comes from
// the merge itself; the rules still come only from the destination's own
// policy.
func startPast(g *git.Repo, command string, s *pastSync, l *report.Landing) (*report.Report, error) {
	r, err := start(g, command, s.dest, s.onto)
	if err != nil {
		return nil, err
	}
	r.Plan.Strategy, r.Landing = policy.StrategyMerge, l
	return r, nil
}

// auditMerge checks a landed merge sync as a live one is checked: the
// merge against the destination's change and upstream's, then the tree
// the sync's last commit left.
func auditMerge(g git.Repo, s *pastSync, l *report.Landing) (*report.Report, error) {
	r, err := startPast(&g, "audit", s, l)
	if err != nil {
		return nil, err
	}
	r.SyncMerge, r.Head = s.merge, l.Tip
	if err := buildPlan(g, r); err != nil {
		return nil, err
	}
	ontoTree, err := g.Tree(s.onto)
	if err != nil {
		return nil, err
	}
	merged, err := g.Tree(s.merge)
	if err != nil {
		return nil, err
	}
	if r.FinalTree, err = g.Tree(l.Tip); err != nil {
		return nil, err
	}
	c := r.Plan.Carries[0]
	pick, err := gitMergeOf(g, r.Plan.SourceOld, s.onto, s.dest)
	if err != nil {
		return nil, err
	}
	res := report.Result{Carry: report.CarryRef{SHA: c.SHA, Subject: c.Subject}, Outcome: report.Proposed, ReplayedSHA: s.merge,
		ParentTree: ontoTree, FinalTree: merged, Conflicts: []report.Conflict{}, BlockedBy: []string{},
		Landed: &report.Landed{SHA: s.merge, TreeEqual: pick.Clean && pick.Tree == merged}}
	switch {
	case res.Landed.TreeEqual:
		res.Outcome = report.Clean
	case pick.Clean:
		res.Evidence = "the landed merge differs from Git's own clean merge of the same two commits"
	default:
		res.Conflicts = pick.Conflicts
		res.Evidence = "Git conflicts merging these two commits, so the landed merge is someone's resolution"
	}
	v, err := verify.Open(g)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	v.Rules, v.Regenerate, v.ForkRange = r.Inputs.Policy.Rules, r.Inputs.Policy.Regenerate, forkRange(r)
	change, err := v.Downstream(s.dest, s.onto)
	if err != nil {
		return nil, err
	}
	if res.Checks, err = v.Carry(change, ontoTree, merged); err != nil {
		return nil, err
	}
	if err := settledLater(v, change, ontoTree, r.FinalTree, res.Checks); err != nil {
		return nil, err
	}
	r.Results = append(r.Results, res)
	holdPreparation(r, "audits never run repository commands")
	if r.FinalChecks, err = finalChecks(g, v, r, historical); err != nil {
		return nil, err
	}
	if err := introducedBy(g, v, r, change, ontoTree, merged); err != nil {
		return nil, err
	}
	r.FinalChecks = withoutRepeats(r.FinalChecks, r.Results[0].Checks)
	foreign, err := origins(g, r)
	if err != nil {
		return nil, err
	}
	if merged != ontoTree {
		r.Results[0].Checks = append(r.Results[0].Checks, foreign[c.SHA]...)
	}
	gone, err := leaving(g, r)
	if err != nil {
		return nil, err
	}
	r.FinalChecks = append(r.FinalChecks, gone...)
	// Every step above compares findings path by path, so group last.
	if err := groupFinal(g, v, r); err != nil {
		return nil, err
	}
	if r.Results[0].Checks, err = v.Vendored(r.Results[0].Checks, change.Tree, verify.Side{Name: "the merge", Tree: merged}, verify.Side{Name: "upstream", Tree: ontoTree},
		verify.Side{Name: "the destination", Tree: change.Tree}, verify.Side{Name: "their merge base", Tree: change.Base}); err != nil {
		return nil, err
	}
	for _, lc := range l.Commits {
		cmd := r.Inputs.Policy.Regenerate
		if lc.Kind == report.SyncRefresh {
			cmd = r.Inputs.Policy.Refresh
		}
		if lc.Kind != report.SyncRegenerate && lc.Kind != report.SyncRefresh || cmd.Run == "" {
			continue
		}
		parent, err := g.Tree(lc.SHA + "^")
		if err != nil {
			return nil, err
		}
		tree, err := g.Tree(lc.SHA)
		if err != nil {
			return nil, err
		}
		cs, err := v.Prepared(lc.Kind, cmd.Outputs, change, nil, parent, tree)
		if err != nil {
			return nil, err
		}
		for i := range cs {
			cs[i].Commit = lc.SHA
		}
		r.FinalChecks = append(r.FinalChecks, cs...)
	}
	// The next sync in the PR landed with the same merge, and its audit
	// checks that merge.
	if l.NextSync == "" {
		if err := landedBy(g, s, r); err != nil {
			return nil, err
		}
	}
	r.Decide()
	r.NextActions = auditActions(r)
	return r, nil
}

func sameFinding(a, b report.Check) bool {
	return a.Name == b.Name && a.Kind == b.Kind && a.Path == b.Path
}

// settledLater turns the merge's findings into notes where the sync's
// last commit no longer has them: a follow-up in the same sync put the
// lines back or resolved the markers.
func settledLater(v *verify.Verifier, change verify.Change, ontoTree, final string, cs []report.Check) error {
	if !slices.ContainsFunc(cs, report.Check.Open) {
		return nil
	}
	last, err := v.Carry(change, ontoTree, final)
	if err != nil {
		return err
	}
	for i := range cs {
		if cs[i].Open() && !slices.ContainsFunc(last, func(c report.Check) bool { return c.Open() && sameFinding(c, cs[i]) }) {
			cs[i].Result = report.Note
			cs[i].Evidence += "; a later commit of this sync settled it"
		}
	}
	return nil
}

// withoutRepeats turns the final tree's findings that the merge already
// has into one note per check. A finding still open on the merge is still
// in the sync's last commit, so the final tree lists only what is new.
func withoutRepeats(final, merge []report.Check) []report.Check {
	repeats := map[string]int{}
	out := []report.Check{}
	for _, c := range final {
		if c.Open() && slices.ContainsFunc(merge, func(m report.Check) bool {
			return m.Open() && sameFinding(m, c) && slices.Equal(m.Lines, c.Lines)
		}) {
			repeats[c.Name]++
			continue
		}
		out = append(out, c)
	}
	for _, name := range slices.Sorted(maps.Keys(repeats)) {
		still := "findings on the merge are"
		if repeats[name] == 1 {
			still = "finding on the merge is"
		}
		out = append(out, report.Check{Name: name, Result: report.Note,
			Evidence: fmt.Sprintf("%d %s still in the sync's last commit", repeats[name], still)})
	}
	return out
}

// introducedBy names, on each finding in the final tree that the merge
// did not have, the first commit of the sync that has it whole.
func introducedBy(g git.Repo, v *verify.Verifier, r *report.Report, change verify.Change, ontoTree, merged string) error {
	left := map[int]bool{}
	for i, c := range r.FinalChecks {
		if c.Open() {
			left[i] = true
		}
	}
	seen := func(tree string, fork verify.Change, commit string) error {
		cs, err := v.Final(fork, nil, ontoTree, tree)
		if err != nil {
			return err
		}
		for i := range left {
			f := r.FinalChecks[i]
			if slices.ContainsFunc(cs, func(c report.Check) bool { return c.Open() && sameFinding(c, f) && holds(c.Lines, f.Lines) }) {
				r.FinalChecks[i].Commit = commit
				delete(left, i)
			}
		}
		return nil
	}
	if len(left) == 0 || len(r.Landing.Commits) == 0 {
		return nil
	}
	if err := seen(merged, change, ""); err != nil {
		return err
	}
	for _, c := range r.Landing.Commits {
		if len(left) == 0 {
			return nil
		}
		tree, err := g.Tree(c.SHA)
		if err != nil {
			return err
		}
		fork := change
		if b := r.Landing.Base; b != "" {
			has, err := g.IsAncestor(b, c.SHA)
			if err != nil {
				return err
			}
			if has {
				if fork.Tree, err = g.Tree(b); err != nil {
					return err
				}
			}
		}
		if err := seen(tree, fork, c.SHA); err != nil {
			return err
		}
	}
	return nil
}

// holds reports whether every line of want is in have.
func holds(have, want []string) bool {
	n := map[string]int{}
	for _, s := range have {
		n[s]++
	}
	for _, s := range want {
		if n[s]--; n[s] < 0 {
			return false
		}
	}
	return true
}

// compareMerge compares the replayed merge of a past merge sync with the
// merge that landed.
func compareMerge(g git.Repo, r *report.Report) error {
	m := r.Comparison.SyncMerge
	tree, err := g.Tree(m)
	if err != nil {
		return err
	}
	paths, err := diffPaths(g, r.Results[0].FinalTree, tree)
	if err != nil {
		return err
	}
	r.Results[0].Landed = &report.Landed{SHA: m, TreeEqual: len(paths) == 0, DifferingPaths: paths}
	r.Comparison = &report.Comparison{SyncMerge: m, LandedTip: r.Comparison.LandedTip, Matched: 1, UnmatchedOriginal: []string{}, UnmatchedLanded: []report.Result{}}
	if len(paths) == 0 {
		r.Comparison.SameTree = 1
	}
	return nil
}

// AuditHistory finds the syncs in the history of HEAD and audits every
// merge sync among them and the newest replays replay syncs, or all of
// them when replays is negative. A replay sync has a check of its own for
// each carry, so it costs more than a merge sync. A sync is a merge with
// exactly one parent in the history of onto, one that records its upstream
// range, or a replay sync of an upstream release branch. Merges that bring
// in some other line are listed, and not checked.
func AuditHistory(dir, onto string, replays int) (*report.History, error) {
	g := git.Repo{Dir: dir}
	ref, err := ontoFor(g, onto, "rebasebot audit")
	if err != nil {
		return nil, auditOnto(err)
	}
	up, err := g.Commit(ref)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve --onto %s: %w", ref, err)
	}
	h := &report.History{Version: report.Version, Command: "audit", Onto: up, OntoArg: ref, Syncs: []report.PastSync{}, Others: []report.OtherMerge{}, NextActions: []report.Action{}}
	if h.Head, err = g.Commit("HEAD"); err != nil {
		return nil, fmt.Errorf("cannot resolve HEAD: %w", err)
	}
	h.Branch, _ = g.Out("symbolic-ref", "-q", "--short", "HEAD")
	merges, others, err := syncMerges(g, h.Head, up)
	if err != nil {
		return nil, err
	}
	for _, m := range others {
		o, err := otherMerge(g, m)
		if err != nil {
			return nil, err
		}
		h.Others = append(h.Others, *o)
	}
	suffix := ""
	if onto != "" {
		suffix = " --onto " + quote(onto)
	}
	n := map[string]int{}
	refused := 0
	for _, m := range merges {
		o := PastOptions{Sync: m.sha, Onto: ref}
		p := report.PastSync{SyncMerge: m.sha, Command: "rebasebot audit --sync " + short(m.sha)}
		if m.release {
			// --onto would say that neither parent is upstream's.
			o.Onto = ""
		} else {
			p.Command += suffix
		}
		if p.Subject, err = g.Out("log", "-1", "--format=%s", m.sha); err != nil {
			return nil, err
		}
		s, err := findSync(g, "audit", o)
		var r *report.Report
		if err == nil {
			p.DestTip, p.Onto, p.Strategy = s.dest, s.onto, s.strategy
			if s.strategy == policy.StrategyReplay {
				if replays >= 0 && n[s.strategy] == replays {
					h.Unchecked++
					h.Syncs = append(h.Syncs, p)
					continue
				}
				n[s.strategy]++
			}
			r, err = auditSync(g, s, "")
		}
		switch {
		case err != nil:
			p.Error = err.Error()
			refused++
		default:
			p.Outcome, p.Reason, p.Landing = r.Outcome, r.Reason, r.Landing
			p.Clean = r.Plan.Merge() && r.Results[0].Landed.TreeEqual
			p.Findings, p.Flagged, p.VendoredFiles = findings(r)
			if r.Outcome != report.Ready {
				n["review "+s.strategy]++
			}
		}
		if p.Error != "" || p.Outcome != report.Ready {
			h.NextActions = append(h.NextActions, report.Action{Command: p.Command, Description: "show the findings on " + short(m.sha)})
		}
		h.Syncs = append(h.Syncs, p)
	}
	h.Outcome = report.Ready
	var why []string
	if n := n["review "+policy.StrategyMerge]; n > 0 {
		why = append(why, plural(n, "merge sync has findings to review", "merge syncs have findings to review"))
	}
	if n := n["review "+policy.StrategyReplay]; n > 0 {
		why = append(why, plural(n, "replay sync has findings to review", "replay syncs have findings to review"))
	}
	if refused > 0 {
		why = append(why, plural(refused, "sync cannot be audited", "syncs cannot be audited"))
	}
	switch {
	case len(why) > 0:
		h.Outcome = report.VerificationFailed
	case len(h.Syncs) == 0:
		why = append(why, "no sync merges in the history of "+short(h.Head)+" that is not in "+refName(ref))
	case h.Unchecked == 0 && h.UncheckedOthers() == 0:
		why = append(why, "every sync passed all checks")
	case h.Unchecked < len(h.Syncs):
		why = append(why, "every sync checked passed")
	}
	h.NextActions = limit(h.NextActions, 5)
	if h.Unchecked > 0 {
		older := ""
		if n[policy.StrategyReplay] > 0 {
			older = "older "
		}
		why = append(why, plural(h.Unchecked, older+"replay sync was not checked", older+"replay syncs were not checked"))
		h.NextActions = append(limit(h.NextActions, 4), report.Action{Command: "rebasebot audit" + suffix + " --replays all", Description: "check every replay sync"})
	}
	if n := h.UncheckedOthers(); n > 0 {
		why = append(why, plural(n, "merge of another branch was not checked", "merges of other branches were not checked"))
		for _, o := range h.Others {
			if o.Command != "" && !o.Own {
				h.NextActions = append(limit(h.NextActions, 5), report.Action{Command: o.Command, Description: "check " + short(o.SHA) + " as a merge of the upstream commit that --onto names"})
				break
			}
		}
	}
	h.Reason = strings.Join(why, ", and ")
	if len(why) > 2 {
		h.Reason = strings.Join(why[:len(why)-1], ", ") + ", and " + why[len(why)-1]
	}
	return h, nil
}

// findings counts the open checks and lists the paths they name. A finding
// the last commit shares with the commit that brought it counts once.
// vendored counts the files that flags on moved modules list.
func findings(r *report.Report) (n int, paths []string, vendored int) {
	var seen []report.Check
	listed, grouped := map[string]bool{}, map[string]bool{}
	count := func(cs, before []report.Check) {
		for _, c := range cs {
			if !c.Open() || slices.ContainsFunc(before, func(s report.Check) bool { return sameFinding(s, c) && slices.Equal(s.Paths, c.Paths) }) {
				continue
			}
			n++
			seen = append(seen, c)
			names := c.Paths
			if c.Path != "" {
				names = append([]string{c.Path}, names...)
			}
			for _, p := range names {
				switch {
				case c.Name == verify.CheckVendored:
					grouped[p] = true
				case !listed[p]:
					listed[p] = true
					paths = append(paths, p)
				}
			}
		}
	}
	for _, res := range r.Results {
		count(res.Checks, nil)
	}
	count(r.FinalChecks, slices.Clone(seen))
	for _, m := range r.LandedBy {
		count(m.Checks, nil)
	}
	return n, paths, len(grouped)
}

// foundSync is a merge that syncMerges found.
type foundSync struct {
	sha string
	// release is set when upstream's branch holds neither parent and the
	// merge's shape alone shows the sync.
	release bool
}

// syncMerges lists the merges of upstream in head's history and not in
// up's, newest first. others are the merges that join two lines with no
// commit of the fork in common, though up holds neither: a merge of
// another upstream branch, or of any branch that left upstream's history
// and not the fork's.
func syncMerges(g git.Repo, head, up string) (ms []foundSync, others []lineMerge, err error) {
	out, err := g.Run(nil, []string{"log", "-z", "--topo-order", "--format=%H%x1f%P%x1f%T%x1f%b", head, "^" + up})
	if err != nil {
		return nil, nil, err
	}
	type commit struct {
		sha     string
		parents []string
		body    string
	}
	var cs []commit
	parents, tree := map[string][]string{}, map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		f := strings.SplitN(rec, "\x1f", 4)
		if len(f) == 4 {
			cs = append(cs, commit{f[0], strings.Fields(f[1]), f[3]})
			parents[f[0]], tree[f[0]] = strings.Fields(f[1]), f[2]
		}
	}
	// ours are the commits that upstream does not hold, on its branch or on
	// a release branch that a sync replayed onto.
	ours := map[string]bool{}
	for _, c := range cs {
		ours[c.sha] = true
	}
	release := map[string]bool{}
	for _, c := range slices.Backward(cs) {
		if len(c.parents) != 2 || !ours[c.parents[0]] || !ours[c.parents[1]] || tree[c.parents[1]] != tree[c.sha] {
			continue
		}
		// A replay sync's merge has its second parent's tree, and so can one
		// that lands a PR. A PR's branch left the fork's own history, and a
		// release branch left upstream's.
		out, err := g.Run(nil, []string{"merge-base", "--all", c.parents[0], c.parents[1]}, 1)
		if err != nil {
			return nil, nil, err
		}
		met := strings.Fields(string(out))
		if len(met) == 0 || slices.ContainsFunc(met, func(b string) bool { return ours[b] }) {
			continue
		}
		release[c.sha] = true
		for next := []string{c.parents[1]}; len(next) > 0; {
			sha := next[len(next)-1]
			next = next[:len(next)-1]
			if ours[sha] {
				delete(ours, sha)
				next = append(next, parents[sha]...)
			}
		}
	}
	var fork []lineMerge
	for _, c := range slices.Backward(cs) {
		if ours[c.sha] {
			fork = append(fork, lineMerge{c.sha, c.parents, slices.Index(c.parents, recordedOnto(c.body))})
		}
	}
	brought, err := otherLines(g, head, fork)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range cs {
		if !ours[c.sha] || len(c.parents) < 2 {
			continue
		}
		if from := brought[c.sha]; from != "" {
			others = append(others, lineMerge{c.sha, c.parents, slices.Index(c.parents, from)})
			continue
		}
		if len(c.parents) > 2 {
			continue
		}
		a, b := c.parents[0], c.parents[1]
		if release[c.sha] {
			ms = append(ms, foundSync{c.sha, true})
			continue
		}
		if ours[a] == ours[b] {
			if slices.Contains(c.parents, recordedOnto(c.body)) {
				ms = append(ms, foundSync{sha: c.sha})
			}
			continue
		}
		dest, onto := a, b
		if ours[b] {
			dest, onto = b, a
		}
		// A branch merged into the upstream commit it started from brings
		// in no upstream. Only a replay sync merges upstream it already
		// has, and its merge has upstream's tree.
		if had, err := g.IsAncestor(onto, dest); err != nil {
			return nil, nil, err
		} else if had {
			if same, err := treesEqual(g, c.sha, onto); err != nil {
				return nil, nil, err
			} else if !same {
				continue
			}
		}
		// Its commit list says whether upstream's branch holds onto.
		ms = append(ms, foundSync{c.sha, tree[onto] != ""})
	}
	return ms, others, nil
}

// lineMerge is a commit with its parents. onto is the index of the one
// that a merge brought in, or -1.
type lineMerge struct {
	sha     string
	parents []string
	onto    int
}

// otherLines finds the merges among cs that join two lines with no commit
// of cs in common, and maps each to the parent it brought in. cs holds
// parents before their children. What such a merge brought in is not the
// fork's own from then on, so a later merge of the same branch counts too,
// and a merge that the other branch had made itself does not.
func otherLines(g git.Repo, head string, cs []lineMerge) (map[string]string, error) {
	// roots has a bit for each line that c is on. A line starts where no
	// parent is the fork's own, so two commits share one of the fork's own
	// exactly when they share a line.
	roots, lines := map[string]*big.Int{}, 0
	parents, guest := map[string][]string{}, map[string]bool{}
	own := func(sha string) bool { return roots[sha] != nil && !guest[sha] }
	invite := func(sha string) {
		for next := []string{sha}; len(next) > 0; {
			sha := next[len(next)-1]
			next = next[:len(next)-1]
			if own(sha) {
				guest[sha] = true
				next = append(next, parents[sha]...)
			}
		}
	}
	brought := map[string]string{}
	for _, c := range cs {
		parents[c.sha] = c.parents
		if c.onto >= 0 {
			invite(c.parents[c.onto])
		} else if len(c.parents) > 1 {
			first := c.parents[0]
			for _, p := range c.parents[1:] {
				if own(p) && own(first) && new(big.Int).And(roots[p], roots[first]).Sign() != 0 {
					continue
				}
				from := p
				if roots[first] == nil {
					from = first
				}
				if len(c.parents) == 2 {
					// Upstream's own commit makes it a sync, or the branch
					// brings in nothing.
					if roots[p] == nil || roots[first] == nil {
						continue
					}
					at, err := siteOn(g, c.sha, head)
					if err != nil {
						return nil, err
					}
					if at != nil && at.merge != "" {
						dest, _, err := onBranch(g, c.parents, at)
						if err != nil {
							return nil, err
						}
						if dest == 1 {
							from = first
						}
					}
				}
				brought[c.sha] = from
				invite(from)
			}
		}
		of := new(big.Int)
		for _, p := range c.parents {
			if own(p) {
				of.Or(of, roots[p])
			}
		}
		if of.Sign() == 0 {
			of.SetBit(of, lines, 1)
			lines++
		}
		roots[c.sha] = of
	}
	maps.DeleteFunc(brought, func(sha, _ string) bool { return guest[sha] })
	return brought, nil
}

// otherMerge describes a merge that no check covers, with the command
// that checks it as a merge of the commit it brought in.
func otherMerge(g git.Repo, m lineMerge) (*report.OtherMerge, error) {
	o := &report.OtherMerge{SHA: m.sha, Parents: m.parents}
	var err error
	if o.Subject, err = g.Out("log", "-1", "--format=%s", m.sha); err != nil {
		return nil, err
	}
	if n := len(m.parents); n != 2 {
		o.Evidence = fmt.Sprintf("it has %d parents", n)
		return o, nil
	}
	onto, dest := m.parents[m.onto], m.parents[1-m.onto]
	merged, err := g.Tree(m.sha)
	if err != nil {
		return nil, err
	}
	at := g
	at.AttrSource = dest
	own, clean, err := mergeCommits(at, m.parents[0], m.parents[1])
	if err != nil {
		return nil, err
	}
	switch {
	case clean && own == merged:
		o.Own, o.Evidence = true, "it is the merge that Git makes of its parents"
		return o, nil
	case clean:
		o.Evidence = "it differs from the merge that Git makes of its parents"
	default:
		o.Evidence = "Git conflicts merging its parents, so it is someone's resolution"
	}
	for i, p := range m.parents {
		if same, err := treesEqual(g, m.sha, p); err != nil {
			return nil, err
		} else if same {
			o.Evidence = fmt.Sprintf("it has the tree of %s, so it took nothing of %s", short(p), short(m.parents[1-i]))
		}
	}
	if _, err := g.MergeBase(dest, onto); err == nil {
		o.Command = "rebasebot audit --sync " + short(m.sha) + " --onto " + short(onto)
	}
	return o, nil
}

// auditOnto words ontoFor's refusal for a command that replays nothing.
func auditOnto(err error) error {
	var amb *AmbiguousError
	if !errors.As(err, &amb) {
		return err
	}
	say := func(s string) string {
		s = strings.Replace(s, "no upstream to replay onto", "no upstream to tell syncs from other merges", 1)
		return strings.Replace(s, "replay onto ", "find the merges of ", 1)
	}
	out := &AmbiguousError{Msg: say(amb.Msg)}
	for _, a := range amb.Choices {
		out.Choices = append(out.Choices, report.Action{Command: a.Command, Description: say(a.Description)})
	}
	return out
}
