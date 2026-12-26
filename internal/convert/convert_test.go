package convert

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

const base = "--source https://github.com/up/app:main --dest openshift/app:main --rebase bot/app:rebase-main "

// convertShell converts the one command in src.
func convertShell(t *testing.T, src string) *Conversion {
	t.Helper()
	return convertFile(t, "job.sh", src, nil)
}

// convertFile converts the one command in a file.
func convertFile(t *testing.T, name, src string, sibling func(string) ([]byte, error)) *Conversion {
	t.Helper()
	cmds, err := Read(name, []byte(src), sibling)
	if err != nil {
		t.Fatalf("%s\n%v", src, err)
	}
	if len(cmds) != 1 {
		t.Fatalf("%s\n%d commands, want 1", src, len(cmds))
	}
	c, err := Convert(cmds[0])
	if err != nil {
		t.Fatalf("%s\n%v", src, err)
	}
	checkPolicy(t, c)
	return c
}

func checkPolicy(t *testing.T, c *Conversion) policy.Policy {
	t.Helper()
	p, err := policy.Parse([]byte(c.Policy))
	if err != nil {
		t.Fatalf("policy does not parse: %v\n%s", err, c.Policy)
	}
	for _, cmd := range p.Commands() {
		if _, err := policy.References(cmd); err != nil {
			t.Errorf("the Go CLI refuses the command: %v\n%s", err, cmd)
		}
	}
	return p
}

// where returns the group a setting is in, and its item.
func where(t *testing.T, c *Conversion, setting string) (string, Item) {
	t.Helper()
	group, found := "", Item{}
	for name, items := range map[string][]Item{"exact": c.Exact, "different": c.Different, "not": c.NotConverted} {
		for _, it := range items {
			if it.Setting != setting {
				continue
			}
			if group != "" {
				t.Fatalf("%s is in %s and %s", setting, group, name)
			}
			group, found = name, it
		}
	}
	return group, found
}

func TestFlags(t *testing.T) {
	t.Parallel()
	const app = "--github-app-id 1 --github-app-key /k "
	for _, tc := range []struct {
		args, setting, group string
		// Each is text the policy, the setup and sync commands, or the
		// item must have. A leading ! means it must not.
		policy, job, item []string
	}{
		{args: "", setting: "--source", group: "exact", policy: []string{"upstream: https://github.com/up/app\nonto: main\n"},
			job: []string{"git remote add upstream https://github.com/up/app", "git fetch --tags upstream", "!--onto"}},
		{args: "", setting: "--dest", group: "exact", job: []string{"git clone --no-tags --branch main https://github.com/openshift/app app\ncd app\n", "--base main"}},
		{args: "", setting: "--rebase", group: "exact", job: []string{"git remote add rebase https://github.com/bot/app", "--to rebase/rebase-main"}},
		{args: "--rebase openshift/app:sync", setting: "--rebase", group: "exact", job: []string{"--to origin/sync", "!remote add rebase"}, item: []string{"the last of several"}},
		{args: "--rebase openshift/app-rebase:sync", setting: "--rebase", group: "exact", job: []string{"git remote add rebase https://github.com/openshift/app-rebase", "--to rebase/sync"}},
		{args: "--rebase OpenShift/app:sync", setting: "--rebase", group: "exact", job: []string{"--to origin/sync", "!remote add rebase"}},
		{args: "--source OpenShift/app:v1", setting: "--source", group: "exact", job: []string{"git fetch --tags origin", "!remote add upstream"}},
		{args: "--git-username 'a bot'", setting: "--git-username", group: "exact", job: []string{"git config user.name 'a bot'"}},
		{args: "--git-email a@b.c", setting: "--git-email", group: "exact", job: []string{"git config user.email a@b.c"}},
		{args: "--working-dir /tmp/w", setting: "--working-dir", group: "exact", job: []string{"https://github.com/openshift/app /tmp/w\ncd /tmp/w\n"}},
		{args: "--github-user-token /t", setting: "--github-user-token", group: "exact", job: []string{`export GITHUB_TOKEN="$(cat /t)"`, "!--github-app"}},
		{args: app, setting: "--github-app-id", group: "exact", job: []string{"--github-app-id 1 "}},
		{args: app, setting: "--github-app-key", group: "exact", job: []string{"--github-app-key /k"}},
		{args: "--github-app-key /k", setting: "--github-app-id 137509", group: "exact", job: []string{"--github-app-id 137509"}},
		{args: app + "--github-cloner-id 1 --github-cloner-key /k", setting: "--github-cloner-id", group: "exact"},
		{args: app + "--github-cloner-id 1 --github-cloner-key /k", setting: "--github-cloner-key", group: "exact"},
		{args: app + "--github-cloner-id 2 --github-cloner-key /c", setting: "--github-cloner-id", group: "not", item: []string{"second App, 2", "Install App 1 on bot/app"}},
		{args: app + "--github-cloner-id 2 --github-cloner-key /c", setting: "--github-cloner-key", group: "not", item: []string{"see --github-cloner-id"}},
		{args: "--github-app-key /k --github-cloner-key /c", setting: "--github-cloner-key", group: "not", item: []string{"second App, 137497", "Install App 137509"}},
		{args: "--slack-webhook /s", setting: "--slack-webhook", group: "different", job: []string{"--notify 'rebasebot-notify-slack --webhook-file /s --on ready,up-to-date,paused,needs-resolver,verification-failed,error'"}},
		{args: `--slack-webhook "$D/s"`, setting: "--slack-webhook", group: "different", job: []string{`--notify "rebasebot-notify-slack --webhook-file '$D/s' --on ready`}},
		{args: "--slack-webhook /s --slack-notify changes", setting: "--slack-notify", group: "different", job: []string{"--on ready,paused,needs-resolver,verification-failed,error'"}},
		{args: "--slack-webhook /s --slack-notify errors", setting: "--slack-notify", group: "exact", job: []string{"--on paused,needs-resolver,verification-failed,error'"}},
		{args: "--slack-webhook /s --slack-notify none", setting: "--slack-notify", group: "exact", job: []string{"!--notify"}},
		{args: "--slack-webhook /s --slack-notify none", setting: "--slack-webhook", group: "exact"},
		{args: "--slack-notify all", setting: "--slack-notify", group: "exact", job: []string{"!--notify"}},
		{args: "--title-prefix BUG-1", setting: "--title-prefix", group: "exact", policy: []string{"title: 'BUG-1: Merge https://github.com/up/app/tree/main ({{.Onto.Short}}) into {{.Dest.Branch}}'"}},
		{args: "--title-prefix ''", setting: "--title-prefix", group: "exact", policy: []string{"title: 'Merge https"}},
		{args: "--title-prefix '{{x'", setting: "--title-prefix", group: "exact", policy: []string{`title: '{{"{{"}}x: Merge https`}},
		{args: "--dry-run", setting: "--dry-run", group: "exact", job: []string{"--dry-run"}},
		{args: "--tag-policy none", setting: "--tag-policy", group: "exact", policy: []string{"!classify"}},
		{args: "--tag-policy", setting: "--tag-policy", group: "exact", policy: []string{"!classify"}},
		{args: "--tag-policy soft", setting: "--tag-policy", group: "different", policy: []string{"'^UPSTREAM: <drop>:', as: drop", "as: upstream-pr, pr: $1", "!as: carry", "!recovered"}, item: []string{"does not know"}},
		{args: "--tag-policy=strict", setting: "--tag-policy", group: "different", policy: []string{"'^UPSTREAM: ', as: carry", "'.*', as: drop", "recovered: 'UPSTREAM: <carry>:"}},
		{args: "--tag-policy lax", setting: "--tag-policy", group: "not"},
		{args: "", setting: "--conflict-policy auto", group: "different", item: []string{"-Xtheirs", "can lose upstream content", "draft PR", "exits 0", "as: owned", "OWNERS and the upstream files the fork deleted"}},
		{args: "--conflict-policy", setting: "--conflict-policy", group: "different", item: []string{"-Xtheirs"}},
		{args: "--conflict-policy auto", setting: "--conflict-policy", group: "different", item: []string{"-Xtheirs"}},
		{args: "--conflict-policy=warn", setting: "--conflict-policy", group: "different", item: []string{"logged the upstream lines it lost"}},
		{args: "--conflict-policy strict", setting: "--conflict-policy", group: "different", item: []string{"failed the run"}},
		{args: "--bot-emails a@b c@d", setting: "--bot-emails", group: "different", item: []string{"squashed"}},
		{args: "--exclude-commits abc def", setting: "--exclude-commits", group: "not", job: []string{"!--exclude-commits"}, item: []string{`--exclude-commits abc,def --reason "<why>"`}},
		{args: "", setting: "rebase/manual label", group: "different", policy: []string{"pause-labels: [rebase/manual]"}},
		{args: "--ignore-manual-label", setting: "--ignore-manual-label", group: "exact", policy: []string{"!pause-labels"}},
		{args: "", setting: "open ART PRs", group: "different", item: []string{"openshift-bot"}},
		{args: "--dest OpenShift/app:main", setting: "open ART PRs", group: "different"},
		{args: "--dest elsewhere/app:main", setting: "open ART PRs", group: ""},
		{args: "", setting: "changes made in merge commits", group: "different"},
		{args: "--force-rebase", setting: "--force-rebase", group: "exact", job: []string{"--force-rebase", "--onto refs/remotes/upstream/main"}},
		{args: "--update-go-modules", setting: "--update-go-modules", group: "exact",
			policy: []string{"regenerate:\n  run: |\n", "go mod vendor", "as: generated", "'**/vendor/**'", "regenerate: 'UPSTREAM: <drop>: Updating and vendoring go modules after an upstream rebase'",
				"'^UPSTREAM: <drop>: Updating and vendoring go modules after an upstream rebase$', as: drop", "'^UPSTREAM: <carry>: Updating and vendoring go modules after an upstream rebase$', as: drop", "!refresh"}},
		{args: "--always-run-hooks", setting: "--always-run-hooks", group: "exact", policy: []string{"!refresh"}, item: []string{"no hooks"}},
		{args: "--always-run-hooks --update-go-modules", setting: "--always-run-hooks", group: "exact", policy: []string{"refresh:\n  run: |\n", "  refresh: 'UPSTREAM: <drop>: Updating"}},
		{args: "--always-run-hooks --update-go-modules --post-rebase-hook ./h.sh", setting: "--always-run-hooks", group: "not", policy: []string{"!refresh"}},
		{args: "--post-rebase-hook _BUILTIN_/update_go_modules.sh", setting: "--post-rebase-hook", group: "exact", policy: []string{"go mod vendor"}},
		{args: "--post-rebase-hook _BUILTIN_/update_go_modules_no_vendor.sh", setting: "--post-rebase-hook", group: "exact", policy: []string{"go mod tidy", "!vendor", "Updating go modules after"}},
		{args: "--post-rebase-hook git:dest/main:hack/h.sh", setting: "--post-rebase-hook", group: "not", item: []string{"run: ./hack/h.sh under regenerate:", "outputs:", "!Commit"}},
		{args: "--post-rebase-hook git:https://github.com/openshift/app/main:hack/h.sh", setting: "--post-rebase-hook", group: "not", item: []string{"run: ./hack/h.sh under", "!Commit"}},
		{args: "--post-rebase-hook git:https://github.com/OpenShift/app/main:hack/h.sh", setting: "--post-rebase-hook", group: "not", item: []string{"!Commit"}},
		{args: "--post-rebase-hook git:https://github.com/o/tools/v2:a/h.sh git:dest/main:g.sh", setting: "--post-rebase-hook", group: "not",
			item: []string{"Commit a/h.sh from o/tools (branch v2) to openshift/app", "run: ./hack/h.sh && ./g.sh", "only scripts the destination repository holds"}},
		{args: "--post-rebase-hook git:https://git.example.com/o/tools/v2:h.sh", setting: "--post-rebase-hook", group: "not", item: []string{"from https://git.example.com/o/tools (branch v2)"}},
		{args: "--post-rebase-hook h.sh --update-go-modules", setting: "--post-rebase-hook", group: "not", policy: []string{"go mod vendor"}, item: []string{"before the go commands"}},
		{args: "--post-rebase-hook h.sh", setting: "--post-rebase-hook", group: "not", item: []string{"ready without what it changes", "!<drop>"}},
		{args: "--post-rebase-hook h.sh --tag-policy soft", setting: "--post-rebase-hook", group: "not", item: []string{"UPSTREAM: <drop> are dropped", "go back to an older version"}},
		{args: "--post-rebase-hook h.sh --tag-policy soft --sync-mode merge", setting: "--post-rebase-hook", group: "not", item: []string{"!<drop>"}},
		{args: "--pre-rebase-hook git:https://github.com/o/t/main:check.sh", setting: "--pre-rebase-hook", group: "not", item: []string{"check.sh from o/t (branch main) in the job before sync", "REBASEBOT_SOURCE"}},
		{args: "--pre-carry-commit-hook ./p.sh", setting: "--pre-carry-commit-hook", group: "not"},
		{args: "--pre-push-rebase-branch-hook ./p.sh", setting: "--pre-push-rebase-branch-hook", group: "not", item: []string{"verify:"}},
		{args: "--pre-create-pr-hook ./p.sh", setting: "--pre-create-pr-hook", group: "not", item: []string{"after sync"}},
		{args: "--sync-mode replay", setting: "--sync-mode", group: "exact", policy: []string{"!strategy"}},
		{args: "--sync-mode merge", setting: "--sync-mode", group: "different", policy: []string{"strategy: merge", "title: 'Sync upstream main into {{.Dest.Branch}}'"}},
		{args: "--sync-mode merge --tag-policy strict", setting: "--tag-policy", group: "not", policy: []string{"!classify", "!recovered"}, item: []string{"refuses this flag with --sync-mode merge"}},
		{args: "--sync-mode merge", setting: "--conflict-policy auto", group: ""},
		{args: "--sync-mode merge", setting: "rebase/manual label", group: "exact"},
		// Python's argparse accepts any unambiguous prefix.
		{args: "--exclude abc", setting: "--exclude-commits", group: "not"},
		{args: "--no-such-flag x", setting: "--no-such-flag", group: "not", item: []string{"no such argument", "and 1 word after it"}},
		{args: "$EXTRA", setting: "$EXTRA", group: "not", item: []string{"$EXTRA is not set in the input"}},
		{args: `--tag-policy "$P"`, setting: "--tag-policy", group: "not", item: []string{"$P is not set"}},
	} {
		c := convertShell(t, "rebasebot "+base+tc.args)
		group, it := where(t, c, tc.setting)
		if group != tc.group {
			t.Errorf("%q: %s is in %q, want %q", tc.args, tc.setting, group, tc.group)
			continue
		}
		job := strings.Join(append(slices.Clone(c.Setup), c.Sync), "\n")
		for _, chk := range []struct {
			name, text string
			want       []string
		}{
			{"policy", c.Policy, tc.policy},
			{"job", job, tc.job},
			{"item", strings.Join([]string{it.Value, it.Now, it.Differs, it.Why, it.Do}, "\n"), tc.item},
		} {
			for _, w := range chk.want {
				neg := strings.HasPrefix(w, "!")
				if strings.Contains(chk.text, strings.TrimPrefix(w, "!")) == neg {
					t.Errorf("%q: %s has %q = %v:\n%s", tc.args, chk.name, strings.TrimPrefix(w, "!"), neg, chk.text)
				}
			}
		}
		if (c.Status == NeedsPerson) != (len(c.NotConverted) > 0) {
			t.Errorf("%q: status %s with %d not converted", tc.args, c.Status, len(c.NotConverted))
		}
	}
}

// A flag takes no part in the policy when the job adds it, or one of its
// values, only under a condition.
func TestConditions(t *testing.T) {
	t.Parallel()
	const nightly = `[ "$NIGHTLY" = yes ]`
	job := func(always, sometimes string) string {
		return "A=(" + base + always + ")\nif " + nightly + "; then A+=(" + sometimes + "); fi\nrebasebot \"${A[@]}\"\n"
	}
	for _, tc := range []struct{ always, sometimes, setting, why string }{
		{"", "--update-go-modules", "--update-go-modules", "The job passes it only when " + nightly + "."},
		{"--update-go-modules", "--always-run-hooks", "--always-run-hooks", "The job passes it only when " + nightly + "."},
		{"--post-rebase-hook _BUILTIN_/update_go_modules.sh", "_BUILTIN_/update_go_modules_no_vendor.sh", "--post-rebase-hook",
			"The job passes _BUILTIN_/update_go_modules_no_vendor.sh only when " + nightly + "."},
		{"--post-rebase-hook ./a.sh", "./b.sh ./c.sh", "--post-rebase-hook", "The job passes ./b.sh and ./c.sh only when " + nightly + "."},
		{"--exclude-commits aaaaaaa", "bbbbbbb", "--exclude-commits", "The job passes bbbbbbb only when " + nightly + "."},
		{"--bot-emails a@x", "b@x", "--bot-emails", "The job passes b@x only when " + nightly + "."},
		{"--title-prefix", "BUG-1", "--title-prefix", "The job passes BUG-1 only when " + nightly + "."},
	} {
		c := convertShell(t, job(tc.always, tc.sometimes))
		group, it := where(t, c, tc.setting)
		if c.Status != NeedsPerson || group != "not" || !strings.Contains(it.Why, tc.why) {
			t.Errorf("%s and sometimes %s: status %s, group %q, %+v", tc.always, tc.sometimes, c.Status, group, it)
		}
		if p := checkPolicy(t, c); p.Regenerate != nil && tc.setting != "--always-run-hooks" || p.Refresh != nil || strings.Contains(c.Policy, "BUG-1") {
			t.Errorf("%s and sometimes %s: the policy holds it\n%s", tc.always, tc.sometimes, c.Policy)
		}
	}
	c := convertShell(t, job("--always-run-hooks", "--update-go-modules"))
	if group, it := where(t, c, "--always-run-hooks"); group != "not" || !strings.Contains(it.Why, "hooks that were not converted") {
		t.Errorf("--always-run-hooks beside a hook under a condition is in %q: %+v", group, it)
	}
	// The value of a secret's flag is not repeated.
	c = convertShell(t, job("--github-user-token", "planted"))
	if _, it := where(t, c, "--github-user-token"); !strings.Contains(it.Why, "passes its value only when "+nightly) || strings.Contains(c.Text(), "planted") {
		t.Errorf("a token under a condition: %+v", it)
	}
}

func TestSourceRefs(t *testing.T) {
	t.Parallel()
	const rest = " --dest openshift/app:main --rebase bot/app:r"
	for _, tc := range []struct{ src, group, policy, job, suggestion string }{
		{"rebasebot --source up/app:v1.2.3" + rest, "exact", "onto: v1.2.3\n", "", ""},
		{"rebasebot --source up/app:release/1.2" + rest, "exact", "/tree/release%2F1.2 ({{", "", ""},
		{"V=main\nrebasebot --source https://github.com/up/app:${V}" + rest, "exact", "onto: main\n", "", ""},
		{"SRC=up/app:release-1\nmain() { rebasebot --source \"$SRC\"" + rest + "; }\nSRC=up/app:main\nmain \"$@\"", "exact", "onto: main\n", "", ""},
		{"V=$(git ls-remote --heads https://github.com/up/app 'refs/heads/release-*' | tail -n1)\nrebasebot --source up/app:$V" + rest, "not",
			"upstream: https://github.com/up/app\n\n", `# Set V as the old job does.|--onto "refs/remotes/upstream/$V"`, "latest-branch:release-*"},
		{"V=$(git ls-remote --tags https://github.com/up/app | tail -n1)\nrebasebot --source up/app:$V" + rest, "not", "/tree/{{.Onto.Ref}}", `--onto "refs/tags/$V"`, ""},
		{"V=$(cat version)\nrebasebot --source up/app:$V" + rest, "not", "", `# Set onto from $V|--onto "$onto"`, ""},
		{"if test -n \"$A\"; then V=a; else V=b; fi\nrebasebot --source up/app:$V" + rest, "not", "", `--onto "$onto"`, ""},
		{`rebasebot --source "$SRC"` + rest, "not", "title: 'Merge {{.Onto.Ref}}", "# Set upstream to the source repository's URL.\ngit remote add upstream \"$upstream\"|# Set onto to|--onto \"$onto\"", ""},
	} {
		c := convertShell(t, tc.src)
		group, it := where(t, c, "--source")
		job := strings.Join(append(slices.Clone(c.Setup), c.Sync), "\n")
		if group != tc.group || !strings.Contains(c.Policy, tc.policy) || !strings.Contains(strings.Join(c.Suggestions, "\n"), tc.suggestion) {
			t.Errorf("%s\ngroup %s, item %+v, suggestions %q\n%s", tc.src, group, it, c.Suggestions, c.Policy)
		}
		for _, w := range strings.Split(tc.job, "|") {
			if !strings.Contains(job, w) {
				t.Errorf("%s\njob has no %q:\n%s", tc.src, w, job)
			}
		}
	}

	c := convertShell(t, "rebasebot --source-repo up/app --source-ref-hook _BUILTIN_/source-ref-hooks/latest-stable-release.sh"+rest)
	if g, _ := where(t, c, "--source-ref-hook"); g != "exact" || !strings.Contains(c.Sync, `--onto "refs/tags/$tag"`) || !strings.Contains(strings.Join(c.Setup, "\n"), "tag=$(git ls-remote --tags --refs https://github.com/up/app |") {
		t.Errorf("latest-stable: %s\n%s\n%s", g, strings.Join(c.Setup, "\n"), c.Sync)
	}
	if g, _ := where(t, c, "--source-repo"); g != "exact" {
		t.Errorf("--source-repo is in %q", g)
	}
	c = convertShell(t, "rebasebot --source-repo up/app --source-ref-hook git:https://github.com/o/t/main:pick.sh"+rest)
	if g, it := where(t, c, "--source-ref-hook"); g != "not" || !strings.Contains(it.Do, "pick.sh from o/t (branch main)") || !strings.Contains(it.Do, "REBASEBOT_SOURCE_REPO=up/app") {
		t.Errorf("custom ref hook: %s %+v", g, it)
	}
}

// TestLatestStableTag runs the job line that replaces the built-in hook on
// tags that sort differently as text, as versions and with pre-releases.
func TestLatestStableTag(t *testing.T) {
	t.Parallel()
	c := convertShell(t, "rebasebot --source-repo up/app --source-ref-hook _BUILTIN_/source-ref-hooks/latest-stable-release.sh --dest o/a:main --rebase b/a:r")
	i := slices.IndexFunc(c.Setup, func(s string) bool { return strings.HasPrefix(s, "tag=") })
	_, pipeline, _ := strings.Cut(c.Setup[i], " | ")
	cmd := exec.Command("sh", "-c", "tag=$(cat | "+pipeline+`; printf %s "$tag"`)
	cmd.Stdin = strings.NewReader("a\trefs/tags/v1.9.0\nb\trefs/tags/v1.10.0\nc\trefs/tags/v1.10.0-hotfix\nd\trefs/tags/v2.0.0-rc.1\ne\trefs/tags/v2.0.0-beta.0\n")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "v1.10.0" {
		t.Fatalf("picked %q, %v", out, err)
	}
}

// The report describes the title that the policy has.
func TestTitleItem(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		"rebasebot " + base:                       "pr.title in .rebasebot.yaml. Its commit ID has 12 characters instead of 7",
		"rebasebot " + base + "--sync-mode merge": "pr.title in .rebasebot.yaml",
		"rebasebot --source up/app:$V --dest openshift/app:main --rebase bot/app:rebase": "pr.title in .rebasebot.yaml. Its commit ID has 12 characters instead of 7. It names an upstream branch as upstream/<branch>",
	} {
		if _, it := where(t, convertShell(t, args), "PR title"); it.Now != want {
			t.Errorf("%s: %q, want %q", args, it.Now, want)
		}
	}
}

func TestSameRepository(t *testing.T) {
	t.Parallel()
	c := convertShell(t, "rebasebot --source openshift/app:v1 --dest openshift/app:v1 --rebase bot/app:r --always-run-hooks --post-rebase-hook ./h.sh")
	setup := strings.Join(c.Setup, "\n")
	// A second remote for origin's URL would make onto: ambiguous.
	if strings.Contains(setup, "remote add upstream") || !strings.Contains(setup, "git fetch --tags origin") {
		t.Errorf("setup:\n%s", setup)
	}
	// The advice names the remote that the setup has.
	for _, args := range []string{"--source openshift/app:$R", "--source-repo openshift/app --source-ref-hook ./h.sh"} {
		text := convertShell(t, "rebasebot "+args+" --dest openshift/app:main --rebase bot/app:r").Text()
		if strings.Contains(text, "refs/remotes/upstream/") || strings.Count(text, "refs/remotes/origin/<branch>") != 2 {
			t.Errorf("%s: a remote that the setup does not have:\n%s", args, text)
		}
	}
	if _, it := where(t, c, "--post-rebase-hook"); !strings.Contains(it.Do, "under refresh:") {
		t.Errorf("same branch: %+v", it)
	}
	if !strings.Contains(strings.Join(c.Suggestions, "\n"), "same branch") {
		t.Errorf("suggestions %q", c.Suggestions)
	}
}

// A variable can hold the URL that comes before the owner and repository.
func TestServerURL(t *testing.T) {
	t.Parallel()
	const run = "rebasebot --source SERVER/up/app:main --dest SERVER/openshift/foo:main --rebase SERVER/$REPO:r"
	for name, c := range map[string]*Conversion{
		"shell":    convertShell(t, strings.ReplaceAll(run, "SERVER", "$GITHUB_SERVER_URL")),
		"workflow": convertFile(t, "x.yml", "jobs:\n  a:\n    steps:\n    - run: "+strings.ReplaceAll(run, "SERVER", "${{ github.server_url }}")+"\n", nil),
	} {
		setup := strings.Join(c.Setup, "\n")
		if c.Status != Converted || !strings.Contains(setup, "https://github.com/openshift/foo foo\ncd foo\ngit remote add upstream https://github.com/up/app\ngit remote add rebase \"https://github.com/$REPO\"\n") {
			t.Errorf("%s: status %s, setup\n%s", name, c.Status, setup)
		}
	}
	// What another variable holds before them is not known.
	cmds, err := Read("job.sh", []byte("rebasebot --source up/app:main --dest $S/openshift/foo:main --rebase bot/foo:r"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Convert(cmds[0]); err == nil || !strings.Contains(err.Error(), "--dest $S/openshift/foo:main has more than <owner>/<repo>:<branch>, and $S is not set in the input") {
		t.Errorf("a destination behind an unknown variable: %v", err)
	}
	for _, source := range []string{"--source $S/up/app:main", "--source-repo $S/up/app --source-ref-hook ./h.sh"} {
		c := convertShell(t, "rebasebot "+source+" --dest openshift/foo:main --rebase bot/foo:r")
		if setup := strings.Join(c.Setup, "\n"); c.Status != NeedsPerson || strings.Contains(setup, "$S") || !strings.Contains(setup, `git remote add upstream "$upstream"`) {
			t.Errorf("%s: status %s, setup\n%s", source, c.Status, setup)
		}
	}
}

func TestInlineHook(t *testing.T) {
	t.Parallel()
	job := func(body string) string {
		return "hook=$(mktemp)\ncat > \"$hook\" <<'EOF'\n" + body + "EOF\nchmod +x \"$hook\"\nrebasebot " + base + "--post-rebase-hook \"$hook\""
	}
	const commit = "git commit -q -m 'UPSTREAM: <drop>: vendor'\n"
	const gen = "set -e\nmake gen\ngit add x.go\n"
	c := convertShell(t, job("#!/usr/bin/env bash\nset -euo pipefail\n\ngo mod tidy\ngo mod vendor\ngit add -- go.mod go.sum vendor/\nif ! git diff --cached --quiet; then\n  "+commit+"fi\n"))
	p := checkPolicy(t, c)
	if g, _ := where(t, c, "--post-rebase-hook"); g != "exact" || p.Regenerate == nil || p.Regenerate.Run != "set -eu\ngo mod tidy\ngo mod vendor\n" ||
		!slices.Equal(p.Regenerate.Outputs, []string{"go.mod", "go.sum", "vendor/**"}) || p.Subjects.Regenerate != "UPSTREAM: <drop>: vendor" || len(p.Rules) != 0 {
		t.Fatalf("%s %+v\n%s", g, p.Regenerate, c.Policy)
	}
	if !strings.Contains(strings.Join(c.Suggestions, "\n"), "'go.sum', 'vendor/**'") {
		t.Errorf("suggestions %q", c.Suggestions)
	}
	for name, tc := range map[string]struct{ body, run string }{
		"one line":                 {"set -e\nmake gen\ngit add x.go && " + commit, "set -e\nmake gen\n"},
		"or":                       {gen + "git diff --cached --quiet || " + commit, "set -e\nmake gen\n"},
		"stops by its first line":  {"#!/bin/sh -e\nmake gen\ngit add x.go\n" + commit, "set -e\nmake gen\n"},
		"cd in a subshell":         {"set -e\n(cd api && make gen)\ngit add x.go\n" + commit, "set -e\n(cd api && make gen)\n"},
		"make in a directory":      {"set -e\nmake -C api gen || exit 1\ngit add x.go\n" + commit, "set -e\nmake -C api gen || exit 1\n"},
		"a failure it allows":      {"set -e\nmake gen || true\ngit add x.go\n" + commit, "set -e\nmake gen || true\n"},
		"stages an ignored file":   {"set -e\nmake gen\ngit add -f x.go\n" + commit, "set -e\nmake gen\n"},
		"its own variable":         {"set -e\nD=api\nmake gen DIR=\"$D\"\ngit add x.go\n" + commit, "set -e\nD=api\nmake gen DIR=\"$D\"\n"},
		"a variable that is there": {"set -e\nmake gen DIR=\"$HOME\"\ngit add x.go\n" + commit, "set -e\nmake gen DIR=\"$HOME\"\n"},
	} {
		c := convertShell(t, job(tc.body))
		p := checkPolicy(t, c)
		if g, _ := where(t, c, "--post-rebase-hook"); g != "exact" || p.Regenerate == nil || p.Regenerate.Run != tc.run || p.Regenerate.Outputs[0] != "x.go" {
			t.Errorf("%s: %s\n%s", name, g, c.Policy)
		}
	}
	// The subject is the one bash gives the commit.
	for message, want := range map[string]string{
		"\"UPSTREAM: <drop>: run \\`make gen\\` for \\\"api\\\" \\d\"": "UPSTREAM: <drop>: run `make gen` for \"api\" \\d",
		`$'UPSTREAM: <drop>: it\'s generated'`:                         "UPSTREAM: <drop>: it's generated",
		`UPSTREAM:\ \<drop\>:\ gen`:                                    "UPSTREAM: <drop>: gen",
		`'UPSTREAM: <drop>: a\b'`:                                      `UPSTREAM: <drop>: a\b`,
	} {
		out, err := exec.Command("bash", "-c", "printf %s "+message).Output()
		if err != nil || string(out) != want {
			t.Fatalf("bash reads %s as %q, %v", message, out, err)
		}
		p := checkPolicy(t, convertShell(t, job(gen+"git commit -m "+message+"\n")))
		if p.Subjects == nil || len(p.Classify) == 0 {
			t.Errorf("%s: the hook is not converted", message)
			continue
		}
		if p.Subjects.Regenerate != want || !regexp.MustCompile(p.Classify[0].Subject).MatchString(want) {
			t.Errorf("%s: the subject is %q, and %s drops the commits", message, p.Subjects.Regenerate, p.Classify[0].Subject)
		}
	}
	for name, body := range map[string]string{
		"stages everything":        "set -e\nmake gen\ngit add -A\n" + commit,
		"subject the sync keeps":   gen + "git commit -m 'UPSTREAM: <carry>: gen'\n",
		"no commit":                gen,
		"other git command":        "set -e\ngit checkout main -- x.go\ngit add x.go\n" + commit,
		"reads the source ref":     "set -e\nmake gen REF=$REBASEBOT_SOURCE\ngit add x.go\n" + commit,
		"reads the job's variable": "set -e\nmake gen REF=$GEN_REF\ngit add x.go\n" + commit,
		"not POSIX":                "set -e\nx=(a b)\nmake \"${x[@]}\"\ngit add x.go\n" + commit,
		"computed subject":         gen + "git commit -m \"UPSTREAM: <drop>: $(date)\"\n",
		"needs pipefail":           "set -eo pipefail\nmake gen | tee log\ngit add x.go\n" + commit,
		"work inside the git step": "set -e\ngit add x.go && make gen && " + commit,
		// The outputs are relative to where the script stands by then.
		"cd":                      "set -e\ncd api\ngo generate ./...\ngit add x.go\n" + commit,
		"cd that can fail":        "set -e\ncd api || exit 1\nmake gen\ngit add x.go\n" + commit,
		"pushd":                   "set -e\npushd api\nmake gen\ngit add x.go\n" + commit,
		"cd in a function":        "set -e\nin() { cd api; }\nin\nmake gen\ngit add x.go\n" + commit,
		"cd in braces":            "set -e\n{ cd api; make gen; }\ngit add x.go\n" + commit,
		"cd behind eval":          "set -e\neval 'cd api'\nmake gen\ngit add x.go\n" + commit,
		"git in a directory":      "set -e\nmake gen\ngit -C api add x.go\n" + commit,
		"staged in a subshell":    "set -e\n(cd api && make gen && git add x.go)\n" + commit,
		"names its tool by a var": "set -e\nT=cd\n$T api\ngit add x.go\n" + commit,
		// run: fails with its last command, and the script went on.
		"goes on after a failure": "make gen\ngit add x.go\n" + commit,
		"turns stopping off":      "set -e\nset +e\nmake gen\ngit add x.go\n" + commit,
		"leaves early":            "set -e\ntest -f Makefile || exit 0\nmake gen\ngit add x.go\n" + commit,
		"leaves when unchanged":   gen + "git diff --cached --quiet && exit 0\n" + commit,
		"runs in the background":  "set -e\nmake gen &\nwait\ngit add x.go\n" + commit,
		"traps":                   "set -e\ntrap 'rm -f tmp' EXIT\nmake gen\ngit add x.go\n" + commit,
		"loads another file":      "set -e\n. ./hack/env.sh\nmake gen\ngit add x.go\n" + commit,
		// The outputs or the commit would not be the ones it made.
		"two commits":            gen + "git commit -m 'UPSTREAM: <drop>: a'\nmake b\ngit add b.go\ngit commit -m 'UPSTREAM: <drop>: b'\n",
		"works after the commit": gen + commit + "make more\n",
		"commits all":            gen + "git commit -a -m 'UPSTREAM: <drop>: a'\n",
		"amends":                 gen + "git commit --amend -m 'UPSTREAM: <drop>: a'\n",
		"a message body":         gen + "git commit -m 'UPSTREAM: <drop>: a' -m 'body'\n",
		"a pattern":              "set -e\nmake gen\ngit add 'api/*.go'\n" + commit,
		"commits on a condition": "set -e\nmake gen\ngit add x.go\nif test -f y; then " + strings.TrimSpace(commit) + "; fi\n",
		"writes a here-document": "set -e\ncat > x.go <<E\npackage x\nE\ngit add x.go\n" + commit,
		"not a shell script":     "#!/usr/bin/env python3\nset -e\nmake gen\ngit add x.go\n" + commit,
	} {
		c := convertShell(t, job(body))
		if g, _ := where(t, c, "--post-rebase-hook"); g != "not" || strings.Contains(c.Policy, "regenerate") {
			t.Errorf("%s: converted as %s\n%s", name, g, c.Policy)
		}
	}
	// The script ends before the delimiter, however that is written, and
	// <<- takes the tabs off each line.
	const lines = gen + "echo 'a\n\tb' > y.go\n" + commit
	for _, tc := range []struct{ op, end, body string }{
		{`<<'EOF'`, "EOF", lines}, {`<<\EOF`, "EOF", lines}, {`<<E\OF`, "EOF", lines}, {`<<"EOF"`, "EOF", lines}, {`<<'\E'`, `\E`, lines}, {`<<' E '`, " E ", lines},
		{`<<''`, "", lines}, {`<<E'O'F`, "EOF", lines}, {`<<EOF`, "EOF", lines}, {`<<-'EOF'`, "EOF", "\t" + strings.ReplaceAll(lines, "\n", "\n\t")}, {`<<-EOF`, "\tEOF", "\t" + lines},
	} {
		src := "cat " + tc.op + "\n" + strings.TrimSuffix(tc.body, "\t") + tc.end + "\n"
		out, err := exec.Command("bash", "-c", src).Output()
		if err != nil {
			t.Fatalf("%s: %v", tc.op, err)
		}
		cmds, err := Read("job.sh", []byte(strings.Replace(src, "cat", "cat > h.sh", 1)+"rebasebot "+base+"--post-rebase-hook h.sh"), nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.op, err)
		}
		if got := cmds[0].files["h.sh"]; got.text != string(out) || !got.exact {
			t.Errorf("%s: read %+v, and bash writes %q", tc.op, got, out)
		}
		if c, err := Convert(cmds[0]); err != nil || !strings.Contains(c.Policy, "make gen") {
			t.Errorf("%s: the hook is not converted: %v", tc.op, err)
		}
	}
	// A script that stays the maintainer's to move has to reach the
	// repository first, and no repository holds this one.
	_, it := where(t, convertShell(t, job("make gen\n")), "--post-rebase-hook")
	if !strings.Contains(it.Do, "The job writes $hook itself. Commit that script to openshift/app, for example as hack/hook.") || !strings.Contains(it.Do, "run: ./hack/hook") ||
		!strings.Contains(it.Do, "use $REBASEBOT_ONTO, the upstream commit, in place of source/$REBASEBOT_SOURCE, and remove any check that stops when REBASEBOT_SOURCE is not set") {
		t.Errorf("a written script: %q", it.Do)
	}
	// An unquoted heredoc whose text depends on the job is not known.
	c = convertShell(t, "cat > h.sh <<EOF\nset -e\nmake $TARGET\ngit add x.go\n"+commit+"EOF\nrebasebot "+base+"--post-rebase-hook h.sh")
	if g, _ := where(t, c, "--post-rebase-hook"); g != "not" {
		t.Errorf("a heredoc with an unknown variable converted as %s", g)
	}
}

// TestGoModulesScript runs the generated command with a stub go, against
// what update_go_modules.sh does.
func TestGoModulesScript(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, flag string
		workspace  bool
		ignore     string
		want       []string
	}{
		{"modules", "--update-go-modules", false, "bin/\n", []string{".: mod tidy", ".: mod vendor", "extra: mod tidy", "extra: mod vendor", "sub: mod tidy", "sub: mod vendor"}},
		{"workspace", "--update-go-modules", true, "", []string{".: work sync", ".: work vendor"}},
		{"ignored vendor", "--update-go-modules", false, "/sub/vendor/\n", []string{".: mod tidy", ".: mod vendor", "extra: mod tidy", "extra: mod vendor", "sub: mod tidy"}},
		{"ignored vendor in a workspace", "--update-go-modules", true, "vendor\n", []string{".: work sync"}},
		{"no vendor", "--post-rebase-hook _BUILTIN_/update_go_modules_no_vendor.sh", false, "", []string{".: mod tidy", "extra: mod tidy", "sub: mod tidy"}},
		{"no vendor workspace", "--post-rebase-hook _BUILTIN_/update_go_modules_no_vendor.sh", true, "", []string{".: work sync"}},
	} {
		dir := t.TempDir()
		root, bin, log := filepath.Join(dir, "repo"), filepath.Join(dir, "bin"), filepath.Join(dir, "log")
		write := func(p, s string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			// A process that another test starts while a script is open for
			// writing keeps it open, and Linux then refuses to run it.
			syscall.ForkLock.RLock()
			defer syscall.ForkLock.RUnlock()
			if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(bin, "go"), "#!/bin/sh\necho \"$(basename \"$PWD\"): $*\" >> "+log+"\ntest ! -f fail\n")
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		write(filepath.Join(root, "go.mod"), "upstream\n")
		write(filepath.Join(root, "sub/go.mod"), "upstream\n")
		write(filepath.Join(root, "sub/go.sum"), "upstream\n")
		if tc.workspace {
			write(filepath.Join(root, "go.work"), "upstream\n")
		}
		write(filepath.Join(root, ".gitignore"), tc.ignore)
		git("init", "-q")
		git("add", "-A")
		git("commit", "-qm", "upstream")
		onto := git("rev-parse", "HEAD")
		for _, f := range []string{"go.mod", "go.sum", "sub/go.mod", "sub/go.sum", "extra/go.mod", "extra/go.sum"} {
			write(filepath.Join(root, f), "fork\n")
		}
		if tc.workspace {
			write(filepath.Join(root, "go.work"), "fork\n")
		}
		p := checkPolicy(t, convertShell(t, "rebasebot "+base+tc.flag))
		run := func() error {
			cmd := exec.Command("sh", "-c", p.Regenerate.Run)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "REBASEBOT_ONTO="+onto)
			out, err := cmd.CombinedOutput()
			t.Logf("%s: %v %s", tc.name, err, out)
			return err
		}
		if err := run(); err != nil {
			t.Fatal(tc.name, err)
		}
		for f, want := range map[string]string{"go.mod": "upstream\n", "go.sum": "fork\n", "sub/go.mod": "upstream\n", "sub/go.sum": "upstream\n", "extra/go.mod": "fork\n", "extra/go.sum": "fork\n"} {
			if got, _ := os.ReadFile(filepath.Join(root, f)); string(got) != want {
				t.Errorf("%s: %s is %q, want %q", tc.name, f, got, want)
			}
		}
		if got, _ := os.ReadFile(filepath.Join(root, "go.work")); tc.workspace && string(got) != "upstream\n" {
			t.Errorf("%s: go.work is %q", tc.name, got)
		}
		b, _ := os.ReadFile(log)
		got := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(b)), "repo: ", ".: "), "\n")
		slices.SortStableFunc(got, func(a, b string) int { return strings.Compare(a[:strings.Index(a, ":")], b[:strings.Index(b, ":")]) })
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s ran %q, want %q", tc.name, got, tc.want)
		}
		// A failing go command fails the whole command.
		write(filepath.Join(root, "fail"), "")
		write(filepath.Join(root, "sub/fail"), "")
		if run() == nil {
			t.Errorf("%s: a failing go command was ignored", tc.name)
		}
	}
}

var fixtureFlag = regexp.MustCompile(`^--?[a-z]`)

// TestFixtures converts every real configuration in testdata. Each output
// has to be one the Go CLI accepts, and each flag of the input has to be
// in exactly one group of the report.
func TestFixtures(t *testing.T) {
	t.Parallel()
	status := map[string]string{
		"opendatahub-io-mcp-lifecycle-operator-main.yaml": Converted,
		"openshift-cri-o-main.yaml":                       Converted,
		"openshift_restic_oadp-1.5.env.sh":                Skipped,
	}
	for _, glob := range []string{"testdata/ci-operator/*.yaml", "testdata/workflow/*.yml", "testdata/oadp/rebase-configs/*.env.sh"} {
		files, err := filepath.Glob(glob)
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v %v", glob, files, err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			cmds, err := Read(f, b, func(rel string) ([]byte, error) { return os.ReadFile(filepath.Join(filepath.Dir(f), rel)) })
			if err != nil || len(cmds) != 1 {
				t.Errorf("%s: %d commands, %v", f, len(cmds), err)
				continue
			}
			c, err := Convert(cmds[0])
			if err != nil {
				t.Errorf("%s: %v", f, err)
				continue
			}
			want := status[filepath.Base(f)]
			if want == "" {
				want = NeedsPerson
			}
			if c.Status != want {
				t.Errorf("%s: status %s, want %s", f, c.Status, want)
			}
			if c.Status == Skipped {
				continue
			}
			checkPolicy(t, c)
			if !strings.HasPrefix(c.Sync, "rebasebot sync --to ") {
				t.Errorf("%s: sync %q", f, c.Sync)
			}
			in := map[string]bool{}
			for _, w := range cmds[0].Args {
				if s := w.String(); fixtureFlag.MatchString(s) {
					name, _, _ := strings.Cut(s, "=")
					in[name] = true
				}
			}
			got := map[string]int{}
			for _, items := range [][]Item{c.Exact, c.Different, c.NotConverted} {
				for _, it := range items {
					if !it.Default {
						got[it.Setting]++
					}
				}
			}
			for name := range in {
				if got[name] != 1 {
					t.Errorf("%s: %s is in %d groups, want 1", f, name, got[name])
				}
			}
			for _, it := range c.NotConverted {
				if it.Why == "" || it.Do == "" {
					t.Errorf("%s: %s says too little: %+v", f, it.Setting, it)
				}
			}
			if text := c.Text(); strings.ContainsAny(text, "\ue000\ue001\ue002\ue003") {
				t.Errorf("%s: a mark leaked into the report", f)
			}
		}
	}
}

func TestFixtureDetails(t *testing.T) {
	t.Parallel()
	read := func(f string) *Conversion {
		t.Helper()
		f = "testdata/" + f
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		return convertFile(t, f, string(b), func(rel string) ([]byte, error) { return os.ReadFile(filepath.Join(filepath.Dir(f), rel)) })
	}
	velero := read("oadp/rebase-configs/openshift_velero_oadp-1.5.env.sh")
	if !strings.Contains(velero.Policy, "onto: v1.16.2\n") || !strings.Contains(strings.Join(velero.Suggestions, "\n"), "VELERO_UPSTREAM_TAG from versions/oadp-1.5.env") {
		t.Errorf("the version file's tag is not used:\n%s\n%q", velero.Policy, velero.Suggestions)
	}
	plugin := read("oadp/rebase-configs/openshift_openshift_velero_plugin_oadp-1.4.env.sh")
	if g, it := where(t, plugin, "GO_VET_TAGS"); g != "not" || it.Value != "exclude_graphdriver_devicemapper,exclude_graphdriver_btrfs" {
		t.Errorf("GO_VET_TAGS: %s %+v", g, it)
	}
	kopia := read("oadp/rebase-configs/migtools_kopia_oadp-dev.env.sh")
	if g, it := where(t, kopia, "--source"); g != "not" || !strings.Contains(it.Value, "project-velero/kopia:$UPSTREAM_KOPIA_TAG_BRANCH_FOR_VELERO") {
		t.Errorf("kopia source: %s %+v", g, it)
	}
	fork := read("workflow/fork-sync.yml")
	if fork.Source.Job != "sync/Replay carries" || !strings.Contains(fork.Policy, "upstream: https://github.com/pingdotgg/t3code\n") ||
		!strings.Contains(fork.Sync, `--github-app-id "$APP_ID"`) || strings.Contains(fork.Sync, "--force-rebase") ||
		!strings.Contains(strings.Join(fork.Setup, "\n"), `# Add --force-rebase to sync only when: [[ "$FORCE" == true ]]`) {
		t.Errorf("workflow: %+v\n%s\n%s", fork.Source, strings.Join(fork.Setup, "\n"), fork.Sync)
	}
	b, _ := os.ReadFile("testdata/workflow/fork-sync.yml")
	if line := strings.Split(string(b), "\n")[fork.Source.Line-1]; !strings.Contains(line, `rebasebot "${args[@]}"`) {
		t.Errorf("line %d is %q", fork.Source.Line, line)
	}
}

func TestConvertRefusesUnknownFlags(t *testing.T) {
	t.Parallel()
	cmds, err := Read("job.sh", []byte("a=("+base+")\na[$I]=x\nrebasebot \"${a[@]}\""), nil)
	if err != nil {
		t.Fatal(err)
	}
	const want = "the input does not say whether ${a[@]} gives it: the converter cannot follow an index that a is assigned or unset at"
	if _, err := Convert(cmds[0]); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%v, want %q", err, want)
	}
}

func TestConvertRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ args, want string }{
		{"sync --onto main", "a command of the Go CLI"},
		{"show", "a command of the Go CLI"},
		{"continue", "a command of the Go CLI"},
		{"edit 1", "a command of the Go CLI"},
		{"drop 1 --reason x", "a command of the Go CLI"},
		{"accept 1 --reason x", "a command of the Go CLI"},
		{"arrange", "a command of the Go CLI"},
		{"version", "a command of the Go CLI"},
		{"--dest o/a:m --rebase b/a:r", "needs --source or --source-repo"},
		{"--source u/a:m", "needs --dest and --rebase"},
		{"--source u/a:m --source-repo u/a --source-ref-hook x --dest o/a:m --rebase b/a:r", "not both"},
		{"--source-repo u/a --dest o/a:m --rebase b/a:r", "only together"},
		{"--source u/a --dest o/a:m --rebase b/a:r", "--source u/a does not have the form"},
		{"--source https://gitlab.com/u/a:m --dest o/a:m --rebase b/a:r", "not on https://github.com"},
	} {
		_, err := Convert(ReadArgs(strings.Fields("rebasebot " + tc.args))[0])
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.args, err, tc.want)
		}
	}
}
