package convert

import (
	"strings"
	"testing"
)

func firstRun(c *Conversion) string { return strings.Join(c.BeforeFirstRun, "\n") }

// TestBeforeFirstRun checks the steps every report starts with. A leading
// ! means the text must be absent.
func TestBeforeFirstRun(t *testing.T) {
	t.Parallel()
	const app = "Give App 137509 write access to checks or commit statuses on openshift/app."
	for _, tc := range []struct {
		args string
		want []string
	}{
		{"", []string{"needs rebasebot and Git 2.49 or later. docs/packaging.md", "Give the account the job uses write access",
			"Stop the Python job. Merge or close its open PR, then delete the branch rebase-main in bot/app."}},
		{"--github-app-key /k", []string{app}},
		{"--github-app-key /k --github-app-id 137509", []string{app}},
		{"--github-user-token /t", []string{"Give the account behind the token write access to checks or commit statuses"}},
		{"--slack-webhook /s", []string{"needs rebasebot, rebasebot-notify-slack and Git"}},
		{"--slack-webhook /s --slack-notify none", []string{"!notify-slack"}},
		{"--update-go-modules", []string{"Git 2.49 or later and Go."}},
		{"--update-go-modules --post-rebase-hook ./h.sh", []string{"Go and what the hook scripts call."}},
		{"--pre-push-rebase-branch-hook ./h.sh", []string{"Git 2.49 or later and what the hook scripts call."}},
		{"--rebase openshift/app:$B", []string{"delete the branch $B in openshift/app."}},
		// Nobody may be told to delete a branch that others need.
		{"--rebase openshift/app:main", []string{"!delete", "Stop the Python job, and merge or close its open PR."}},
		{"--rebase OpenShift/App:main", []string{"!delete", "Stop the Python job, and merge or close its open PR."}},
		{"--rebase Up/app:main", []string{"!delete", "Stop the Python job, and merge or close its open PR."}},
		{"--rebase openshift/app:Main", []string{"delete the branch Main in openshift/app."}},
		{"--rebase up/app:main", []string{"!delete", "Stop the Python job, and merge or close its open PR."}},
	} {
		c := convertShell(t, "rebasebot "+base+tc.args)
		for _, w := range tc.want {
			neg := strings.HasPrefix(w, "!")
			if strings.Contains(firstRun(c), strings.TrimPrefix(w, "!")) == neg {
				t.Errorf("%q: the steps have %q = %v:\n%s", tc.args, strings.TrimPrefix(w, "!"), neg, firstRun(c))
			}
		}
		if i, j := strings.Index(c.Text(), "Before the first run\n  1. "), strings.Index(c.Text(), "\nPolicy, "); i < 0 || i > j {
			t.Errorf("%q: the steps do not come first:\n%s", tc.args, c.Text())
		}
	}
	if group, it := where(t, convertShell(t, "rebasebot "+base+"--rebase openshift/app:main"), "--rebase"); group != "not" {
		t.Errorf("a rebase branch that is the destination's is in %s: %+v", group, it)
	}
	c := convertShell(t, "args=("+base+")\nif [[ $OWN == yes ]]; then args+=(--rebase openshift/app:main); fi\nrebasebot \"${args[@]}\"\n")
	if steps := firstRun(c); strings.Contains(steps, "delete") || !strings.Contains(steps, "Stop the Python job, and merge or close its open PR.") {
		t.Errorf("a condition on the destination's branch: the steps are\n%s", steps)
	}
	// Nor may sync be told to write to it.
	setup := strings.Join(c.Setup, "\n")
	if !strings.Contains(c.Sync, `--to "$to"`) || !strings.Contains(setup, "# Set $to to the <remote>/<branch> for sync's result. The old job passes --rebase openshift/app:main only when: [[ $OWN == yes ]]") {
		t.Errorf("a condition on the destination's branch: the commands are\n%s\n%s", setup, c.Sync)
	}
	c = convertShell(t, "rebasebot "+base+"--rebase openshift/app:main")
	if setup := strings.Join(c.Setup, "\n"); !strings.Contains(c.Sync, `--to "$to"`) || !strings.Contains(setup, "# Set $to to origin/<branch>") {
		t.Errorf("a rebase branch that is the destination's: the commands are\n%s\n%s", setup, c.Sync)
	}
}

func TestJobLogLink(t *testing.T) {
	t.Parallel()
	const setting = "job log link in the PR"
	if g, _ := where(t, convertShell(t, "rebasebot "+base), setting); g != "different" {
		t.Errorf("the lost log link is in %q", g)
	}
	c := convertFile(t, "x.yml", "jobs:\n  a:\n    steps:\n    - run: rebasebot "+base+"\n", nil)
	// Python found the log only in Prow's variables.
	if g, _ := where(t, c, setting); g != "" {
		t.Errorf("a GitHub Actions workflow lost no link, and it is in %q", g)
	}
	// Such a job usually installs rebasebot in a step and has no image.
	if steps := firstRun(c); !strings.Contains(steps, "from a step that installs it or in an image. The Python one refuses") {
		t.Errorf("a GitHub Actions workflow is told:\n%s", steps)
	}
}

// TestJobEnvironment checks what becomes of the variables a job exports,
// which Python passed to its hooks and go commands.
func TestJobEnvironment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, before, args string
		// policy is text of the policy, exact and not the settings in
		// those groups, and absent what no output may hold.
		policy, exact, not, absent []string
	}{
		{name: "settings for go", before: "export GOPRIVATE='git.example.com/*,example.org' GOPROXY='https://proxy.example.com,direct'\n", args: "--update-go-modules",
			policy: []string{"    export GOPRIVATE='git.example.com/*,example.org'\n", "    export GOPROXY=https://proxy.example.com,direct\n    set -e\n"}, exact: []string{"$GOPRIVATE", "$GOPROXY"}},
		{name: "in one assignment", before: "GONOSUMDB=example.com ", args: "--update-go-modules", policy: []string{"export GONOSUMDB=example.com"}, exact: []string{"$GONOSUMDB"}},
		{name: "a credential in a URL", before: "export GOPROXY=https://me:planted@proxy.example.com\nexport HTTPS_PROXY=http://proxy.example.com/planted/\n", args: "--update-go-modules",
			not: []string{"$GOPROXY", "$HTTPS_PROXY"}, absent: []string{"planted"}},
		{name: "a computed value", before: "export GOPROXY=$(cat /proxy)\n", args: "--update-go-modules", not: []string{"$GOPROXY"}},
		{name: "not exported", before: "GOPROXY=off\n", args: "--update-go-modules", absent: []string{"GOPROXY"}},
		{name: "not exported, and local to a function", before: "GOPROXY=off\nf() { local GOPROXY=direct; }\nf\n", args: "--update-go-modules", absent: []string{"GOPROXY"}},
		{name: "exported by a function that may make it local", before: "f() { if $X; then local GOPROXY; fi; export GOPROXY=off; }\nf\n", args: "--update-go-modules", not: []string{"$GOPROXY"}},
		{name: "passed on by the Go CLI", before: "export GOFLAGS=-mod=mod HOME=/h\n", args: "--update-go-modules", absent: []string{"GOFLAGS", "/h"}},
		{name: "nothing runs", before: "export GOPROXY=off NPM_TOKEN=planted\n", absent: []string{"GOPROXY", "NPM_TOKEN", "planted"}},
		{name: "for hook scripts", before: "export V=main FORCE=no NPM_TOKEN=planted\nexport GOPROXY=off\n[[ $FORCE == yes ]] && echo forced\n", args: "--post-rebase-hook ./h.sh --title-prefix $V",
			not: []string{"$GOPROXY and $NPM_TOKEN"}, absent: []string{"planted", "$V", "$FORCE"}},
	} {
		c := convertShell(t, tc.before+"rebasebot "+base+tc.args)
		for _, w := range tc.policy {
			if !strings.Contains(c.Policy, w) {
				t.Errorf("%s: the policy has no %q:\n%s", tc.name, w, c.Policy)
			}
		}
		for _, w := range tc.exact {
			if g, _ := where(t, c, w); g != "exact" {
				t.Errorf("%s: %s is in %q, want exact", tc.name, w, g)
			}
		}
		for _, w := range tc.not {
			if g, _ := where(t, c, w); g != "not" {
				t.Errorf("%s: %s is in %q, want not", tc.name, w, g)
			}
		}
		for _, w := range tc.absent {
			if strings.Contains(c.Text(), w) {
				t.Errorf("%s: the report holds %q:\n%s", tc.name, w, c.Text())
			}
		}
	}
	// ci-operator's env entries reach the hooks too.
	c := convertFile(t, "x.yaml", "tests:\n- as: a\n  steps:\n    env: {GOPROXY: 'off'}\n    test:\n    - commands: rebasebot "+base+" --update-go-modules\n", nil)
	if !strings.Contains(c.Policy, "export GOPROXY=off") {
		t.Errorf("a step's env is lost:\n%s", c.Policy)
	}
}
