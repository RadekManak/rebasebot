package plan

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
)

var (
	squashSuffix = regexp.MustCompile(` ?\(#([1-9]\d*)\)$`)
	mergePrefix  = regexp.MustCompile(`^Merge pull request #([1-9]\d*) from `)
	revertedSHA  = regexp.MustCompile(`(?i)\breverts commit ([0-9a-f]{7,64})\b(,\s+reversing)?`)
	revertedPR   = regexp.MustCompile(`(?i)\breverts (?:pull request |pr )?(?:[\w.-]+/[\w.-]+)?#([1-9]\d*)\b`)
)

// landing is a commit that brought a pull request into a branch.
type landing struct {
	sha   string
	merge bool
}

// revert is a commit that takes others back, named by commit or by the
// pull request that brought them.
type revert struct {
	sha  string
	shas []string
	prs  []int
	// ofMerge says that the message names a merge, which takes back all
	// that the merge brought in.
	ofMerge bool
	// pr is the pull request the revert itself came by, when its subject
	// names it.
	pr int
}

// absorbedPRs finds which of prs onto's history merged, by the subjects
// GitHub writes: a squash merge ending in (#N), or a merge commit with
// two or more parents starting Merge pull request #N from. It maps each to
// the newest such commit that upstream has not reverted since. For a PR
// whose every merge is reverted, reverted says so.
func absorbedPRs(g git.Repo, onto string, prs []int) (absorbed map[int]string, reverted map[int]string, err error) {
	merged := map[int][]landing{}
	for len(prs) > 0 {
		n := min(len(prs), 200)
		batch := prs[:n]
		prs = prs[n:]
		var greps []string
		for _, pr := range batch {
			greps = append(greps, "--grep=#"+strconv.Itoa(pr))
		}
		err := eachMessage(g, append(greps, onto, "--"), func(sha string, merge bool, subject, _ string) {
			pr, back := landed(subject, merge)
			if !back && slices.Contains(batch, pr) {
				merged[pr] = append(merged[pr], landing{sha, merge})
			}
		})
		if err != nil {
			return nil, nil, fmt.Errorf("searching %s for merged upstream PRs: %w", short(onto), err)
		}
	}
	absorbed, reverted = map[int]string{}, map[int]string{}
	if len(merged) == 0 {
		return absorbed, reverted, nil
	}
	var rs []revert
	err = eachMessage(g, []string{"--grep=evert", onto, "--"}, func(sha string, merge bool, subject, body string) {
		if r := reverts(subject, body); len(r.shas)+len(r.prs) > 0 && !merge {
			r.sha = sha
			rs = append(rs, r)
		}
	})
	if err != nil {
		return nil, nil, fmt.Errorf("searching %s for reverts: %w", short(onto), err)
	}
	for pr, ls := range merged {
		why := ""
		for _, l := range ls {
			by, err := undone(g, onto, rs, l, pr)
			if err != nil {
				return nil, nil, err
			}
			if by == "" {
				absorbed[pr] = l.sha
				break
			}
			if why == "" {
				why = fmt.Sprintf("upstream merged #%d in %s and reverted it in %s", pr, short(l.sha), short(by))
			}
		}
		if absorbed[pr] == "" {
			reverted[pr] = why
		}
	}
	return absorbed, reverted, nil
}

// eachMessage reads the commits git log --fixed-strings lists for args.
func eachMessage(g git.Repo, args []string, do func(sha string, merge bool, subject, body string)) error {
	out, err := g.Run(nil, append([]string{"log", "-z", "--fixed-strings", "--format=%H%x1f%P%x1f%s%x1f%b"}, args...))
	if err != nil {
		return err
	}
	for _, rec := range strings.Split(string(out), "\x00") {
		if f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x1f", 4); len(f) == 4 {
			do(f[0], len(strings.Fields(f[1])) > 1, strings.TrimRight(f[2], " \t"), f[3])
		}
	}
	return nil
}

// landed is the pull request that a commit with this subject landed. back
// says that the subject only quotes it, in order to revert it. A revert of
// a revert, or a reapply, lands it again.
func landed(subject string, merge bool) (pr int, back bool) {
	quoted := false
	for {
		inner, reapply := "", false
		s := squashSuffix.ReplaceAllString(subject, "")
		for _, prefix := range []string{`Revert "`, `Reapply "`} {
			if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, `"`) && len(s) > len(prefix) {
				inner, reapply = s[len(prefix):len(s)-1], prefix == `Reapply "`
			}
		}
		if inner == "" {
			break
		}
		subject, quoted = inner, true
		if !reapply {
			back = !back
		}
	}
	m := squashSuffix.FindStringSubmatch(subject)
	if m == nil && (merge || quoted) {
		m = mergePrefix.FindStringSubmatch(subject)
	}
	if m == nil {
		return 0, back
	}
	pr, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, back
	}
	return pr, back
}

// reverts reads what a commit says it takes back: the commits and pull
// requests its message names after "reverts", and the one its subject
// quotes.
func reverts(subject, body string) revert {
	var r revert
	for _, m := range revertedSHA.FindAllStringSubmatch(body, -1) {
		r.shas = append(r.shas, m[1])
		r.ofMerge = r.ofMerge || m[2] != ""
	}
	for _, m := range revertedPR.FindAllStringSubmatch(body, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			r.prs = append(r.prs, n)
		}
	}
	if pr, back := landed(subject, false); back && pr != 0 {
		r.prs = append(r.prs, pr)
	}
	if m := squashSuffix.FindStringSubmatch(subject); m != nil {
		r.pr, _ = strconv.Atoi(m[1])
	}
	return r
}

// undone returns a revert that takes l back and stands, or "". A revert
// comes after l and names it, a commit that the merge l brought in, a merge
// that brought l in, or pr, by which l landed. One that is itself taken
// back does not stand.
func undone(g git.Repo, onto string, rs []revert, l landing, pr int) (string, error) {
	brought, later := []string{l.sha}, []string(nil)
	var err error
	if l.merge {
		if brought, err = g.Lines("rev-list", l.sha, "^"+l.sha+"^1"); err != nil {
			return "", err
		}
	}
	if slices.ContainsFunc(rs, func(r revert) bool { return r.ofMerge }) {
		if later, err = g.Lines("rev-list", "--merges", "--ancestry-path", l.sha+".."+onto); err != nil {
			return "", err
		}
	}
	for _, r := range rs {
		named := pr != 0 && slices.Contains(r.prs, pr)
		for _, s := range r.shas {
			is := func(c string) bool { return strings.HasPrefix(c, s) }
			named = named || slices.ContainsFunc(brought, is)
			if !named && r.ofMerge && slices.ContainsFunc(later, is) {
				had, err := g.IsAncestor(l.sha, s+"^1")
				if err != nil {
					return "", err
				}
				named = !had
			}
		}
		if !named || r.sha == l.sha {
			continue
		}
		if after, err := g.IsAncestor(l.sha, r.sha); err != nil {
			return "", err
		} else if !after {
			continue
		}
		back, err := undone(g, onto, rs, landing{sha: r.sha}, r.pr)
		if err != nil {
			return "", err
		}
		if back == "" {
			return r.sha, nil
		}
	}
	return "", nil
}
