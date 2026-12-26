package engine

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/git"
)

// An insteadOf rule can send Git from one GitHub host to another. The
// repository and the token are then those of the host that Git contacts.
func TestRemoteRewrittenToAnotherGitHubHost(t *testing.T) {
	bin := t.TempDir()
	// A gh that is logged in to every host.
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho token-of-$4\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "REBASEBOT_GITHUB_APP_ID", "REBASEBOT_GITHUB_APP_KEY", "GH_HOST", "GITHUB_SERVER_URL"} {
		t.Setenv(k, "")
	}
	g := git.Repo{Dir: t.TempDir()}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/fork.git"},
		{"config", "url.https://corp.ghe.com/.insteadOf", "https://github.com/"}} {
		if _, err := g.Out(args...); err != nil {
			t.Fatal(err)
		}
	}
	ep, err := githubRemote(g, github.Repo{Host: "corp.ghe.com", Owner: "acme", Name: "fork"}, github.Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if ep.remote != "origin" || ep.gh.Host != "corp.ghe.com" {
		t.Errorf("remote %s on %s, want origin on corp.ghe.com", ep.remote, ep.gh.Host)
	}
	want := "https://corp.ghe.com/.extraheader"
	auth := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:token-of-corp.ghe.com"))
	if env := strings.Join(ep.env, "\n"); !strings.Contains(env, want) || !strings.Contains(env, auth) {
		t.Errorf("Git's environment lacks %s with the token of corp.ghe.com:\n%s", want, env)
	}
	// No remote reaches the repository of that name on github.com.
	if ep, err = githubRemote(g, github.Repo{Host: "github.com", Owner: "acme", Name: "fork"}, github.Credentials{}); err != nil || ep.remote == "origin" {
		t.Errorf("github.com/acme/fork resolved to %+v, %v", ep, err)
	}
}
