package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/git"
)

// endpoint is a repository a session publishes to or resumes from: the
// remote git names, the repository as its forge names it, and the
// environment git needs to reach it.
type endpoint struct {
	remote string
	// repo is a bare repository's path, or owner/name on GitHub.
	repo string
	// env carries credentials for git network commands to this remote
	// and nothing else. Repo commands never see it.
	env []string
	gh  *github.Repo
}

// unsupportedRemote names the forges this build publishes to.
func unsupportedRemote(remote, url string) error {
	return fmt.Errorf("remote %s is %s; rebasebot publishes to GitHub (%s) or to a local bare repository (a path or file:// URL)", remote, url, github.Hosts)
}

// remoteURLs returns the URL a remote is configured with and the URL git
// contacts after insteadOf. A URL or path that names no remote is both.
func remoteURLs(g git.Repo, remote string) (configured, contacted string, err error) {
	if u, err := g.Out("remote", "get-url", remote); err == nil {
		configured = u
		if c, err := g.Out("config", "--get", "remote."+remote+".url"); err == nil && c != "" {
			configured = c
		}
		return configured, u, nil
	}
	if strings.Contains(remote, "/") || strings.Contains(remote, ":") {
		return remote, remote, nil
	}
	return "", "", fmt.Errorf("no Git remote named %q; add it with git remote add %s <url>", remote, quote(remote))
}

// githubRepo is the GitHub repository behind the URLs of a remote. The one
// that Git contacts names it. The configured one does only while the other is
// no GitHub URL, as with a mirror.
func githubRepo(configured, contacted string) (github.Repo, bool) {
	if r, ok := github.ParseRemote(contacted); ok {
		return r, true
	}
	return github.ParseRemote(configured)
}

// resolveRemote finds the forge behind a remote name, URL or path.
func resolveRemote(g git.Repo, remote string, creds github.Credentials) (*endpoint, error) {
	configured, contacted, err := remoteURLs(g, remote)
	if err != nil {
		return nil, err
	}
	if r, ok := githubRepo(configured, contacted); ok {
		env, err := github.GitEnv(contacted, r, creds)
		if err != nil {
			return nil, err
		}
		return &endpoint{remote: remote, repo: r.FullName(), env: env, gh: &r}, nil
	}
	top, err := g.Out("rev-parse", "--show-toplevel")
	if err != nil {
		top = g.Dir
	}
	if p, ok := local.RepoPath(contacted, top); ok {
		return &endpoint{remote: remote, repo: p}, nil
	}
	return nil, unsupportedRemote(remote, configured)
}

// open returns the forge that holds the endpoint's PRs. On GitHub they
// live in base, an owner/name; the local forge keeps them in forgeDir.
func (e *endpoint) open(base, forgeDir string, creds github.Credentials) (forge.Forge, error) {
	if e.gh == nil {
		return local.Open(e.repo, forgeDir)
	}
	r, err := e.gh.WithFullName(base)
	if err != nil {
		return nil, err
	}
	return github.Open(r, creds)
}

// baseRepo names the GitHub repository a PR into branch base targets:
// the repository base tracks, else the only other GitHub remote whose
// copy of base is the destination, else the head repository itself.
func baseRepo(g git.Repo, e *endpoint, base, dest string) string {
	same := func(remote string) (github.Repo, bool) {
		configured, contacted, err := remoteURLs(g, remote)
		if err != nil {
			return github.Repo{}, false
		}
		r, ok := githubRepo(configured, contacted)
		return r, ok && strings.EqualFold(r.Host, e.gh.Host)
	}
	if remote, err := g.Out("config", "--get", "branch."+base+".remote"); err == nil && remote != "" && remote != "." {
		if r, ok := same(remote); ok {
			return r.FullName()
		}
	}
	names, _ := g.Lines("remote")
	var found []string
	for _, n := range names {
		if tip, err := g.Commit("refs/remotes/" + n + "/" + base); err != nil || tip != dest {
			continue
		}
		if r, ok := same(n); ok && !r.Same(*e.gh) && !slices.Contains(found, r.FullName()) {
			found = append(found, r.FullName())
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return e.repo
}

// publishedBranch is a branch rebasebot published and, if one is open, its PR.
type publishedBranch struct {
	pr           *forge.PR
	ep           *endpoint
	baseRepo     string
	branch, base string
}

// openTarget finds what resume was asked for: the PR a URL names, or the
// branch <remote>/<branch> with its open PR into the base it was published for,
// if it has one.
func openTarget(g git.Repo, target string, o ResumeOptions) (*publishedBranch, error) {
	remote, branch, ok := strings.Cut(target, "/")
	names, err := g.Lines("remote")
	if err != nil {
		return nil, err
	}
	if !ok || branch == "" || !slices.Contains(names, remote) {
		pr, ep, baseRepo, err := openPR(g, target, o)
		if err != nil {
			return nil, err
		}
		return &publishedBranch{pr: pr, ep: ep, baseRepo: baseRepo, branch: pr.HeadBranch, base: pr.BaseBranch}, nil
	}
	if _, err := g.Out("check-ref-format", branchRef(branch)); err != nil {
		return nil, fmt.Errorf("%q names an invalid branch %q", target, branch)
	}
	ep, err := resolveRemote(g, remote, o.GitHub)
	if err != nil {
		return nil, err
	}
	refs, err := lsRemote(g, ep.env, remote, recordRef(branch))
	if err != nil {
		return nil, err
	}
	record := refs[recordRef(branch)]
	if record == "" {
		return nil, fmt.Errorf("rebasebot published no branch %s to %s (no %s); nothing to resume", branch, remote, recordRef(branch))
	}
	m, err := readManifest(g, ep.env, remote, recordRef(branch), record)
	if err != nil {
		return nil, err
	}
	b := &publishedBranch{ep: ep, branch: branch, base: m.Base}
	if ep.gh != nil {
		b.baseRepo = baseRepo(g, ep, m.Base, m.Session.Inputs.DestTip)
	}
	f, err := ep.open(b.baseRepo, o.ForgeDir, o.GitHub)
	if err != nil {
		return nil, err
	}
	look, err := forge.Find(f, ep.repo, branch, b.base)
	if err != nil {
		return nil, err
	}
	b.pr = look.Open
	return b, nil
}

// openPR reads the PR a URL names and finds the remote that holds
// its head branch. On GitHub that is the local remote for the head
// repository, by owner and name over any transport, else its HTTPS URL.
// It also returns the base repository, which only GitHub names.
func openPR(g git.Repo, url string, o ResumeOptions) (*forge.PR, *endpoint, string, error) {
	if base, _, ok := github.ParsePR(url); ok {
		f, err := github.Open(base, o.GitHub)
		if err != nil {
			return nil, nil, "", err
		}
		pr, err := f.Get(url)
		if err != nil {
			return nil, nil, "", err
		}
		head, err := base.WithFullName(pr.HeadRepo)
		if err != nil {
			return nil, nil, "", fmt.Errorf("the head repository of PR #%d is gone, so its branch cannot be fetched; nothing to resume", pr.Number)
		}
		e, err := githubRemote(g, head, o.GitHub)
		if err != nil {
			return nil, nil, "", err
		}
		return pr, e, base.FullName(), nil
	}
	if !strings.HasPrefix(url, local.Scheme) {
		return nil, nil, "", fmt.Errorf("%q is not a PR URL rebasebot reads: https://<host>/<owner>/<repo>/pull/<n> on GitHub (%s), or %s<bare-repo>/pull/<n>; <remote>/<branch> with the name of a Git remote resumes a published branch without a PR", url, github.Hosts, local.Scheme)
	}
	repo, _, err := local.ParseURL(url)
	if err != nil {
		return nil, nil, "", err
	}
	f, err := local.Open(repo, o.ForgeDir)
	if err != nil {
		return nil, nil, "", err
	}
	pr, err := f.Get(url)
	if err != nil {
		return nil, nil, "", err
	}
	remote, err := remoteFor(g, pr.HeadRepo)
	if err != nil {
		return nil, nil, "", err
	}
	return pr, &endpoint{remote: remote, repo: pr.HeadRepo}, "", nil
}

// githubRemote is the endpoint for a GitHub repository: the first local
// remote that names it, or its HTTPS URL.
func githubRemote(g git.Repo, repo github.Repo, creds github.Credentials) (*endpoint, error) {
	names, err := g.Lines("remote")
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		configured, contacted, err := remoteURLs(g, n)
		if err != nil {
			continue
		}
		if r, ok := githubRepo(configured, contacted); ok && r.Same(repo) {
			return resolveRemote(g, n, creds)
		}
	}
	return resolveRemote(g, repo.CloneURL(), creds)
}
