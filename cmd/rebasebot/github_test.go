package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
	"github.com/openshift-eng/rebasebot/internal/forge/local"
	"github.com/openshift-eng/rebasebot/internal/report"
)

const (
	ghToken  = "ghp_rebasebotTestToken0123456789"
	ghRemote = "https://github.test/acme/fork.git"
	ghPR     = "https://github.test/acme/fork/pull/1"
)

// githubFork is the publish fork with origin on a GitHub host the fake
// API serves. Git reaches the bare repository through insteadOf, so
// origin looks like GitHub to rebasebot and stays local to git.
type githubFork struct {
	*publishFork
	gh *githubtest.Server
}

func newGitHubFork(t *testing.T) *githubFork {
	f := newPublishFork(t)
	gh := githubtest.New("github.test", ghToken)
	t.Cleanup(gh.Close)
	remote := f.remote
	gh.Set(func(s *githubtest.Server) {
		s.HeadSHA = func(repo, branch string) string {
			out, err := exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		}
	})
	for k, v := range map[string]string{"GH_HOST": "github.test", "REBASEBOT_GITHUB_API_URL": gh.URL, "GITHUB_TOKEN": ghToken,
		"GH_TOKEN": "", "GITHUB_SERVER_URL": "", "GITHUB_API_URL": "", "REBASEBOT_GITHUB_APP_ID": "", "REBASEBOT_GITHUB_APP_KEY": "",
		"GITHUB_RUN_ID": "", "GITHUB_REPOSITORY": ""} {
		setenv(t, k, v)
	}
	f.git("remote", "set-url", "origin", ghRemote)
	f.git("config", "url."+f.remote+".insteadOf", ghRemote)
	f.url = ghPR
	return &githubFork{publishFork: f, gh: gh}
}

// withoutGh leaves only git on PATH, so no gh login can supply a token.
func withoutGh(t *testing.T) {
	dir := t.TempDir()
	for _, tool := range []string{"git", "sh"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	setenv(t, "PATH", dir)
}

// assertNoSecret fails when secret is in any file under dirs.
func assertNoSecret(t *testing.T, secret string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return nil
			}
			if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), secret) {
				t.Errorf("%s holds the token", p)
			}
			return nil
		})
	}
}

// Stage 1 opens a draft PR with a failing check on GitHub, and a rerun
// writes nothing. A fresh clone resumes the PR by its URL with no remote
// configured for it, resolves the conflict, and publishes a ready PR
// with a passing check. The token never reaches a file or the output.
func TestGitHubPublishResumeRepublish(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)

	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Outcome != report.NeedsResolver || a.Publish == nil || a.Publish.Action != "pushed" || a.Publish.PR == nil ||
		a.Publish.PR.URL != ghPR || a.Publish.PR.Action != "created" || !a.Publish.PR.Draft {
		t.Fatalf("stage 1: exit %d (%s) publish %+v", code, a.Reason, a.Publish)
	}
	prs := f.gh.PRs()
	if len(prs) != 1 || prs[0].Base != "acme/fork" || prs[0].HeadRepo != "acme/fork" || prs[0].HeadRef != "rebase-main" || prs[0].BaseRef != "main" ||
		!prs[0].Draft || !strings.Contains(prs[0].Body, "rebasebot resume "+ghPR) {
		t.Fatalf("PRs after stage 1: %+v", prs)
	}
	if got := f.bare("rev-parse", "refs/heads/rebase-main"); got != a.Head {
		t.Fatalf("remote branch %s, want %s", got, a.Head)
	}
	checks := f.gh.Checks()
	if len(checks) != 1 || checks[0].HeadSHA != a.Head || checks[0].Conclusion != "failure" || checks[0].ExternalID == "" || len(checks[0].Annotations) == 0 {
		t.Fatalf("checks after stage 1: %+v", checks)
	}

	writes := f.gh.Writes()
	again, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || again.Publish.Action != "unchanged" || again.Publish.PR.Action != "unchanged" || f.gh.Writes() != writes {
		t.Fatalf("stage 1 again: exit %d publish %+v, %d writes", code, again.Publish, f.gh.Writes()-writes)
	}

	b := f.clone()
	b.git("config", "url."+f.remote+".insteadOf", ghRemote)
	res, code := b.json("resume", ghPR)
	if code != 0 || res.Outcome != report.NeedsResolver || res.Publication == nil || res.Publication.PR != ghPR ||
		res.Publication.ExpectedHead != a.Head || res.Session.ID != a.Session.ID || res.Head != a.Head {
		t.Fatalf("resume: exit %d (%s) publication %+v", code, res.Reason, res.Publication)
	}
	opened, _ := b.json("next")
	b.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if done, code := b.json("continue"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	pub, code := b.json("publish")
	if code != 0 || pub.Publish.Action != "pushed" || pub.Publish.PR.Action != "updated" || pub.Publish.PR.Draft {
		t.Fatalf("publish: exit %d (%s) publish %+v", code, pub.Reason, pub.Publish)
	}
	pr := f.gh.PRs()[0]
	if pr.Draft || !record(t, forge.PR{Body: pr.Body}).HasResolverWork {
		t.Fatalf("PR after publish: %+v", pr)
	}
	head := f.bare("rev-parse", "refs/heads/rebase-main")
	if head != pub.Head {
		t.Fatalf("remote branch %s, want %s", head, pub.Head)
	}
	if i := slices.IndexFunc(f.gh.Checks(), func(c githubtest.CheckRun) bool { return c.HeadSHA == head }); i < 0 || f.gh.Checks()[i].Conclusion != "success" {
		t.Fatalf("checks after publish: %+v", f.gh.Checks())
	}

	for _, r := range []result{b.cli("publish"), b.cli("status"), b.cli("report")} {
		if strings.Contains(r.stdout+r.stderr, ghToken) {
			t.Fatal("the output holds the token")
		}
	}
	assertNoSecret(t, ghToken, filepath.Join(f.dir, ".git"), filepath.Join(b.dir, ".git"), f.remote)
	for _, req := range f.gh.Requests() {
		if req.Auth != "Bearer "+ghToken {
			t.Fatalf("%s %s sent %q", req.Method, req.Path, req.Auth)
		}
	}
}

// A token that cannot create check runs posts a commit status instead,
// once, and a repository that refuses merge commits gets a warning.
func TestGitHubCommitStatusAndMergeCommitWarning(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	no := false
	f.gh.Set(func(s *githubtest.Server) { s.ChecksForbidden, s.AllowMergeCommit = true, &no })

	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Publish == nil || a.Publish.Check == nil || a.Publish.Check.Conclusion != "fail" {
		t.Fatalf("sync: exit %d (%s) publish %+v", code, a.Reason, a.Publish)
	}
	st := f.gh.Statuses()
	if len(st) != 1 || st[0].SHA != a.Head || st[0].Context != forge.CheckName || st[0].State != "failure" || len(st[0].Description) > 140 ||
		!strings.Contains(st[0].TargetURL, "#rebasebot-") {
		t.Fatalf("statuses: %+v", st)
	}
	if len(f.gh.Checks()) != 0 {
		t.Fatalf("a check run was created: %+v", f.gh.Checks())
	}
	if !strings.Contains(strings.Join(a.Summary, " "), "acme/fork does not allow merge commits") {
		t.Fatalf("summary lacks the merge-commit warning: %q", a.Summary)
	}

	writes := f.gh.Writes()
	if again, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || again.Publish.Action != "unchanged" || f.gh.Writes() != writes {
		t.Fatalf("sync again: exit %d publish %+v, %d writes", code, again.Publish, f.gh.Writes()-writes)
	}
}

// publish --dry-run on a head the remote does not hold yet previews the
// PR and the check without asking GitHub about that head, which GitHub
// would refuse with 422, and writes nothing.
func TestGitHubPublishDryRunUnpushedHead(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	remote := f.remote
	onRemote := func(sha string) bool {
		return exec.Command("git", "--git-dir", remote, "cat-file", "-e", sha+"^{commit}").Run() == nil
	}
	f.gh.Set(func(s *githubtest.Server) {
		s.KnownCommit = func(repo, sha string) bool { return onRemote(sha) }
	})
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Publish == nil || a.Publish.Action != "pushed" {
		t.Fatalf("stage 1: exit %d (%s) publish %+v", code, a.Reason, a.Publish)
	}
	opened, _ := f.json("next")
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	done, code := f.json("continue")
	if code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	if onRemote(done.Head) {
		t.Fatal("the remote already holds the repaired head")
	}

	writes, before := f.gh.Writes(), len(f.gh.Requests())
	preview, code := f.json("publish", "--dry-run")
	if p := preview.Publish; code != 0 || p == nil || !p.DryRun || p.Action != "pushed" || p.PR == nil || p.PR.Action != "updated" ||
		p.Check == nil || !p.Check.Posted || p.Check.HeadSHA != done.Head || p.Check.Conclusion != "pass" {
		t.Fatalf("publish --dry-run: exit %d (%s) publish %+v", code, preview.Reason, preview.Publish)
	}
	if f.gh.Writes() != writes {
		t.Fatalf("publish --dry-run wrote %d times", f.gh.Writes()-writes)
	}
	for _, req := range f.gh.Requests()[before:] {
		if strings.Contains(req.Path, done.Head) {
			t.Fatalf("publish --dry-run asked GitHub about the unpushed head: %s %s", req.Method, req.Path)
		}
	}
	if onRemote(done.Head) {
		t.Fatal("publish --dry-run pushed the head")
	}

	if pub, code := f.json("publish"); code != 0 || pub.Publish.Check == nil || !pub.Publish.Check.Posted {
		t.Fatalf("publish: exit %d (%s) publish %+v", code, pub.Reason, pub.Publish)
	}
	if again, code := f.json("publish", "--dry-run"); code != 0 || again.Publish.Check == nil || again.Publish.Check.Posted {
		t.Fatalf("publish --dry-run on the pushed head: exit %d (%s) publish %+v", code, again.Reason, again.Publish)
	}
}

// The check links the PR, or the GitHub Actions run that posts it. A
// new run of the same check posts nothing, so only content changes
// churn the check.
func TestGitHubCheckDetailsURL(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Publish == nil {
		t.Fatalf("stage 1: exit %d (%s)", code, a.Reason)
	}
	if checks := f.gh.Checks(); len(checks) != 1 || checks[0].DetailsURL != ghPR {
		t.Fatalf("checks after stage 1: %+v", checks)
	}
	if req := f.gh.Requests(); !slices.ContainsFunc(req, func(r githubtest.Request) bool {
		return r.Method == "POST" && strings.HasSuffix(r.Path, "/check-runs") && strings.Contains(r.Body, `"details_url":"`+ghPR+`"`)
	}) {
		t.Fatal("no check run POST carried details_url")
	}

	setenv(t, "GITHUB_SERVER_URL", "https://github.test/")
	setenv(t, "GITHUB_REPOSITORY", "acme/fork")
	setenv(t, "GITHUB_RUN_ID", "42")
	writes := f.gh.Writes()
	if again, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || again.Publish.Check == nil || again.Publish.Check.Posted || f.gh.Writes() != writes {
		t.Fatalf("rerun in Actions: exit %d publish %+v, %d writes", code, again.Publish, f.gh.Writes()-writes)
	}

	opened, _ := f.json("next")
	f.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
	if done, code := f.json("continue"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	pub, code := f.json("publish")
	if code != 0 {
		t.Fatalf("publish: exit %d (%s)", code, pub.Reason)
	}
	i := slices.IndexFunc(f.gh.Checks(), func(c githubtest.CheckRun) bool { return c.HeadSHA == pub.Head })
	if want := "https://github.test/acme/fork/actions/runs/42"; i < 0 || f.gh.Checks()[i].DetailsURL != want {
		t.Fatalf("checks after publish in Actions, want details %s: %+v", want, f.gh.Checks())
	}
}

// Without a token, an App or a gh login, publishing fails before it
// pushes anything and says how to provide credentials.
func TestGitHubWithoutCredentials(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	setenv(t, "GITHUB_TOKEN", "")
	withoutGh(t)
	res := f.cli("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if res.code != 1 || !strings.Contains(res.stderr, "no GitHub credentials for github.test") || !strings.Contains(res.stderr, "GITHUB_TOKEN") ||
		!strings.Contains(res.stderr, "--github-app-id") || !strings.Contains(res.stderr, "gh auth login") {
		t.Fatalf("exit %d\n%s", res.code, res.stderr)
	}
	if out := f.bare("for-each-ref"); strings.Contains(out, "rebase-main") || len(f.gh.PRs()) != 0 {
		t.Fatalf("something was published:\n%s", out)
	}
}

// --github-app-id and --github-app-key publish as the App's installation.
func TestGitHubAppFlags(t *testing.T) {
	t.Parallel()
	f := newGitHubFork(t)
	setenv(t, "GITHUB_TOKEN", "")
	withoutGh(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	f.gh.Set(func(s *githubtest.Server) {
		s.AppID, s.AppKey, s.InstallationToken = "42", &key.PublicKey, "ghs_installationToken0123"
	})

	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--github-app-id", "42", "--github-app-key", keyFile)
	if code != 0 || a.Publish == nil || a.Publish.PR == nil || a.Publish.PR.Action != "created" || f.gh.Minted() != 1 {
		t.Fatalf("sync as the App: exit %d (%s) publish %+v, %d tokens minted", code, a.Reason, a.Publish, f.gh.Minted())
	}
	assertNoSecret(t, "ghs_installationToken0123", filepath.Join(f.dir, ".git"), f.remote)
}

// prPolicyFork has the given policy in its base, a carry that edits line
// 3 of f.txt, and an upstream commit that edits it too, published to a
// bare remote with the local forge.
func prPolicyFork(t *testing.T, policy string) *publishFork {
	r := newRepo(t)
	r.commit("base", map[string]string{"f.txt": numbered(10, nil), ".rebasebot.yaml": policy})
	r.git("branch", "upstream")
	r.commit("carry: fork line", map[string]string{"f.txt": numbered(10, map[int]string{3: "fork"})})
	r.git("checkout", "-q", "upstream")
	r.commit("upstream: upstream line", map[string]string{"f.txt": numbered(10, map[int]string{3: "upstream"})})
	r.git("checkout", "-q", "main")
	f := &publishFork{repairFork: &repairFork{repo: r}}
	f.remote = filepath.Join(t.TempDir(), "fork.git")
	f.git("init", "-q", "--bare", "-b", "main", f.remote)
	f.remote, _ = filepath.EvalSymlinks(f.remote)
	f.git("remote", "add", "origin", f.remote)
	f.git("push", "-q", "origin", "main", "upstream")
	f.url = local.URL(f.remote, 1)
	return f
}

func (f *publishFork) label(n int, add string) {
	f.t.Helper()
	lf, err := local.Open(f.remote, "")
	if err != nil {
		f.t.Fatal(err)
	}
	was := f.pr(n)
	pr := was
	pr.Labels = append(slices.Clone(pr.Labels), add)
	if _, err := lf.Update(was, pr); err != nil {
		f.t.Fatal(err)
	}
}

// pr.title names the PR; needs-resolver: [labels] marks a PR that needs a
// resolver with a label instead of draft, and a ready PR loses that
// label but keeps the ones people added.
func TestPRPolicyTitleAndResolverLabels(t *testing.T) {
	t.Parallel()
	f := prPolicyFork(t, lines("pr:",
		"  title: 'Rebase {{.Dest.Branch}} onto {{.Onto.Ref}} at {{.Onto.Short}}'",
		"  needs-resolver: [labels]",
		"  needs-resolver-labels: [needs-rebase-help]"))
	a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || a.Outcome != report.NeedsResolver {
		t.Fatalf("sync: exit %d (%s)", code, a.Reason)
	}
	pr := f.pr(1)
	if want := "Rebase main onto upstream at " + a.Inputs.Onto[:12]; pr.Title != want || pr.Draft || !slices.Equal(pr.Labels, []string{"needs-rebase-help"}) {
		t.Fatalf("PR after stage 1: title %q draft %v labels %v", pr.Title, pr.Draft, pr.Labels)
	}
	if sum := strings.Join(a.Summary, " "); !strings.Contains(sum, "marked as needing a resolver (labels: needs-rebase-help)") || strings.Contains(sum, "ready for review") {
		t.Fatalf("summary misreports label-marked PR readiness: %q", a.Summary)
	}

	f.label(1, "team/backend")
	opened, _ := f.json("next")
	f.write(filepath.Join(opened.Repair.Worktree, "f.txt"), numbered(10, map[int]string{3: "upstream and fork"}))
	if done, code := settle(f.repo, "Both sides keep their line"); code != 0 || done.Outcome != report.Ready {
		t.Fatalf("continue: exit %d (%s)", code, done.Reason)
	}
	if p, code := f.json("publish"); code != 0 || p.Publish.Action != "pushed" {
		t.Fatalf("publish: exit %d (%s) publish %+v", code, p.Reason, p.Publish)
	}
	if pr := f.pr(1); pr.Draft || !slices.Equal(pr.Labels, []string{"team/backend"}) {
		t.Fatalf("PR after publish: draft %v labels %v", pr.Draft, pr.Labels)
	}
}

// An open PR with a pause label stops sync --to, which changes nothing,
// exits 0 and offers resume and --ignore-pause; --ignore-pause updates
// the PR.
func TestPRPolicyPauseLabel(t *testing.T) {
	t.Parallel()
	f := prPolicyFork(t, lines("pr:", "  pause-labels: [hold]"))
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Publish.PR.Number != 1 {
		t.Fatalf("sync: exit %d (%s)", code, a.Reason)
	}
	f.label(1, "hold")
	f.advanceUpstream()
	before := f.remoteState()
	p, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--exit-code")
	if code != 0 || p.Outcome != report.Paused || p.Publish.Action != "paused" || f.remoteState() != before ||
		!hasAction(p.NextActions, "rebasebot resume "+f.url) || !hasAction(p.NextActions, "rebasebot sync --onto upstream --to origin/rebase-main --ignore-pause") {
		t.Fatalf("paused sync: exit %d outcome %s publish %+v actions %v", code, p.Outcome, p.Publish, p.NextActions)
	}
	if res := f.cli("sync", "--onto", "upstream", "--no-publish", "--ignore-pause"); res.code != 1 || !strings.Contains(res.stderr, "--ignore-pause") {
		t.Fatalf("--ignore-pause with --no-publish: exit %d %s", res.code, res.stderr)
	}
	u, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main", "--ignore-pause")
	if code != 0 || u.Publish.Action != "pushed" || f.bare("rev-parse", "refs/heads/rebase-main") != u.Head || !slices.Contains(f.pr(1).Labels, "hold") {
		t.Fatalf("sync --ignore-pause: exit %d publish %+v", code, u.Publish)
	}
}

// With rebuild-when-dest-moves: false, a job leaves an open PR alone when
// only the destination moved, in one command or in two, and rebuilds it for
// new upstream. A person moves it with the command that the job prints.
func TestPRPolicyRebuildWhenDestMoves(t *testing.T) {
	t.Parallel()
	f := prPolicyFork(t, lines("pr:", "  rebuild-when-dest-moves: false"))
	if a, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || a.Publish.PR.Number != 1 {
		t.Fatalf("sync: exit %d (%s)", code, a.Reason)
	}
	f.commit("carry: another file", map[string]string{"g.txt": lines("g")})
	before := f.remoteState()
	w, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main")
	if code != 0 || w.Publish.Action != "left-alone" || f.remoteState() != before ||
		!strings.Contains(strings.Join(w.Summary, " "), "pr.rebuild-when-dest-moves is false") {
		t.Fatalf("sync after dest moved: exit %d publish %+v summary %q", code, w.Publish, w.Summary)
	}
	if _, code := f.json("sync", "--onto", "upstream", "--no-publish"); code != 0 {
		t.Fatalf("sync --no-publish: exit %d", code)
	}
	w, code = f.json("publish", "--to", "origin/rebase-main")
	if code != 0 || w.Publish.Action != "left-alone" || f.remoteState() != before || len(w.NextActions) == 0 ||
		!strings.HasPrefix(w.NextActions[0].Command, "rebasebot resume "+f.pr(1).URL+" --dest ") {
		t.Fatalf("publish after dest moved: exit %d publish %+v next %+v", code, w.Publish, w.NextActions)
	}
	if _, code := f.json(strings.Fields(w.NextActions[0].Command)[1:]...); code != 0 {
		t.Fatalf("%s: exit %d", w.NextActions[0].Command, code)
	}
	if u, code := f.json("publish"); code != 0 || u.Publish.Action != "pushed" {
		t.Fatalf("publish after the resume: exit %d publish %+v", code, u.Publish)
	}
	f.advanceUpstream()
	if u, code := f.json("sync", "--onto", "upstream", "--to", "origin/rebase-main"); code != 0 || u.Publish.Action != "pushed" {
		t.Fatalf("sync after upstream moved: exit %d publish %+v", code, u.Publish)
	}
}
