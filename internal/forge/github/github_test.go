package github

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
)

const secret = "ghp_secret_token"

// fake starts the GitHub fake for github.test and points this process's
// forge at it with a token.
func fake(t *testing.T) *githubtest.Server {
	t.Helper()
	s := githubtest.New("github.test", secret)
	t.Cleanup(s.Close)
	clearCredentials(t)
	t.Setenv("GH_HOST", "github.test")
	t.Setenv("REBASEBOT_GITHUB_API_URL", s.URL)
	t.Setenv("GITHUB_TOKEN", secret)
	heads := map[string]string{"acme/fork:rebase-main": "aaa111", "bot/fork:rebase-main": "bbb222", "acme/fork-rebase:rebase-main": "ccc333"}
	s.HeadSHA = func(repo, branch string) string { return heads[repo+":"+branch] }
	return s
}

func clearCredentials(t *testing.T) {
	t.Helper()
	for _, v := range []string{"GITHUB_TOKEN", "GH_TOKEN", "REBASEBOT_GITHUB_APP_ID", "REBASEBOT_GITHUB_APP_KEY", "GITHUB_API_URL", "GITHUB_SERVER_URL", "GIT_CONFIG_COUNT"} {
		t.Setenv(v, "")
	}
	tokens.Lock()
	tokens.plain, tokens.app, tokens.inst = map[string]string{}, map[string]appToken{}, map[string]int64{}
	tokens.Unlock()
}

func open(t *testing.T, full string) *Forge {
	t.Helper()
	r, err := Repo{Host: "github.test"}.WithFullName(full)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Open(r, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestParseRemoteAndPR(t *testing.T) {
	t.Setenv("GH_HOST", "ghe.example.com")
	t.Setenv("GITHUB_SERVER_URL", "")
	want := Repo{Host: "github.com", Owner: "openshift", Name: "cloud-provider-aws"}
	for _, u := range []string{
		"https://github.com/openshift/cloud-provider-aws",
		"https://github.com/openshift/cloud-provider-aws.git",
		"https://github.com/openshift/cloud-provider-aws/",
		"https://x-access-token@github.com/openshift/cloud-provider-aws.git",
		"git@github.com:openshift/cloud-provider-aws.git",
		"git@github.com:openshift/cloud-provider-aws",
		"ssh://git@github.com/openshift/cloud-provider-aws.git",
		"ssh://git@github.com:22/openshift/cloud-provider-aws",
	} {
		if got, ok := ParseRemote(u); !ok || got != want {
			t.Errorf("%s: %+v %v", u, got, ok)
		}
	}
	if got, ok := ParseRemote("https://ghe.example.com/team/fork.git"); !ok || got.Host != "ghe.example.com" || got.FullName() != "team/fork" {
		t.Errorf("GitHub Enterprise: %+v %v", got, ok)
	}
	if got, ok := ParseRemote("git@acme.ghe.com:team/fork.git"); !ok || got.Host != "acme.ghe.com" {
		t.Errorf("ghe.com: %+v %v", got, ok)
	}
	for _, u := range []string{"https://gitlab.com/a/b.git", "/srv/fork.git", "file:///srv/fork.git", "https://github.com/a", "https://github.com/a/b/c", "http://github.com/a/b", "git@github.com:a"} {
		if got, ok := ParseRemote(u); ok {
			t.Errorf("%s parsed as %+v", u, got)
		}
	}
	if r, n, ok := ParsePR("https://github.com/openshift/cloud-provider-aws/pull/123"); !ok || n != 123 || r != want {
		t.Errorf("PR URL: %+v %d %v", r, n, ok)
	}
	for _, u := range []string{"https://github.com/a/b/issues/1", "https://github.com/a/b/pull/x", "https://github.com/a/b/pull/0", "https://gitlab.com/a/b/pull/1", "local:///srv/fork.git/pull/1", "https://github.com/a/b/pull/1?x=1"} {
		if _, _, ok := ParsePR(u); ok {
			t.Errorf("%s parsed as a PR URL", u)
		}
	}
}

func TestAPIURLs(t *testing.T) {
	clearCredentials(t)
	t.Setenv("REBASEBOT_GITHUB_API_URL", "")
	for _, c := range []struct{ host, rest, gql string }{
		{"github.com", "https://api.github.com", "https://api.github.com/graphql"},
		{"ghe.example.com", "https://ghe.example.com/api/v3", "https://ghe.example.com/api/graphql"},
		{"acme.ghe.com", "https://api.acme.ghe.com", "https://api.acme.ghe.com/graphql"},
	} {
		if r, g := apiURLs(c.host); r != c.rest || g != c.gql {
			t.Errorf("%s: %s %s", c.host, r, g)
		}
	}
	// Actions names its own server's API; it applies only to that host.
	t.Setenv("GITHUB_SERVER_URL", "https://ghe.example.com")
	t.Setenv("GITHUB_API_URL", "https://ghe.example.com/api/v3")
	if r, _ := apiURLs("github.com"); r != "https://api.github.com" {
		t.Errorf("GITHUB_API_URL leaked to another host: %s", r)
	}
	if r, g := apiURLs("ghe.example.com"); r != "https://ghe.example.com/api/v3" || g != "https://ghe.example.com/api/graphql" {
		t.Errorf("Actions API URL: %s %s", r, g)
	}
}

// The forge-neutral rules in forge.Apply hold against GitHub: one PR
// per head branch, labels the tool added come off while a person's
// stay, the draft flag follows readiness, and a closed PR stays closed.
func TestApplyReconcilesAPullRequest(t *testing.T) {
	s := fake(t)
	f := open(t, "acme/fork")
	text := func(url string) string { return "rebasebot text for " + url }
	d := forge.Desired{HeadRepo: "acme/fork", HeadBranch: "rebase-main", BaseBranch: "main", Title: "Sync upstream", Text: text,
		Draft: true, Labels: []string{"rebase/agent"}, Record: forge.Record{SyncID: "s1", InputsHash: "s1", PublishedHead: "aaa111"}}
	l, err := forge.Find(f, "acme/fork", "rebase-main", "main")
	if err != nil || l.Open != nil {
		t.Fatal(l, err)
	}
	ch, err := forge.Apply(f, l, d, false)
	if err != nil || ch.Action != "created" || ch.PR.Number != 1 || !ch.PR.Draft || ch.PR.HeadSHA != "aaa111" ||
		!strings.Contains(ch.PR.Body, "rebasebot text for https://github.test/acme/fork/pull/1") || !slices.Equal(ch.PR.Labels, []string{"rebase/agent"}) {
		t.Fatalf("create: %+v %v", ch.PR, err)
	}
	s.Edit(1, func(p *githubtest.PR) { p.Labels = append(p.Labels, "do-not-merge/hold") })

	writes := s.Writes()
	l, _ = forge.Find(f, "acme/fork", "rebase-main", "main")
	if ch, err = forge.Apply(f, l, d, false); err != nil || ch.Action != "unchanged" || s.Writes() != writes {
		t.Fatalf("repeat: %+v %v, %d writes", ch, err, s.Writes()-writes)
	}

	d.Draft, d.Labels = false, nil
	l, _ = forge.Find(f, "acme/fork", "rebase-main", "main")
	ch, err = forge.Apply(f, l, d, false)
	pr := s.PRs()[0]
	if err != nil || ch.Action != "updated" || pr.Draft || !slices.Equal(pr.Labels, []string{"do-not-merge/hold"}) {
		t.Fatalf("ready: %+v %v; fake %+v", ch, err, pr)
	}
	if !slices.ContainsFunc(s.Requests(), func(r githubtest.Request) bool {
		return r.Path == "/graphql" && strings.Contains(r.Body, "markPullRequestReadyForReview")
	}) {
		t.Fatal("ready for review went through no GraphQL mutation")
	}

	s.Edit(1, func(p *githubtest.PR) { p.State = "closed"; p.Merged = true })
	got, err := f.Get("https://github.test/acme/fork/pull/1")
	if err != nil || got.State != forge.Merged {
		t.Fatalf("merged: %+v %v", got, err)
	}
	if _, err := f.Update(*got, *got); err == nil || !strings.Contains(err.Error(), "never reopens") {
		t.Fatalf("update of a merged PR: %v", err)
	}
}

// Update sends only what it was asked to change, so what people do to the PR
// while it runs stays. Someone may also have taken off a label before it does.
func TestUpdateLeavesWhatPeopleChanged(t *testing.T) {
	s := fake(t)
	f := open(t, "acme/fork")
	was, err := f.Create(forge.PR{HeadRepo: "acme/fork", HeadBranch: "rebase-main", BaseBranch: "main", Title: "Sync", Body: "old", Labels: []string{"rebase/manual", "needs care", "kind"}})
	if err != nil {
		t.Fatal(err)
	}
	s.Set(func(s *githubtest.Server) {
		s.Meanwhile = func(r githubtest.Request, prs []*githubtest.PR) {
			if r.Method == "DELETE" && len(prs[0].Labels) == 3 {
				prs[0].Labels, prs[0].Title, prs[0].Draft = []string{"needs care", "do-not-merge/hold"}, "Sync, by hand", true
			}
		}
	})
	want := *was
	want.Body, want.Labels = "new", []string{"kind", "rebase/agent"}
	got, err := f.Update(*was, want)
	if err != nil || got.Title != "Sync, by hand" || got.Body != "new" || !got.Draft || !slices.Equal(got.Labels, []string{"do-not-merge/hold", "rebase/agent"}) {
		t.Fatalf("%+v %v", got, err)
	}
	var sent []string
	for _, r := range s.Requests() {
		if r.Method != "GET" {
			sent = append(sent, r.Method+" "+r.Path+" "+r.Body)
		}
	}
	if sent = sent[len(sent)-4:]; !strings.HasPrefix(sent[0], "DELETE ") || !strings.HasPrefix(sent[1], "DELETE ") || !strings.HasPrefix(sent[2], "PATCH ") || strings.Contains(sent[2], "title") || !strings.HasPrefix(sent[3], "POST ") {
		t.Errorf("it sent %q", sent)
	}
}

// A fork's PR lives in the base repository and is found by the fork's
// owner and branch across pages, oldest first.
func TestForkPRsAcrossPages(t *testing.T) {
	s := fake(t)
	s.PerPage = 1
	f := open(t, "acme/fork")
	for range 3 {
		made, err := f.Create(forge.PR{HeadRepo: "bot/fork", HeadBranch: "rebase-main", BaseBranch: "main", Title: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if made.HeadRepo != "bot/fork" || made.HeadSHA != "bbb222" {
			t.Fatalf("%+v", made)
		}
		s.Edit(made.Number, func(p *githubtest.PR) { p.State = "closed" })
	}
	if _, err := f.Create(forge.PR{HeadRepo: "acme/fork", HeadBranch: "rebase-main", BaseBranch: "main", Title: "same repo"}); err != nil {
		t.Fatal(err)
	}
	prs, err := f.PRs("bot/fork", "rebase-main")
	if err != nil || len(prs) != 3 || prs[0].Number != 1 || prs[2].Number != 3 || prs[0].State != forge.Closed {
		t.Fatalf("%+v %v", prs, err)
	}
	if !slices.ContainsFunc(s.Requests(), func(r githubtest.Request) bool { return strings.Contains(r.Path, "page=3") }) {
		t.Fatal("did not follow the Link header")
	}
	if !slices.ContainsFunc(s.Requests(), func(r githubtest.Request) bool {
		return r.Method == "POST" && strings.Contains(r.Body, `"head":"bot:rebase-main"`)
	}) {
		t.Fatal("a fork's head is not owner:branch")
	}
}

// Two repositories of one owner share the owner:branch name, which GitHub
// reads as the base repository's. The PR still opens from the right one,
// and later runs find it, across pages and beside the base's own PR.
func TestHeadRepositoryWithTheBaseOwner(t *testing.T) {
	s := fake(t)
	s.PerPage = 1
	f := open(t, "acme/fork")
	d := forge.Desired{HeadRepo: "acme/fork-rebase", HeadBranch: "rebase-main", BaseBranch: "main", Title: "Sync upstream",
		Text: func(url string) string { return "text for " + url }, Draft: true, Labels: []string{"rebase/agent"},
		Record: forge.Record{SyncID: "s1", InputsHash: "s1", PublishedHead: "ccc333"}}
	apply := func() forge.Change {
		t.Helper()
		l, err := forge.Find(f, d.HeadRepo, d.HeadBranch, d.BaseBranch)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := forge.Apply(f, l, d, false)
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	if _, err := f.Create(forge.PR{HeadRepo: "acme/fork", HeadBranch: "rebase-main", BaseBranch: "main", Title: "the base's own"}); err != nil {
		t.Fatal(err)
	}
	if ch := apply(); ch.Action != "created" || ch.PR.HeadRepo != "acme/fork-rebase" || ch.PR.HeadSHA != "ccc333" {
		t.Fatalf("create: %s %+v", ch.Action, ch.PR)
	}
	writes := s.Writes()
	if ch := apply(); ch.Action != "unchanged" || ch.PR.Number != 2 || s.Writes() != writes {
		t.Fatalf("repeat: %s %+v, %d writes", ch.Action, ch.PR, s.Writes()-writes)
	}
	s.Edit(2, func(p *githubtest.PR) { p.State, p.Merged = "closed", true })
	if ch := apply(); ch.Action != "created" || ch.PR.Number != 3 || ch.Replaces == nil || ch.Replaces.Number != 2 || ch.Replaces.State != forge.Merged {
		t.Fatalf("after the merge: %s %+v replaces %+v", ch.Action, ch.PR, ch.Replaces)
	}
	rest, err := f.Get("https://github.test/acme/fork/pull/3")
	if err != nil {
		t.Fatal(err)
	}
	prs, err := f.PRs("acme/fork-rebase", "rebase-main")
	if err != nil || len(prs) != 2 || prs[0].Number != 2 || !reflect.DeepEqual(prs[1], *rest) {
		t.Fatalf("PRs %+v %v, want 2 and 3, as Get gives it: %+v", prs, err, rest)
	}
	if own, err := f.PRs("acme/fork", "rebase-main"); err != nil || len(own) != 1 || own[0].Number != 1 {
		t.Fatalf("the base's own PRs %+v %v", own, err)
	}
}

func TestCheckRunPostedOnceWithAnnotations(t *testing.T) {
	s := fake(t)
	f := open(t, "acme/fork")
	c := forge.CheckRun{Name: forge.CheckName, HeadSHA: "aaa111", Conclusion: forge.Fail, Summary: "needs-resolver: one carry"}
	for i := range 60 {
		c.Annotations = append(c.Annotations, forge.Annotation{Path: "f.go", Line: i, Level: []string{"failure", "warning", "notice"}[i%3], Message: "lost"})
	}
	for range 2 {
		if _, err := forge.Post(f, c, false); err != nil {
			t.Fatal(err)
		}
	}
	runs := s.Checks()
	if len(runs) != 1 || runs[0].Conclusion != "failure" || len(runs[0].Annotations) != forge.MaxAnnotations ||
		!strings.Contains(runs[0].Summary, "10 more annotations are not shown") || runs[0].Annotations[0]["start_line"] != float64(1) {
		t.Fatalf("%+v", runs)
	}
	c.Conclusion = forge.Pass
	if wrote, err := forge.Post(f, c, false); !wrote || err != nil || len(s.Checks()) != 2 || s.Checks()[1].Conclusion != "success" {
		t.Fatalf("changed check: %v %v %+v", wrote, err, s.Checks())
	}
}

// Without Checks write, the check becomes a commit status, posted once.
// Its description is the summary's first paragraph, which fits GitHub's
// 140 characters.
func TestCommitStatusWithoutChecksWrite(t *testing.T) {
	s := fake(t)
	s.ChecksForbidden = true
	f := open(t, "acme/fork")
	c := forge.CheckRun{Name: forge.CheckName, HeadSHA: "aaa111", Conclusion: forge.Fail, Summary: strings.Repeat("needs-resolver ", 5) + "\n\nFindings:\n\n- one",
		Annotations: []forge.Annotation{{Path: "f.go", Line: 3, Level: "failure", Message: "x"}}}
	for range 2 {
		if _, err := forge.Post(f, c, false); err != nil {
			t.Fatal(err)
		}
	}
	// A fresh process learns the mode again from the 403.
	g := open(t, "acme/fork")
	if wrote, err := forge.Post(g, c, false); wrote || err != nil {
		t.Fatalf("fresh forge reposted: %v %v", wrote, err)
	}
	st := s.Statuses()
	if len(st) != 1 || st[0].State != "failure" || st[0].Context != forge.CheckName || st[0].Description != strings.Repeat("needs-resolver ", 5) ||
		!strings.HasPrefix(st[0].TargetURL, "https://github.test/acme/fork/commit/aaa111#rebasebot-") || len(s.Checks()) != 0 {
		t.Fatalf("%+v", st)
	}
	c.Summary = strings.Repeat("needs-resolver ", 20)
	if _, err := forge.Post(g, c, false); err != nil {
		t.Fatal(err)
	}
	if st := s.Statuses(); len(st) != 2 || len([]rune(st[1].Description)) > 140 {
		t.Fatalf("%+v", st)
	}
}

// CI can post more commit statuses than fit on a page. The rebasebot one is
// found behind them, so it is not posted again.
func TestCommitStatusBehindOthers(t *testing.T) {
	s := fake(t)
	s.ChecksForbidden, s.PerPage = true, 2
	for _, job := range []string{"unit", "e2e", "lint"} {
		s.AddStatus(githubtest.Status{Repo: "acme/fork", SHA: "aaa111", Context: job, State: "success"})
	}
	c := forge.CheckRun{Name: forge.CheckName, HeadSHA: "aaa111", Conclusion: forge.Pass, Summary: "ready", Annotations: []forge.Annotation{}}
	for i, want := range []bool{true, false} {
		if wrote, err := forge.Post(open(t, "acme/fork"), c, false); wrote != want || err != nil {
			t.Fatalf("run %d: wrote %v, want %v: %v", i+1, wrote, want, err)
		}
	}
}

func TestAllowsMergeCommits(t *testing.T) {
	s := fake(t)
	f := open(t, "acme/fork")
	if ok, err := f.AllowsMergeCommits(); !ok || err != nil {
		t.Fatal("unknown setting counts as allowed", err)
	}
	no := false
	s.AllowMergeCommit = &no
	if ok, err := f.AllowsMergeCommits(); ok || err != nil {
		t.Fatal(ok, err)
	}
}

// A GitHub App signs a JWT, finds the repository's installation and
// mints one installation token, which the process reuses.
func TestAppCredentials(t *testing.T) {
	s := fake(t)
	t.Setenv("GITHUB_TOKEN", "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s.AppID, s.AppKey, s.InstallationToken = "4242", &key.PublicKey, "ghs_installation"
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	path := filepath.Join(t.TempDir(), "app.pem")
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)

	base := Repo{Host: "github.test", Owner: "acme", Name: "fork"}
	f, err := Open(base, Credentials{AppID: "4242", AppKey: path})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := f.PRs("acme/fork", "rebase-main"); err != nil {
			t.Fatal(err)
		}
	}
	if s.Minted() != 1 {
		t.Fatalf("minted %d tokens", s.Minted())
	}
	reqs := s.Requests()
	if last := reqs[len(reqs)-1]; last.Auth != "Bearer ghs_installation" {
		t.Fatalf("API call authenticated with %q", last.Auth)
	}

	clearCredentials(t)
	t.Setenv("REBASEBOT_GITHUB_API_URL", s.URL)
	t.Setenv("REBASEBOT_GITHUB_APP_ID", "4242")
	t.Setenv("REBASEBOT_GITHUB_APP_KEY", pemText)
	if tok, err := Token(base, Credentials{}); err != nil || tok != "ghs_installation" {
		t.Fatalf("inline PEM from the environment: %q %v", tok, err)
	}

	clearCredentials(t)
	t.Setenv("REBASEBOT_GITHUB_API_URL", s.URL)
	if _, err := Token(base, Credentials{AppID: "4242"}); err == nil || !strings.Contains(err.Error(), "needs both its ID and its key") {
		t.Fatalf("half an App: %v", err)
	}
	if _, err := Token(base, Credentials{AppID: "4242", AppKey: "-----BEGIN RSA PRIVATE KEY-----\nnope\n-----END RSA PRIVATE KEY-----\n"}); err == nil || strings.Contains(err.Error(), "nope") {
		t.Fatalf("bad key: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	otherPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other)}))
	if _, err := Token(base, Credentials{AppID: "4242", AppKey: otherPEM}); err == nil || !strings.Contains(err.Error(), "cannot act on acme/fork") {
		t.Fatalf("wrong key: %v", err)
	}
}

// A gh login on PATH supplies the token when the job sets none.
func TestGhLoginFallback(t *testing.T) {
	clearCredentials(t)
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\n[ \"$1 $2 $3 $4\" = \"auth token --hostname github.test\" ] && echo gho_from_gh\n"), 0o755)
	t.Setenv("PATH", bin)
	if tok, err := Token(Repo{Host: "github.test"}, Credentials{}); err != nil || tok != "gho_from_gh" {
		t.Fatalf("%q %v", tok, err)
	}
}

func TestGitEnvScopesTheTokenToOneProcess(t *testing.T) {
	clearCredentials(t)
	t.Setenv("GITHUB_TOKEN", secret)
	repo := Repo{Host: "github.com", Owner: "a", Name: "b"}
	env, err := GitEnv("https://github.com/a/b.git", repo, Credentials{})
	header := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+secret))
	want := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_1=" + header,
		"GIT_TERMINAL_PROMPT=0",
	}
	if err != nil || !slices.Equal(env, want) {
		t.Fatalf("%q %v", env, err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "2")
	if env, _ := GitEnv("https://user@github.com/a/b", repo, Credentials{}); env[0] != "GIT_CONFIG_COUNT=4" || env[1] != "GIT_CONFIG_KEY_2=http.https://github.com/.extraheader" || env[2] != "GIT_CONFIG_VALUE_2=" || env[3] != "GIT_CONFIG_KEY_3=http.https://github.com/.extraheader" {
		t.Fatalf("%q", env)
	}
	for _, u := range []string{"git@github.com:a/b.git", "ssh://git@github.com/a/b", "/srv/b.git", "https://mirror.example.com/a/b.git", "https://github.com:8443/a/b.git"} {
		if env, err := GitEnv(u, repo, Credentials{}); env != nil || err != nil {
			t.Errorf("%s: %q %v", u, env, err)
		}
	}
}

// Errors name the request and GitHub's message, never the token.
func TestErrorsNeverHoldTheToken(t *testing.T) {
	fake(t)
	f := open(t, "acme/fork")
	_, err := f.Get("https://github.test/acme/fork/pull/9")
	if err == nil || !strings.Contains(err.Error(), "GitHub GET /repos/acme/fork/pulls/9: 404 Not Found") || strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
	if _, err := f.Get("https://github.test/other/repo/pull/1"); err == nil || !strings.Contains(err.Error(), "belongs to other/repo") {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "wrong")
	if _, err := f.PRs("acme/fork", "x"); err == nil || !strings.Contains(err.Error(), "401 Bad credentials") || strings.Contains(err.Error(), "wrong") {
		t.Fatal(err)
	}
}

// An empty reply to a list must not read as an empty list: without the open
// PR, publish would open a second one.
func TestEmptyListReplyIsAnError(t *testing.T) {
	for _, body := range []string{"", " \n"} {
		fake(t)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
		t.Cleanup(s.Close)
		t.Setenv("REBASEBOT_GITHUB_API_URL", s.URL)
		f := open(t, "acme/fork")
		if prs, err := f.PRs("acme/fork", "rebase-main"); err == nil || !strings.Contains(err.Error(), "GitHub GET /repos/acme/fork/pulls: unexpected response") {
			t.Errorf("PRs with the body %q: %v, %v", body, prs, err)
		}
		if checks, err := f.Checks("aaa111"); err == nil || !strings.Contains(err.Error(), "unexpected response") {
			t.Errorf("Checks with the body %q: %v, %v", body, checks, err)
		}
	}
}

func TestLongCheckSummaryEndsAtALine(t *testing.T) {
	line := "- 0123456789ab `<b>@someone</b>`\n"
	got := cutLines(strings.Repeat(line, 10), 5*len(line)-4)
	if want := strings.Repeat(line, 4) + "…"; got != want {
		t.Errorf("cut summary\n%s\nwant\n%s", got, want)
	}
	if got := cutLines(line, len(line)); got != line {
		t.Errorf("a summary that fits became %q", got)
	}
}
