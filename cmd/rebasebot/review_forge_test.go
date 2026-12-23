package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/forge/github/githubtest"
)

// faulty puts a proxy before f's GitHub. It breaks the nth request from
// now: the answer is 502, and with lost GitHub has done the work first.
// The returned func counts the requests and heals GitHub.
func faulty(t *testing.T, f *githubFork, n int32, lost bool) func() int32 {
	t.Helper()
	to, err := url.Parse(f.gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	pass := httputil.NewSingleHostReverseProxy(to)
	var seen atomic.Int32
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen.Add(1) != n {
			pass.ServeHTTP(w, r)
			return
		}
		if lost {
			pass.ServeHTTP(httptest.NewRecorder(), r)
		}
		http.Error(w, `{"message":"Bad gateway"}`, 502)
	}))
	t.Cleanup(p.Close)
	setenv(t, "REBASEBOT_GITHUB_API_URL", p.URL)
	return func() int32 {
		setenv(t, "REBASEBOT_GITHUB_API_URL", f.gh.URL)
		return seen.Load()
	}
}

// onGitHub is what a person sees: the PRs, and the last check on each head.
func onGitHub(f *githubFork) string {
	var b strings.Builder
	for _, p := range f.gh.PRs() {
		fmt.Fprintf(&b, "PR %d %s draft %v %s %q\n%s\n", p.Number, p.State, p.Draft, p.HeadRef, p.Title, p.Body)
	}
	last := map[string]githubtest.CheckRun{}
	for _, c := range f.gh.Checks() {
		last[c.HeadSHA] = c
	}
	head := f.bare("rev-parse", "refs/heads/rebase-main")
	fmt.Fprintf(&b, "check %s %s %s", head, last[head].Conclusion, last[head].Summary)
	return b.String()
}

// githubClone is a fresh clone of f whose origin reaches the bare remote.
func githubClone(f *githubFork) *repo {
	b := f.clone()
	b.git("branch", "upstream", "origin/upstream")
	b.git("remote", "set-url", "origin", ghRemote)
	b.git("config", "url."+f.remote+".insteadOf", ghRemote)
	return b
}

// GitHub fails once at any request of a publish, before or after it did
// the work. Running the command again must end where a clean run does.
func TestPublishRecoversFromAnyGitHubFailure(t *testing.T) {
	t.Parallel()
	sync := []string{"sync", "--onto", "upstream", "--to", "origin/rebase-main"}
	for _, c := range []struct {
		name string
		// setup returns the checkout the command fails in.
		setup func(f *githubFork) *repo
		args  []string
		// again returns the checkout it runs again in.
		again func(f *githubFork, d *repo) *repo
	}{
		{"first sync", githubClone, sync, func(f *githubFork, d *repo) *repo { return d }},
		{"first sync of a job without a cache", githubClone, sync, func(f *githubFork, d *repo) *repo { return githubClone(f) }},
		{"a resolution", func(f *githubFork) *repo {
			f.json(sync...)
			b := githubClone(f)
			b.json("resume", ghPR)
			opened, _ := b.json("next")
			b.write(filepath.Join(opened.Repair.Worktree, settings), settingsCorrect)
			b.json("continue")
			return b
		}, []string{"publish"}, func(f *githubFork, d *repo) *repo { return d }},
	} {
		publish := func(t *testing.T, n int32, lost bool) (string, int32) {
			f := newGitHubFork(t)
			d := c.setup(f)
			heal := faulty(t, f, n, lost)
			first, code := d.json(c.args...)
			seen := heal()
			if n == 0 {
				if code != 0 {
					t.Fatalf("exit %d: %s", code, first.Reason)
				}
				return onGitHub(f), seen
			}
			t.Logf("exit %d: %s", code, first.Reason)
			if p := first.Publish; code != 0 && p != nil && p.AutoMerge != nil && p.AutoMerge.Allowed {
				t.Errorf("the failed command allows auto-merge: %+v", p)
			}
			if r, code := c.again(f, d).json(c.args...); code != 0 {
				t.Errorf("the rerun exits %d: %s", code, r.Reason)
			}
			return onGitHub(f), seen
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			want, total := publish(t, 0, false)
			t.Logf("%d requests", total)
			for n := int32(1); n <= total; n++ {
				for _, lost := range []bool{false, true} {
					t.Run(fmt.Sprintf("request %d lost %v", n, lost), func(t *testing.T) {
						t.Parallel()
						if got, _ := publish(t, n, lost); got != want {
							t.Errorf("GitHub shows\n%s\nwant\n%s", got, want)
						}
					})
				}
			}
		})
	}
}
