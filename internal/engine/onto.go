package engine

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// ontoFor returns the upstream revision plan, sync and replay start
// from: the one --onto named, else the one the destination policy's
// onto: selects among local refs. The result is a full ref name when a
// selector chose it, so the report and the PR title name the branch or
// tag. cmdLine is the command without --onto, for the choices an error
// offers.
func ontoFor(g git.Repo, cli, cmdLine string) (string, error) {
	if cli != "" {
		return cli, nil
	}
	dest, err := g.Commit("HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot resolve the destination HEAD: %w", err)
	}
	pol, err := loadPolicy(g, dest)
	if err != nil {
		return "", err
	}
	if pol.Onto == "" {
		return "", noOnto(g, cmdLine)
	}
	sel, err := policy.ParseOnto(pol.Onto)
	if err != nil {
		return "", fmt.Errorf("the destination %s has an invalid policy: %w", short(dest), err)
	}
	switch sel.Kind {
	case policy.LatestTag:
		return latestTag(g, pol.Onto, sel)
	case policy.LatestBranch:
		return latestBranch(g, pol, sel, cmdLine)
	}
	return literalOnto(g, pol, sel.Ref, cmdLine)
}

// latestTag selects the highest local tag the glob matches.
func latestTag(g git.Repo, setting string, sel policy.Onto) (string, error) {
	refs, err := g.Lines("for-each-ref", "--format=%(refname)", "refs/tags/")
	if err != nil {
		return "", err
	}
	var names []string
	for _, ref := range refs {
		if name := strings.TrimPrefix(ref, "refs/tags/"); sel.Match(name) {
			names = append(names, name)
		}
	}
	best := policy.Latest(names)
	if best == "" {
		return "", fmt.Errorf("onto: %s in %s matches no local tag; fetch upstream's tags (git fetch --tags <remote>) or pass --onto", setting, policy.File)
	}
	return "refs/tags/" + best, nil
}

// latestBranch selects the highest remote-tracking branch the glob
// matches on the upstream remote: the remote whose URL is the policy's
// upstream:, or without one the only remote with a matching branch.
func latestBranch(g git.Repo, pol policy.Policy, sel policy.Onto, cmdLine string) (string, error) {
	remotes, err := upstreamRemotes(g, pol.Upstream)
	if err != nil {
		return "", err
	}
	if pol.Upstream != "" && len(remotes) == 0 {
		return "", noUpstreamRemote(g, pol.Upstream)
	}
	type pick struct{ remote, branch string }
	var found []pick
	for _, rm := range remotes {
		refs, err := g.Lines("for-each-ref", "--format=%(refname)", "refs/remotes/"+rm+"/")
		if err != nil {
			return "", err
		}
		var names []string
		for _, ref := range refs {
			if name := strings.TrimPrefix(ref, "refs/remotes/"+rm+"/"); name != "HEAD" && sel.Match(name) {
				names = append(names, name)
			}
		}
		if best := policy.Latest(names); best != "" {
			found = append(found, pick{rm, best})
		}
	}
	switch len(found) {
	case 0:
		where := "any remote"
		if len(remotes) > 0 {
			where = "remote " + strings.Join(remotes, ", ")
		}
		return "", fmt.Errorf("onto: %s in %s matches no branch of %s; fetch upstream (git fetch <remote>) or pass --onto", pol.Onto, policy.File, where)
	case 1:
		return "refs/remotes/" + found[0].remote + "/" + found[0].branch, nil
	}
	var as []report.Action
	var on []string
	for _, f := range found {
		ref := "refs/remotes/" + f.remote + "/" + f.branch
		as = append(as, report.Action{Command: cmdLine + " --onto " + quote(ref), Description: "replay onto " + f.remote + "'s " + f.branch})
		on = append(on, f.remote)
	}
	msg := fmt.Sprintf("onto: %s matches branches on %d remotes (%s), so the upstream is ambiguous; set upstream: in %s to its URL, or pass --onto",
		pol.Onto, len(found), strings.Join(on, ", "), policy.File)
	if pol.Upstream != "" {
		msg = fmt.Sprintf("onto: %s matches branches on %d remotes whose URL is %s; pass --onto to choose", pol.Onto, len(found), pol.Upstream)
	}
	return "", &AmbiguousError{Msg: msg, Choices: as}
}

// literalOnto resolves an onto: that names a ref or commit. When the
// policy's upstream: is set, an unqualified branch name such as main is
// resolved against the matching upstream remote(s) and never silently
// falls back to a local branch of the same name.
func literalOnto(g git.Repo, pol policy.Policy, ref, cmdLine string) (string, error) {
	if strings.HasPrefix(ref, "refs/") {
		if _, err := g.Commit(ref); err == nil {
			return ref, nil
		}
		return "", fmt.Errorf("onto: %s in %s names no commit here; fetch upstream (git fetch <remote>) or pass --onto", ref, policy.File)
	}
	if pol.Upstream != "" {
		remotes, err := upstreamRemotes(g, pol.Upstream)
		if err != nil {
			return "", err
		}
		var found []struct{ remote, full string }
		for _, rm := range remotes {
			tracking := "refs/remotes/" + rm + "/" + ref
			if _, err := g.Commit(tracking); err == nil {
				found = append(found, struct{ remote, full string }{rm, tracking})
			}
		}
		switch len(found) {
		case 1:
			return found[0].full, nil
		default:
			if len(found) > 1 {
				var as []report.Action
				var on []string
				for _, f := range found {
					as = append(as, report.Action{Command: cmdLine + " --onto " + quote(f.full), Description: "replay onto " + f.remote + "'s " + ref})
					on = append(on, f.remote)
				}
				return "", &AmbiguousError{
					Msg:     fmt.Sprintf("onto: %s matches branches on %d remotes (%s) whose URL is %s; pass --onto to choose", ref, len(found), strings.Join(on, ", "), pol.Upstream),
					Choices: as,
				}
			}
		}
		if _, err := g.Commit("refs/remotes/" + ref); err == nil {
			return "refs/remotes/" + ref, nil
		}
		if _, err := g.Commit("refs/tags/" + ref); err == nil {
			return "refs/tags/" + ref, nil
		}
		if isHexCommit(ref) {
			if _, err := g.Commit(ref); err == nil {
				return ref, nil
			}
		}
		if len(remotes) == 0 {
			return "", noUpstreamRemote(g, pol.Upstream)
		}
		return "", fmt.Errorf("onto: %s in %s matches no branch on remote %s; fetch upstream (git fetch %s) or pass --onto", ref, policy.File, strings.Join(remotes, ", "), remotes[0])
	}
	if _, err := g.Commit(ref); err == nil {
		return ref, nil
	}
	return "", fmt.Errorf("onto: %s in %s names no commit here; fetch upstream (git fetch <remote>) or pass --onto", ref, policy.File)
}

func isHexCommit(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// upstreamRemotes lists the remotes that are upstream: those whose
// configured or contacted URL is the same repository as upstream, or the
// remote named upstream. Without an upstream every remote qualifies.
func upstreamRemotes(g git.Repo, upstream string) ([]string, error) {
	names, err := g.Lines("remote")
	if err != nil {
		return nil, err
	}
	if upstream == "" {
		return names, nil
	}
	top, err := g.Out("rev-parse", "--show-toplevel")
	if err != nil {
		top = g.Dir
	}
	want := sameRepoKey(upstream, top)
	var out []string
	for _, n := range names {
		if n == upstream {
			out = append(out, n)
			continue
		}
		configured, contacted, err := remoteURLs(g, n)
		if err != nil {
			continue
		}
		if sameRepoKey(configured, top) == want || sameRepoKey(contacted, top) == want {
			out = append(out, n)
		}
	}
	return out, nil
}

// sameRepoKey normalizes a repository URL so that HTTPS, SSH and scp-like
// forms of one repository compare equal: the host without user or port,
// and the path without a trailing .git or slash, case-folded. A local
// path becomes its absolute, symlink-free form, relative to base.
func sameRepoKey(raw, base string) string {
	s := strings.TrimSpace(raw)
	trim := func(p string) string {
		p = strings.TrimRight(p, "/")
		p = strings.TrimSuffix(p, ".git")
		return strings.Trim(p, "/")
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			if u.Scheme == "file" {
				return "file:" + localKey(u.Path, base)
			}
			return strings.ToLower(u.Hostname() + "/" + trim(u.Path))
		}
	}
	if host, path, ok := strings.Cut(s, ":"); ok && !strings.Contains(host, "/") && len(host) > 1 {
		if _, h, ok := strings.Cut(host, "@"); ok {
			host = h
		}
		return strings.ToLower(host + "/" + trim(path))
	}
	return "file:" + localKey(s, base)
}

func localKey(p, base string) string {
	if !filepath.IsAbs(p) {
		p = filepath.Join(base, p)
	}
	p = filepath.Clean(p)
	if e, err := filepath.EvalSymlinks(p); err == nil {
		p = e
	}
	return strings.TrimSuffix(p, string(filepath.Separator))
}

// fetchOnto brings the upstream commit onto here when a full commit ID names
// it and this clone lacks it, as a fresh clone of a fork does when upstream
// is another repository. It asks the remotes that are upstream for the
// policy at dest, or the address in upstream: itself, and then head, where
// the PR's branch is. Without upstream: every remote may have it. Only head
// gets the forge's credentials.
func fetchOnto(g git.Repo, head *endpoint, dest, onto string) error {
	if !fullID.MatchString(onto) {
		return nil
	}
	if _, err := g.Commit(onto); err == nil {
		return nil
	}
	tip, err := g.Commit(dest)
	if err != nil {
		return nil // start says what is wrong with dest
	}
	pol, err := loadPolicy(g, tip)
	if err != nil {
		return err
	}
	from, err := upstreamRemotes(g, pol.Upstream)
	if err != nil {
		return err
	}
	if len(from) == 0 && strings.ContainsAny(pol.Upstream, "/:") {
		from = []string{pol.Upstream}
	}
	address := "<upstream-url>"
	if pol.Upstream != "" && len(from) > 0 {
		address = quote(from[0])
	}
	if !slices.Contains(from, head.remote) {
		from = append(from, head.remote)
	}
	why := ""
	for _, remote := range from {
		var env []string
		if remote == head.remote {
			env = head.env
		}
		_, err := g.RunEnv(env, nil, []string{"fetch", "-q", "--no-tags", "--", remote, onto})
		if err == nil {
			_, err = g.Commit(onto)
		}
		if err == nil {
			return nil
		}
		if why == "" {
			why = err.Error()
			var ge *git.Error
			if errors.As(err, &ge) && strings.TrimSpace(ge.Stderr) != "" {
				why, _, _ = strings.Cut(strings.TrimSpace(ge.Stderr), "\n")
			}
		}
	}
	then := "fetch it, then run the command again"
	if pol.Upstream == "" {
		then += "; with upstream: in " + policy.File + " rebasebot fetches it itself"
	}
	return &AmbiguousError{Msg: fmt.Sprintf("this clone lacks the upstream commit %s, and it could not be fetched from %s; nothing resumed: %s", short(onto), strings.Join(from, " or "), why),
		Choices: []report.Action{{Command: "git fetch --no-tags " + address + " " + onto, Description: then}}}
}

// noUpstreamRemote fails closed when no remote is the policy's upstream:.
func noUpstreamRemote(g git.Repo, upstream string) error {
	names, _ := g.Lines("remote")
	var have []string
	for _, n := range names {
		if u, err := g.Out("remote", "get-url", n); err == nil {
			have = append(have, n+" "+u)
		}
	}
	msg := fmt.Sprintf("no remote has the URL of upstream: %s in %s, so onto: cannot pick its branch", upstream, policy.File)
	if len(have) > 0 {
		msg += "; the remotes are " + strings.Join(have, ", ")
	}
	return &AmbiguousError{Msg: msg, Choices: []report.Action{{Command: "git remote add upstream " + quote(upstream) + " && git fetch upstream", Description: "add and fetch upstream, then run the command again"}}}
}

// noOnto fails closed when neither --onto nor onto: names the upstream,
// listing the remote-tracking branches it could replay onto.
func noOnto(g git.Repo, cmdLine string) error {
	refs, err := g.Lines("for-each-ref", "--format=%(refname)", "refs/remotes/")
	if err != nil {
		return err
	}
	refs = slices.DeleteFunc(refs, func(r string) bool { return strings.HasSuffix(r, "/HEAD") })
	// The usual upstream branches lead.
	rank := func(r string) int {
		if strings.HasSuffix(r, "/main") || strings.HasSuffix(r, "/master") {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(refs, func(a, b string) int { return rank(a) - rank(b) })
	var as []report.Action
	for _, ref := range limit(refs, 8) {
		as = append(as, report.Action{Command: cmdLine + " --onto " + quote(ref), Description: "replay onto " + strings.TrimPrefix(ref, "refs/remotes/")})
	}
	if len(refs) == 0 {
		as = append(as, report.Action{Command: "git remote add upstream <url> && git fetch upstream", Description: "fetch upstream, then pass --onto with one of its branches"})
	}
	as = append(as, report.Action{Command: "rebasebot init --upstream <url> --onto <ref-or-selector>", Description: "or write upstream: and onto: to " + policy.File + ", commit it on the destination, and run again"})
	return &AmbiguousError{Msg: fmt.Sprintf("no upstream to replay onto: pass --onto <ref>, or set onto: in the destination's %s", policy.File), Choices: as}
}
