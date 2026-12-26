package convert

import (
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// beforeFirstRun says what the move to the Go CLI needs around the job. No
// flag stands for these steps, and the first sync fails without them.
func (c *converter) beforeFirstRun() {
	add := func(s string) { c.out.BeforeFirstRun = append(c.out.BeforeFirstRun, s) }

	tools := []string{"rebasebot"}
	if strings.Contains(strings.Join(append(slices.Clone(c.out.Setup), c.out.Sync), "\n"), "rebasebot-notify-slack") {
		tools = append(tools, "rebasebot-notify-slack")
	}
	tools = append(tools, "Git 2.49 or later")
	if slices.ContainsFunc(c.pol.steps, func(s step) bool { return strings.Contains(s.run, "go mod ") }) {
		tools = append(tools, "Go")
	}
	if c.leftHooks {
		tools = append(tools, "what the hook scripts call")
	} else if slices.ContainsFunc(c.pol.steps, func(s step) bool { return !s.generated }) {
		tools = append(tools, "what the regenerate: command calls")
	}
	what := "Give the job an image with the Go rebasebot. The Python image refuses the command below. The new one needs "
	if c.cmd.actions {
		what = "Give the job the Go rebasebot, from a step that installs it or in an image. The Python one refuses the command below. The job needs "
	}
	add(what + list(tools) + ". docs/packaging.md in the rebasebot repository shows how to build it and add tools.")

	who := "the account the job uses"
	switch {
	case c.f.has("--github-user-token"):
		who = "the account behind the token"
	case c.f.has("--github-app-key") || c.f.has("--github-app-id"):
		who = "App " + c.appID("--github-app-id")
	}
	add("Give " + who + " write access to checks or commit statuses on " + c.dest.String() +
		". Python did not need it. The Go CLI posts its result there, and each sync ends in an error until it can.")

	_, branch, _ := c.f.first("--rebase").TrimPrefix("https://github.com/").Cut(":")
	if to := c.rebase.String() + ":" + branch.String(); c.ownBranch || to == c.f.first("--source").TrimPrefix("https://github.com/").String() {
		add("Stop the Python job, and merge or close its open PR.")
		return
	}
	add("Stop the Python job. Merge or close its open PR, then delete the branch " + branch.String() + " in " + c.rebase.String() +
		". The Go CLI never overwrites a branch it did not publish, so the first sync stops there, even when the old PR has merged.")
}

var (
	// toolEnv matches the variables that change what Go, Git and the
	// network do in a command.
	toolEnv = regexp.MustCompile(`^(GO[A-Z0-9]+|CGO_[A-Z_]+|GIT_(SSH|SSH_COMMAND|ASKPASS|CONFIG_[A-Z0-9_]+|SSL_[A-Z_]+|PROXY_[A-Z_]+)|NETRC|SSL_CERT_(FILE|DIR)|(?i:(https?|all|no)_proxy))$`)

	settingText = regexp.MustCompile(`^[\w.*/:~-]*$`)
	hostURL     = regexp.MustCompile(`^[a-z][a-z0-9]*://[\w.-]+(:[0-9]+)?/?$`)
)

// publicSetting reports whether a tool's setting holds no credential. A
// proxy URL can hold one before its host or in its path.
func publicSetting(v string) bool {
	return !slices.ContainsFunc(strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '|' }), func(s string) bool {
		return !hostURL.MatchString(s) && (!settingText.MatchString(s) || strings.Contains(s, "://") || looksEncoded(s))
	})
}

// environment reports the variables that reached Python's hooks and go
// commands from the job, and that the Go CLI does not pass on.
func (c *converter) environment() {
	var others []string
	for _, s := range c.cmd.env {
		if policy.Passes(s.name) || strings.HasPrefix(s.name, "REBASEBOT_") {
			continue
		}
		tool := toolEnv.MatchString(s.name)
		switch v, static := s.value.Static(); {
		case tool && c.regenerates && static && publicSetting(v):
			c.pol.env = append(c.pol.env, "export "+s.name+"="+quote(v))
			c.out.Exact = append(c.out.Exact, Item{Setting: "$" + s.name, Value: v, Now: "set in run: under regenerate: in " + policy.File + ", since the Go CLI does not pass the job's own on"})
		case tool && c.regenerates:
			why := "The job sets it for the go commands, and the Go CLI does not pass it on. "
			if static {
				why += "The report leaves the value out, since it can hold a credential."
			} else {
				why += "The input does not give its value: " + s.value.Why() + "."
			}
			c.out.NotConverted = append(c.out.NotConverted, Item{Setting: "$" + s.name, Why: why,
				Do: "Add export " + s.name + "=<value> at the top of run: under regenerate:. Everyone who can read the repository can read the policy, so keep a credential in ~/.netrc, which the go commands read."})
		case c.leftHooks && (tool || !s.read):
			others = append(others, "$"+s.name)
		}
	}
	if len(others) > 0 {
		c.out.NotConverted = append(c.out.NotConverted, Item{Setting: list(others),
			Why: "The job exports " + oneMany(others, "it", "them") + ", and the Go CLI does not pass the job's variables to the commands it runs.",
			Do:  "If a hook script reads one, set it in the command, as in run: NAME=<value> ./hack/<script>. Everyone who can read the repository can read the policy, so let the script read a credential from a file."})
	}
}
