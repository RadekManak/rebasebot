package engine

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// A publication never takes the last ref from a commit that somebody pushed.
// Before it replaces a head that rebasebot did not publish, it gives that
// head a ref of its own. When all that people pushed has landed, that is one
// more pinned head of the sync. Otherwise it is a ref under keptPrefix, whose
// tag lists the commits. Every later publication asks of each of them whether
// it has the change, and names those it lacks: a fold can be undone, and a PR
// can be closed. A person deletes the ref when nobody needs them.

func keptPrefix(branch string) string { return "refs/rebasebot/kept/" + branch + "/" }

const (
	// maxKept bounds how many commits of a kept ref a person reads about.
	maxKept = 20
	// maxTagged bounds how many commits the tag of a kept ref lists. Those
	// past it count as missing until the whole ref has landed.
	maxTagged = 1000
	// maxMerges bounds how many merges one publication tries to find out what
	// a commit adds. A commit past it counts as one that adds something.
	maxMerges = 500
)

// errMoved is a branch that moved since its refs were listed.
var errMoved = errors.New("the branch moved")

// keeper finds out which of the commits that people pushed to the branch of
// pub the publication of r has.
type keeper struct {
	g   git.Repo
	ep  *endpoint
	r   *report.Report
	pub *report.Publication
	// refs are the remote's refs, and prs the PRs of the branch.
	refs map[string]string
	prs  []forge.PR
	// tree holds the files of the publication.
	tree string

	tips, not []string
	picker    *replay.Picker
	merges    int
}

func newKeeper(g git.Repo, ep *endpoint, r *report.Report, pub *report.Publication, refs map[string]string, prs []forge.PR, head string) (*keeper, error) {
	tree, err := g.Tree(head)
	return &keeper{g: g, ep: ep, r: r, pub: pub, refs: refs, prs: prs, tree: tree}, err
}

func (k *keeper) close() {
	if k.picker != nil {
		k.picker.Close()
	}
}

func (k *keeper) has(sha string) bool {
	if sha == "" {
		return false
	}
	_, err := k.g.Commit(sha)
	return err == nil
}

// objects names each of revs, or "" for one that is not here.
func objects(g git.Repo, revs []string) ([]string, error) {
	if len(revs) == 0 {
		return nil, nil
	}
	out, err := g.Run([]byte(strings.Join(revs, "\n")+"\n"), []string{"cat-file", "--batch-check=%(objectname)"})
	if err != nil {
		return nil, err
	}
	ids := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(ids) != len(revs) {
		return nil, fmt.Errorf("git cat-file named %d of %d objects", len(ids), len(revs))
	}
	for i, id := range ids {
		if strings.HasSuffix(id, " missing") {
			ids[i] = ""
		}
	}
	return ids, nil
}

// here returns the commits of shas that this clone has.
func (k *keeper) here(shas []string) ([]string, error) {
	shas = slices.DeleteFunc(slices.Clone(shas), func(sha string) bool { return sha == "" })
	ids, err := objects(k.g, shas)
	return slices.DeleteFunc(ids, func(id string) bool { return id == "" }), err
}

func (k *keeper) fetch(refs ...string) error {
	_, err := k.g.RunEnv(k.ep.env, nil, append([]string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", k.pub.Remote}, refs...))
	return err
}

// personal is a commit that a person made.
type personal struct {
	report.KeptCommit
	// tree holds its files, and sides those of its parents.
	tree    string
	parents []string
	sides   []string
}

// bases are the tips that a PR of this publication lands on: the destination,
// and the base branch as it is now, which may have moved since. On GitHub, a
// branch of that name in another repository says nothing.
func (k *keeper) bases() []string {
	if k.tips == nil {
		k.tips = []string{k.r.Inputs.DestTip}
		if tip := k.refs[branchRef(k.pub.Base)]; tip != "" && tip != k.r.Inputs.DestTip && (k.ep.gh == nil || k.pub.BaseRepo == k.pub.Repo) {
			if !k.has(tip) {
				k.fetch(branchRef(k.pub.Base))
			}
			if k.has(tip) {
				k.tips = append(k.tips, tip)
			}
		}
	}
	return k.tips
}

// mergedPRs are the PRs of the branch that landed.
func (k *keeper) mergedPRs() []forge.PR {
	return slices.DeleteFunc(slices.Clone(k.prs), func(pr forge.PR) bool {
		return pr.State != forge.Merged || pr.BaseBranch != k.pub.Base
	})
}

// merged returns revisions that leave out upstream's commits, and those that a
// merged PR of the branch had.
func (k *keeper) merged() ([]string, error) {
	if k.not == nil {
		var heads []string
		for _, pr := range k.mergedPRs() {
			heads = append(heads, pr.HeadSHA)
		}
		heads, err := k.here(heads)
		if err != nil {
			return nil, err
		}
		for _, sha := range append(heads, k.r.Inputs.Onto) {
			k.not = append(k.not, "^"+sha)
		}
	}
	return k.not, nil
}

// reach returns every commit that heads reach and that has not landed.
func (k *keeper) reach(heads []string, not ...string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(heads) == 0 {
		return out, nil
	}
	merged, err := k.merged()
	if err != nil {
		return nil, err
	}
	in := strings.Join(slices.Concat(heads, merged, not), "\n") + "\n"
	for _, sha := range k.bases() {
		in += "^" + sha + "\n"
	}
	b, err := k.g.Run([]byte(in), []string{"rev-list", "--stdin"})
	for _, sha := range strings.Fields(string(b)) {
		out[sha] = true
	}
	return out, err
}

// since lists the commits on head that have not landed, oldest first. One
// that landed as a copy, or that has a copy in published, is left out too.
func (k *keeper) since(head, published string, not ...string) ([]personal, error) {
	merged, err := k.merged()
	if err != nil {
		return nil, err
	}
	args := []string{"log", "--topo-order", "--reverse", "--cherry-mark", "--right-only", "--format=%m %H %T %P%x00%s"}
	for _, sha := range append(slices.Clone(k.bases()), published) {
		if sha != "" {
			args = append(args, sha+"..."+head)
		}
	}
	lines, err := k.g.Lines(append(slices.Concat(args, merged, not), "--")...)
	if err != nil {
		return nil, err
	}
	var out []personal
	var parents []string
	for _, l := range lines {
		ids, subject, _ := strings.Cut(l, "\x00")
		f := strings.Fields(ids)
		if f[0] == "=" {
			continue
		}
		out = append(out, personal{KeptCommit: report.KeptCommit{SHA: f[1], Subject: subject}, tree: f[2], parents: f[3:]})
		for _, p := range f[3:] {
			parents = append(parents, p+"^{tree}")
		}
	}
	trees, err := objects(k.g, parents)
	for i := range out {
		n := min(len(out[i].parents), len(trees))
		out[i].sides, trees = trees[:n], trees[n:]
	}
	return out, err
}

// base returns the tree that the change of c starts from. A merge changes
// what Git makes of its parents. It is c's own tree when c changes nothing,
// as an empty commit does, or a merge that takes one of its sides as it is.
func (k *keeper) base(c personal) (string, error) {
	switch {
	case len(c.sides) == 0:
		return k.g.EmptyTree()
	case slices.Contains(c.sides, c.tree):
		return c.tree, nil
	case len(c.sides) == 2:
		pick, ok, err := k.merge(func(p *replay.Picker) (replay.Pick, error) { return p.Commits(c.parents[0], c.parents[1]) })
		if err != nil || ok && pick.Clean {
			return pick.Tree, err
		}
	}
	return c.sides[0], nil
}

// merge runs do, or returns false when there were too many merges.
func (k *keeper) merge(do func(*replay.Picker) (replay.Pick, error)) (replay.Pick, bool, error) {
	if k.merges++; k.merges > maxMerges {
		return replay.Pick{}, false, nil
	}
	if k.picker == nil {
		p, err := replay.NewPicker(k.g)
		if err != nil {
			return replay.Pick{}, false, err
		}
		k.picker = p
	}
	pick, err := do(k.picker)
	return pick, err == nil, err
}

// pushed lists the commits on head that people made and that have not landed,
// oldest first. It leaves out what rebasebot published, also in an earlier
// revision, the commits of upstream and of the last publication's inputs,
// those that another kept ref lists, and those that change nothing, such as a
// merge of the base branch.
func (k *keeper) pushed(head, published string, not ...string) ([]personal, error) {
	from, err := k.upstream()
	if err != nil {
		return nil, err
	}
	if not, err = k.here(append(from, not...)); err != nil {
		return nil, err
	}
	for i := range not {
		not[i] = "^" + not[i]
	}
	cs, err := k.since(head, published, not...)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	notes, err := k.notes()
	if err != nil {
		return nil, err
	}
	noted, err := notePaths(k.g, notes)
	if err != nil {
		return nil, err
	}
	var out []personal
	for _, c := range cs {
		if noted[c.SHA] != "" {
			continue
		}
		base, err := k.base(c)
		if err != nil {
			return nil, err
		}
		if base != c.tree {
			out = append(out, c)
		}
	}
	return out, nil
}

// upstream returns the commits that upstream's usual branches are at here,
// and the one that r's upstream revision names now. A person may have merged
// a newer one than r replays onto. Without upstream: in the policy, it is the
// remote of that name.
func (k *keeper) upstream() ([]string, error) {
	remotes, err := upstreamRemotes(k.g, cmp.Or(k.r.Inputs.Policy.Upstream, "upstream"))
	if err != nil {
		return nil, err
	}
	revs := []string{k.r.Inputs.OntoArg}
	for _, remote := range remotes {
		if remote != k.ep.remote {
			for _, branch := range []string{"HEAD", "main", "master"} {
				revs = append(revs, "refs/remotes/"+remote+"/"+branch)
			}
		}
	}
	var out []string
	for _, rev := range revs {
		if sha, err := k.g.Commit(rev); rev != "" && err == nil {
			out = append(out, sha)
		}
	}
	return out, nil
}

// lacks returns the commits in cs whose change neither the publication nor its
// base branch has, where Git finds something to add to both. Commits that were
// folded in need to be left out before.
func (k *keeper) lacks(cs []personal) ([]personal, error) {
	trees := []string{k.tree}
	for _, sha := range k.bases() {
		tree, err := k.g.Tree(sha)
		if err != nil {
			return nil, err
		}
		trees = append(trees, tree)
	}
	var out []personal
	for _, c := range cs {
		base, err := k.base(c)
		if err != nil {
			return nil, err
		}
		has := false
		for _, tree := range trees {
			pick, ok, err := k.merge(func(p *replay.Picker) (replay.Pick, error) { return p.Try(base, tree, c.tree) })
			if err != nil {
				return nil, err
			}
			if has = ok && pick.Clean && pick.Tree == tree; has {
				break
			}
		}
		if !has {
			out = append(out, c)
		}
	}
	return out, nil
}

// folded finds the commits in shas that a resolution of a carry folds in, when
// it applies in this session, or did when the carry landed.
func (k *keeper) folded(shas []string) (map[string]bool, error) {
	in := map[string]bool{}
	take := func(folds []string, tree string) error {
		for _, sha := range folds {
			if in[sha] || !slices.Contains(shas, sha) {
				continue
			}
			var err error
			if in[sha], err = k.holds(tree, sha); err != nil {
				return err
			}
		}
		return nil
	}
	for _, d := range k.r.Decisions {
		i := slices.IndexFunc(k.r.Results, func(res report.Result) bool { return res.Carry.SHA == d.Carry })
		// A carry that is dropped, or not replayed yet, has no tree.
		if i >= 0 && d.Status == report.DecisionActive && k.r.Results[i].FinalTree != "" {
			if err := take(d.FoldedIn, k.r.Results[i].FinalTree); err != nil {
				return nil, err
			}
		}
	}
	args := []string{"grep", "-l", "-z", "-F"}
	for _, sha := range shas {
		if !in[sha] {
			args = append(args, "-e", sha)
		}
	}
	notes, err := k.notes()
	if err != nil || notes == "" || len(args) == 4 {
		return in, err
	}
	out, err := k.g.Run(nil, append(args, notes, "--"))
	if err != nil && git.ExitCode(err) != 1 { // 1 is no match
		return nil, err
	}
	// The review note of a carry's commit says what it folds in.
	folds, session := map[string][]string{}, map[string]string{}
	for _, name := range strings.Split(string(out), "\x00") {
		_, path, ok := strings.Cut(name, ":")
		if !ok {
			continue
		}
		note, err := k.g.Run(nil, []string{"cat-file", "blob", name})
		if err != nil {
			return nil, err
		}
		carry := strings.ReplaceAll(path, "/", "")
		if shas := noteFolds(carry, string(note)); len(shas) > 0 {
			folds[carry], session[carry] = shas, noteSession(string(note))
		}
	}
	landed, err := k.landedCarries(session)
	if err != nil {
		return nil, err
	}
	for _, carry := range landed {
		tree, err := k.g.Tree(carry)
		if err != nil {
			return nil, err
		}
		if err := take(folds[carry], tree); err != nil {
			return nil, err
		}
	}
	return in, nil
}

// holds reports whether tree has anything of the change of sha, which was
// folded into it. A person takes a fold back by editing the carry again, and
// the new resolution still says that it folds sha in. The change is gone when
// Git finds nothing to undo.
func (k *keeper) holds(tree, sha string) (bool, error) {
	ids, err := objects(k.g, []string{sha + "^{tree}", sha + "^^{tree}"})
	if err != nil || ids[0] == "" || ids[1] == "" {
		return true, err
	}
	pick, ok, err := k.merge(func(p *replay.Picker) (replay.Pick, error) { return p.Try(ids[0], tree, ids[1]) })
	return !ok || !pick.Clean || pick.Tree != tree, err
}

// landedCarries returns the commits in session that landed. They are those of
// carries that rebasebot published, each with the session that it was in.
func (k *keeper) landedCarries(session map[string]string) ([]string, error) {
	var out []string
	check := func(shas []string, not ...string) error {
		shas, err := k.here(shas)
		if err != nil {
			return err
		}
		open, err := k.reach(shas, not...)
		for _, sha := range shas {
			if err == nil && !open[sha] {
				out = append(out, sha)
				delete(session, sha)
			}
		}
		return err
	}
	if err := check(report.SortedKeys(session)); err != nil {
		return nil, err
	}
	// A squash leaves the commits of its PR on the PR's last head. rebasebot
	// pinned it, unless a person pushed it.
	for _, pr := range k.mergedPRs() {
		rec, err := forge.ParseRecord(pr.Body)
		if err != nil || rec == nil {
			continue
		}
		var shas []string
		for _, sha := range report.SortedKeys(session) {
			if session[sha] == rec.SyncID {
				shas = append(shas, sha)
			}
		}
		if len(shas) == 0 {
			continue
		}
		pinned := syncPrefix(rec.SyncID)
		head := pr.HeadSHA
		if !k.has(head) {
			k.fetch(pinned + "heads/" + head)
		}
		if !k.has(head) && k.refs[pinned+fmt.Sprintf("rev-%d", rec.Revision+1)] == "" {
			// The person's head is gone with the branch. It was on top of the
			// revision that the PR names, because no push came after that one.
			if head = rec.PublishedHead; !k.has(head) {
				k.fetch(pinned + "heads/" + head)
			}
		}
		if k.has(head) {
			if err := check(shas, "^"+head); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// notes returns the commit of the remote's review notes, or "" without any.
func (k *keeper) notes() (string, error) {
	ref := notesRef(k.pub.Base)
	sha := k.refs[ref]
	if sha == "" || k.has(sha) {
		return sha, nil
	}
	err := k.fetch(ref)
	if err == nil && !k.has(sha) {
		err = errors.New("it was rewritten in the meantime")
	}
	if err != nil {
		return "", fmt.Errorf("cannot read the review notes at %s on %s, which say what became of the commits that people pushed: %w", ref, k.pub.Remote, err)
	}
	return sha, nil
}

// keep says which ref keeps the head of s once the publication replaces it. It
// is a pinned head when all that people pushed has landed, and a kept ref
// otherwise, with the commits that the publication lacks, if any. It is nil
// when another ref keeps the head already, and errMoved when the head is gone.
func (k *keeper) keep(s branchState) (*report.RefUpdate, *report.KeptCommits, error) {
	g, pub := k.g, k.pub
	published := s.publishedHead()
	if s.head == "" || s.head == published {
		return nil, nil, nil
	}
	if !k.has(s.head) {
		if err := k.fetch(branchRef(pub.Branch)); err != nil {
			return nil, nil, fmt.Errorf("cannot fetch the commits that people pushed to %s/%s, so nothing replaces them: %w", pub.Remote, pub.Branch, err)
		}
		if !k.has(s.head) {
			return nil, nil, errMoved
		}
	}
	if !k.has(published) && s.session != nil {
		// A person who rewrote the branch took that head off it.
		k.fetch(syncPrefix(s.session.SyncID) + "heads/" + published)
	}
	if !k.has(published) {
		published = ""
	}
	for _, by := range []string{k.r.Inputs.DestTip, published} {
		if by == "" {
			continue
		}
		if in, err := g.IsAncestor(s.head, by); in || err != nil {
			return nil, nil, err
		}
	}
	dest, onto := s.inputs()
	not := []string{dest, onto}
	for ref, sha := range k.refs {
		if k.lists(ref) && ref != keptPrefix(pub.Branch)+s.head {
			head, err := g.Commit(sha)
			if err != nil {
				return nil, nil, err
			}
			not = append(not, head)
		}
	}
	cs, err := k.pushed(s.head, published, not...)
	if err != nil {
		return nil, nil, err
	}
	if len(cs) == 0 {
		return &report.RefUpdate{Ref: syncPrefix(k.r.Session.ID) + "heads/" + s.head, New: s.head}, nil, nil
	}
	entry := report.KeptCommits{Ref: keptPrefix(pub.Branch) + s.head, New: true}
	pr := s.last
	if i := slices.IndexFunc(k.prs, func(pr forge.PR) bool { return pr.State == forge.Open && pr.BaseBranch == pub.Base }); i >= 0 {
		pr = &k.prs[i]
	}
	if pr != nil {
		entry.PR, entry.Number, entry.State = pr.URL, pr.Number, string(pr.State)
	}
	var pin *report.RefUpdate
	if k.refs[entry.Ref] == "" {
		tag, err := writeKept(g, k.r, pub, entry, s.head, cs)
		if err != nil {
			return nil, nil, err
		}
		pin = &report.RefUpdate{Ref: entry.Ref, New: tag}
	}
	folded, err := k.folded(shasOf(cs))
	if err != nil {
		return nil, nil, err
	}
	cs, err = k.lacks(slices.DeleteFunc(cs, func(c personal) bool { return folded[c.SHA] }))
	if err != nil || len(cs) == 0 {
		return pin, nil, err
	}
	name(&entry, cs, 0)
	return pin, &entry, nil
}

func shasOf(cs []personal) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.SHA)
	}
	return out
}

// lists reports whether ref is a kept ref of pub's branch. A branch named
// <branch>/x keeps its own under <branch>/x/.
func (k *keeper) lists(ref string) bool {
	name, ok := strings.CutPrefix(ref, keptPrefix(k.pub.Branch))
	return ok && !strings.Contains(name, "/")
}

// name lists the first of cs in entry and counts all of them, and more that
// have no name.
func name(entry *report.KeptCommits, cs []personal, more int) {
	entry.Total = len(cs) + more
	for _, c := range limit(cs, maxKept) {
		entry.Commits = append(entry.Commits, c.KeptCommit)
	}
}

// writeKept writes the tag object that a kept ref points at. It leads to
// head, and its message names the PR of entry and lists cs.
func writeKept(g git.Repo, r *report.Report, pub *report.Publication, entry report.KeptCommits, head string, cs []personal) (string, error) {
	var b strings.Builder
	c := r.Inputs.Committer
	fmt.Fprintf(&b, "object %s\ntype commit\ntag kept-%s\ntagger %s <%s> %s\n\n", head, head, c.Name, c.Email, c.Date)
	fmt.Fprintf(&b, "Commits that people pushed to %s and that rebasebot did not publish\n\n", pub.Branch)
	if entry.PR != "" {
		fmt.Fprintf(&b, "PR: %d %s %s\n", entry.Number, entry.State, entry.PR)
	}
	fmt.Fprintf(&b, "Commits: %d\n\n", len(cs))
	for _, c := range limit(cs, maxTagged) {
		fmt.Fprintf(&b, "- %s %s\n", c.SHA, c.Subject)
	}
	out, err := g.Run([]byte(b.String()), []string{"mktag"})
	if err != nil {
		return "", fmt.Errorf("cannot describe the commits that people pushed to %s/%s, so nothing replaces them: %w", pub.Remote, pub.Branch, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// read lists the kept refs of pub's branch that hold commits which the
// publication lacks, with those commits. It returns nil only with an error.
func (k *keeper) read() ([]report.KeptCommits, error) {
	var refs, absent []string
	for _, ref := range report.SortedKeys(k.refs) {
		if k.lists(ref) {
			refs = append(refs, ref)
			if !k.has(k.refs[ref]) {
				absent = append(absent, ref)
			}
		}
	}
	out := []report.KeptCommits{}
	if len(refs) == 0 {
		return out, nil
	}
	if len(absent) > 0 {
		if err := k.fetch(absent...); err != nil {
			return nil, fmt.Errorf("cannot read the kept commits at %s on %s: %w", strings.Join(absent, ", "), k.pub.Remote, err)
		}
	}
	// Most refs are old ones whose commits landed or were folded in.
	entries, heads := make([]report.KeptCommits, len(refs)), make([]string, len(refs))
	listed, more := make([][]string, len(refs)), make([]int, len(refs))
	for i, ref := range refs {
		var err error
		if heads[i], err = k.g.Commit(k.refs[ref]); err != nil {
			return nil, fmt.Errorf("%s on %s names no commit: %w", ref, k.pub.Remote, err)
		}
		entries[i].Ref = ref
		// Without a tag, a person made the ref.
		if b, err := k.g.Run(nil, []string{"cat-file", "tag", k.refs[ref]}); err == nil {
			listed[i], more[i] = parseKept(string(b), &entries[i])
		}
	}
	open, err := k.reach(heads)
	if err != nil {
		return nil, err
	}
	var left []string
	for i := range refs {
		if open[heads[i]] && listed[i] == nil {
			cs, err := k.pushed(heads[i], "")
			if err != nil {
				return nil, err
			}
			listed[i] = shasOf(cs)
		}
		listed[i] = slices.DeleteFunc(listed[i], func(sha string) bool { return !open[sha] })
		left = append(left, listed[i]...)
	}
	folded, err := k.folded(left)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		listed[i] = slices.DeleteFunc(listed[i], func(sha string) bool { return folded[sha] })
		if !open[heads[i]] {
			more[i] = 0
		}
		var cs []personal
		if len(listed[i]) > 0 {
			if cs, err = k.since(heads[i], ""); err != nil {
				return nil, err
			}
			if cs, err = k.lacks(slices.DeleteFunc(cs, func(c personal) bool { return !slices.Contains(listed[i], c.SHA) })); err != nil {
				return nil, err
			}
		}
		// The PR may have been open when the ref was made.
		if p := slices.IndexFunc(k.prs, func(pr forge.PR) bool { return pr.URL == entry.PR }); p >= 0 {
			entry.State = string(k.prs[p].State)
		}
		if name(&entry, cs, more[i]); entry.Total > 0 {
			out = append(out, entry)
		}
	}
	return out, nil
}

// parseKept reads the message that writeKept wrote. It returns the commits
// listed there and how many more there were.
func parseKept(tag string, entry *report.KeptCommits) (listed []string, more int) {
	_, msg, _ := strings.Cut(tag, "\n\n")
	total := 0
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, "- "); ok {
			sha, _, _ := strings.Cut(v, " ")
			listed = append(listed, sha)
		} else if v, ok := strings.CutPrefix(l, "PR: "); ok {
			if f := strings.Fields(v); len(f) == 3 {
				entry.Number, _ = strconv.Atoi(f[0])
				entry.State, entry.PR = f[1], f[2]
			}
		} else if v, ok := strings.CutPrefix(l, "Commits: "); ok {
			total, _ = strconv.Atoi(v)
		}
	}
	return listed, max(total-len(listed), 0)
}

// keptSummary says in r which commits the remote keeps because no PR has
// them, and what a person does with them.
func keptSummary(r *report.Report, pub *report.Publication, res *report.PublishResult) {
	for _, k := range res.Kept {
		var names []string
		for _, c := range limit(k.Commits, maxListed) {
			names = append(names, short(c.SHA)+" · "+c.Subject)
		}
		if more := k.Total - len(names); more > 0 {
			names = append(names, fmt.Sprintf("and %d more", more))
		}
		from, over := "the branch "+res.Target, "What rebasebot published there has landed, so "
		if k.PR != "" {
			from, over = fmt.Sprintf("the branch of PR #%d (%s)", k.Number, k.PR), "That PR is "+k.State+", so "
			if k.State == string(forge.Open) {
				over = ""
			}
		}
		line := fmt.Sprintf("People pushed %s to %s, and no PR has %s: %s. ", plural(k.Total, "commit", "commits"), from, them(k.Total), strings.Join(names, "; "))
		did := "replaced the branch and kept"
		if res.DryRun {
			did = "would replace the branch and keep"
		}
		if k.New {
			line += capital(fmt.Sprintf("%srebasebot %s %s on %s as %s.", over, did, them(k.Total), pub.Remote, k.Ref))
		} else {
			line += fmt.Sprintf("The ref on %s is %s.", pub.Remote, k.Ref)
		}
		r.Summary = append(r.Summary, line)
		if k.New && res.DryRun {
			continue
		}
		r.NextActions = append(r.NextActions,
			report.Action{Command: "git fetch " + quote(pub.Remote) + " " + quote(k.Ref), Description: "get those commits; bring back what is still needed with a PR of its own, or fold it into its carry with rebasebot edit <carry> --fold-in <commit>"},
			report.Action{Command: "git push " + quote(pub.Remote) + " --delete " + quote(k.Ref), Description: "delete the ref once nobody needs those commits; until then every PR from " + pub.Branch + " names those that it lacks"})
	}
}

func them(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// prKept tells the reader of a PR which commits people pushed to the branch
// of an earlier one that are in neither.
func prKept(kept []report.KeptCommits) string {
	var b strings.Builder
	for _, k := range kept {
		from := "this branch"
		if k.Number > 0 && k.State != string(forge.Open) {
			from = fmt.Sprintf("the branch of #%d, which is %s", k.Number, map[bool]string{true: "merged", false: "closed"}[k.State == string(forge.Merged)])
		}
		fmt.Fprintf(&b, "**Not in this PR:** %s that somebody pushed to %s.\n\n", plural(k.Total, "commit", "commits"), from)
		for _, c := range k.Commits {
			fmt.Fprintf(&b, "- %s · %s\n", short(c.SHA), codeSpan(c.Subject))
		}
		if more := k.Total - len(k.Commits); more > 0 {
			fmt.Fprintf(&b, "- and %d more\n", more)
		}
		fmt.Fprintf(&b, "\nThe head repository keeps %s. To bring back what is still needed, fetch %s, then open a PR of its own or fold each commit into its carry with `rebasebot edit <carry> --fold-in <commit>`. Every PR from this branch that lacks them says so, until someone deletes the ref:\n\n    git fetch <remote> %s\n    git push <remote> --delete %s\n\n", them(k.Total), them(k.Total), k.Ref, k.Ref)
	}
	return b.String()
}
