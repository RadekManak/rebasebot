// Package convert turns configurations of the Python rebasebot into the Go
// CLI's .rebasebot.yaml and sync command. It parses shell, YAML and command
// lines statically and never runs them. A value only the job can compute is
// reported, not guessed, and every flag of the input ends in exactly one of
// three groups: converted exactly, converted with different behaviour, or
// not converted.
//
// It stands apart from the core: nothing else imports it, and what the core
// cannot express is an entry in the last group.
package convert

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/policy"
)

// Conversion statuses.
const (
	// Converted means every flag was converted, exactly or with different
	// behaviour.
	Converted = "converted"
	// NeedsPerson means at least one flag was not converted.
	NeedsPerson = "needs-person"
	// Skipped means the configuration runs no rebasebot.
	Skipped = "skipped"
)

// Source says where a command came from.
type Source struct {
	File string `json:"file,omitempty"`
	// Job is the job, step or test that runs the command.
	Job  string `json:"job,omitempty"`
	Line int    `json:"line,omitempty"`
}

// Item is one setting of the old configuration and what became of it.
type Item struct {
	// Setting is the Python flag, or what an unlisted argument says.
	Setting string `json:"setting"`
	Value   string `json:"value,omitempty"`
	// Default marks behaviour Python has without a flag asking for it.
	Default bool `json:"default,omitempty"`
	// Now is where the setting went.
	Now string `json:"now,omitempty"`
	// Differs says how behaviour changes.
	Differs string `json:"differs,omitempty"`
	// Why says why the setting was not converted, and Do what a person
	// should do about it.
	Why string `json:"why,omitempty"`
	Do  string `json:"do,omitempty"`
}

// Conversion is the result for one rebasebot command.
type Conversion struct {
	Source Source `json:"source"`
	Status string `json:"status"`
	// Reason says why a configuration was skipped.
	Reason string `json:"reason,omitempty"`
	// Dest is the destination as owner/repo:branch. The policy belongs in
	// .rebasebot.yaml on that branch, in a commit with CommitSubject.
	Dest string `json:"dest,omitempty"`
	// BeforeFirstRun is what a person has to do around the job, whatever
	// its flags are.
	BeforeFirstRun []string `json:"before_first_run,omitempty"`

	Policy        string `json:"policy,omitempty"`
	CommitSubject string `json:"commit_subject,omitempty"`
	// Setup is what the job runs before Sync, the Go CLI's command.
	Setup []string `json:"setup,omitempty"`
	Sync  string   `json:"sync,omitempty"`

	Exact        []Item   `json:"exact"`
	Different    []Item   `json:"different"`
	NotConverted []Item   `json:"not_converted"`
	Suggestions  []string `json:"suggestions"`
}

// Command is one Python rebasebot command read from an input.
type Command struct {
	Source Source
	Args   []Word
	// HookEnv holds the NAME=value pairs the job sets for hook scripts.
	HookEnv []string
	// SkipReason is set when the configuration runs no rebasebot.
	SkipReason string

	files map[string]script
	notes []string
	// env is the environment the job gives the call.
	env []setting
	// noProw marks a command that is known to run outside Prow.
	noProw bool

	// actions marks a step of a GitHub Actions workflow.
	actions bool
}

type converter struct {
	cmd Command
	f   flags
	out *Conversion
	pol policyDoc

	upstream    Word // the source repository as a URL
	repo        Word // the same as owner/name
	ref         Word // the ref --source names, if any
	dest, base  Word
	rebase      Word // rebase repository as owner/name
	branch      Word // the branch --rebase names
	to          string
	onto        string
	title       string
	merge       bool
	regenerates bool // --update-go-modules or a hook became regenerate
	leftHooks   bool // some hook was not converted
	setup       []string
	sync        []string
}

// upstreamRemote is the job's remote for the source. A second remote for
// the destination's own URL would make the policy's onto: ambiguous.
func (c *converter) upstreamRemote() string {
	if sameRepo(c.repo, c.dest) {
		return "origin"
	}
	return "upstream"
}

// sameRepo reports whether a and b name one repository. GitHub ignores the
// case of a name, and the shell does not ignore that of a variable.
func sameRepo(a, b Word) bool {
	s, known := a.Static()
	t, both := b.Static()
	return a.String() == b.String() || known && both && strings.EqualFold(s, t)
}

// Convert maps one command to the Go CLI's policy and command line. No
// output holds a value that looks like a secret.
func Convert(cmd Command) (*Conversion, error) {
	out, err := convert(cmd)
	if err != nil {
		return nil, errors.New(Redact(err.Error()))
	}
	out.redact()
	return out, nil
}

func convert(cmd Command) (*Conversion, error) {
	out := &Conversion{Source: cmd.Source, Exact: []Item{}, Different: []Item{}, NotConverted: []Item{}, Suggestions: []string{}}
	if cmd.SkipReason != "" {
		out.Status, out.Reason = Skipped, cmd.SkipReason
		return out, nil
	}
	c := &converter{cmd: cmd, f: parseArgs(cmd.Args), out: out}
	if err := c.f.check(cmd.Args); err != nil {
		return nil, err
	}
	mode, _ := c.f.first("--sync-mode").Static()
	c.merge = mode == policy.StrategyMerge
	if err := c.repositories(); err != nil {
		return nil, err
	}
	for _, name := range c.f.order {
		if c.merge && slices.Contains(replayOnly, name) {
			c.not(name, "The Python rebasebot refuses this flag with --sync-mode merge.", "Remove it.")
			continue
		}
		if c.f.when(name) != "" && !slices.Contains(onSync, name) {
			c.not(name, "The job passes "+c.passed(name)+". "+policy.File+" has no conditions.",
				"Decide which case the policy is for, and convert the command again with each value always there or always gone.")
			c.leftHooks = c.leftHooks || name == "--update-go-modules" || strings.HasSuffix(name, "-hook") && name != "--source-ref-hook"
			continue
		}
		c.flag(name)
	}
	for _, u := range c.f.unknown {
		it := Item{Setting: u.setting(), Why: "The Python rebasebot has no such argument, so its command line fails. The report leaves the value out, since it can be a secret.",
			Do: "Remove it, or check it for a typo."}
		if u.values > 0 {
			it.Value = "and " + count(u.values, "word") + " after it"
		}
		if u.word.Why() != "" {
			it.Why = "The input does not say what this argument is: " + u.word.Why() + "."
			it.Do = "Find its value and convert the command again with the value in place."
		}
		c.out.NotConverted = append(c.out.NotConverted, it)
	}
	c.defaults()
	c.environment()
	for _, v := range cmd.HookEnv {
		name, val, _ := strings.Cut(v, "=")
		c.out.NotConverted = append(c.out.NotConverted, Item{Setting: name, Value: val,
			Why: "The job sets this variable for its hook scripts. The Go CLI does not pass the job's variables to the commands it runs.",
			Do:  "Set it in the command that reads it, as in run: " + name + "=" + policy.ShellWord(val) + " ./hack/<script>."})
	}
	return out, c.finish()
}

// replayOnly are the flags the Python CLI refuses in merge mode.
var replayOnly = []string{"--tag-policy", "--conflict-policy", "--bot-emails", "--exclude-commits", "--pre-rebase-hook", "--pre-carry-commit-hook",
	"--post-rebase-hook", "--pre-create-pr-hook", "--update-go-modules", "--always-run-hooks", "--force-rebase"}

// onSync are the flags that become part of the sync command alone, where
// the job can keep passing them under a condition.
var onSync = []string{"--force-rebase", "--dry-run", "--slack-webhook"}

// repositories splits the source, destination and rebase arguments, which
// the rest of the conversion names.
func (c *converter) repositories() error {
	split := func(name string) (repo, branch Word, err error) {
		w := c.f.first(name)
		if s, ok := w.Static(); ok && strings.Contains(s, "://") && !strings.HasPrefix(s, "https://github.com/") {
			return repo, branch, fmt.Errorf("%s %s is not on https://github.com, the only host the Python rebasebot reads", name, s)
		}
		repo, branch, ok := onGitHub(w).Cut(":")
		_, static := repo.Static()
		if !ok || branch.empty() || static && slashes(repo) != 1 {
			return repo, branch, fmt.Errorf("%s %s does not have the form <owner>/<repo>:<branch>", name, w)
		}
		if slashes(repo) > 1 {
			return repo, branch, fmt.Errorf("%s %s has more than <owner>/<repo>:<branch>, and %s; write the repository out and convert it again", name, w, repo.Why())
		}
		return repo, branch, nil
	}
	var err error
	if c.dest, c.base, err = split("--dest"); err != nil {
		return err
	}
	if c.rebase, c.branch, err = split("--rebase"); err != nil {
		return err
	}
	remote := "rebase"
	if sameRepo(c.rebase, c.dest) {
		remote = "origin"
	}
	c.to = Word{Parts: append(known(remote+"/"), c.branch.Parts...)}.Shell()
	if c.f.has("--source") {
		// A wholly unknown source is reported on --source.
		if w := c.f.first("--source"); w.Why() == "" || strings.Contains(w.String(), ":") {
			if c.repo, c.ref, err = split("--source"); err != nil {
				if w.Why() == "" {
					return err
				}
				c.repo, c.ref = Word{}, Word{}
			}
		}
	} else {
		c.repo = onGitHub(c.f.first("--source-repo"))
		if c.repo.Why() != "" && slashes(c.repo) > 1 {
			c.repo = Word{}
		}
	}
	if s, ok := c.repo.Static(); ok && s != "" {
		c.upstream = literal("https://github.com/" + s)
	}
	c.out.Dest = c.dest.String() + ":" + c.base.String()
	return nil
}

// passed says under which conditions the job passes the flag and its values.
func (c *converter) passed(name string) string {
	own := c.f.conds[name]
	var out, conds []string
	if own != "" {
		out = append(out, "it only when "+oneLine(own))
	}
	for _, w := range c.f.values[name] {
		if w.Cond != own && w.Cond != "" {
			conds = append(conds, w.Cond)
		}
	}
	for _, cond := range dedupe(conds) {
		var vals []string
		for _, w := range c.f.values[name] {
			if w.Cond == cond {
				vals = append(vals, w.String())
			}
		}
		what := list(vals)
		if secretFlags[name] {
			what = "its value"
		}
		out = append(out, what+" only when "+oneLine(cond))
	}
	return strings.Join(out, ", and ")
}

// onGitHub drops the server's URL from the start of a repository. The
// variables that GitHub Actions gives it in can hold no other here, since
// Python read repositories only from https://github.com.
func onGitHub(w Word) Word {
	if len(w.Parts) > 1 && (w.Parts[0].Why != "" && w.Parts[0].Var == "GITHUB_SERVER_URL" || serverURL.MatchString(w.Parts[0].Text)) &&
		w.Parts[1].Why == "" && strings.HasPrefix(w.Parts[1].Text, "/") {
		return Word{Cond: w.Cond, Parts: append(known(w.Parts[1].Text[1:]), w.Parts[2:]...)}
	}
	return w.TrimPrefix("https://github.com/")
}

var serverURL = regexp.MustCompile(`^\$\{\{\s*github\.server_url\s*\}\}$`)

// slashes counts the slashes in the word's known text.
func slashes(w Word) int {
	n := 0
	for _, p := range w.Parts {
		if p.Why == "" {
			n += strings.Count(p.Text, "/")
		}
	}
	return n
}

func (c *converter) item(name string) Item {
	var vals []string
	for _, w := range c.f.values[name] {
		v := w.String()
		if secretFlags[name] && !namesFile(w) {
			v = redacted + " (neither an absolute path nor a variable, so it may be the secret itself; put the path of its file here)"
		}
		vals = append(vals, v)
	}
	it := Item{Setting: name, Value: strings.Join(vals, " ")}
	if c.f.repeated[name] {
		it.Value += " (the last of several, the one Python uses)"
	}
	if cond := c.f.conds[name]; cond != "" {
		it.Value = strings.TrimSpace(it.Value + " (only when " + oneLine(cond) + ")")
	}
	return it
}

func (c *converter) exact(name, now string) {
	it := c.item(name)
	it.Now = now
	c.out.Exact = append(c.out.Exact, it)
}

func (c *converter) differs(name, now, how string) {
	it := c.item(name)
	it.Now, it.Differs = now, how
	c.out.Different = append(c.out.Different, it)
}

func (c *converter) not(name, why, do string) {
	it := c.item(name)
	it.Why, it.Do = why, do
	c.out.NotConverted = append(c.out.NotConverted, it)
}

func (c *converter) notPart(name, now, why, do string) {
	c.not(name, why, do)
	c.out.NotConverted[len(c.out.NotConverted)-1].Now = now
}

func (c *converter) suggest(format string, a ...any) {
	c.out.Suggestions = append(c.out.Suggestions, fmt.Sprintf(format, a...))
}

// addSync appends words to the sync command. A flag the old job passes
// only under a condition is left out and named beside the command.
func (c *converter) addSync(name string, words ...string) {
	if cond := c.f.when(name); cond != "" {
		c.setup = append(c.setup, fmt.Sprintf("# Add %s to sync only when: %s", strings.Join(words, " "), oneLine(cond)))
		return
	}
	c.sync = append(c.sync, strings.Join(words, " "))
}

func (c *converter) flag(name string) {
	vals := c.f.values[name]
	if len(vals) == 0 && pythonFlags[name] != none && pythonFlags[name] != optional {
		c.not(name, "The flag has no value, so the Python command line fails.", "Give it a value, or remove it.")
		return
	}
	switch name {
	case "--source":
		c.source()
	case "--source-repo":
		if c.upstream.empty() {
			c.not(name, c.f.first(name).Why()+".", "Set upstream: in "+policy.File+" to the source repository's URL.")
			return
		}
		c.pol.upstreamFlag, c.pol.upstreamURL = name, c.upstream.String()
		c.exact(name, "upstream: in "+policy.File)
	case "--source-ref-hook":
		c.sourceHook()
	case "--dest":
		c.exact(name, "the repository and branch the job checks out, which hold "+policy.File+", and --base")
	case "--rebase":
		c.rebaseTarget()
	case "--git-username", "--git-email":
		key := map[string]string{"--git-username": "user.name", "--git-email": "user.email"}[name]
		c.exact(name, "git config "+key+" in the checkout")
	case "--working-dir":
		c.exact(name, "the directory the job clones into")
	case "--github-user-token":
		c.exact(name, "GITHUB_TOKEN, read from the same file")
	case "--github-app-id", "--github-app-key":
		c.exact(name, name+" on sync")
	case "--github-cloner-id", "--github-cloner-key":
		c.cloner(name)
	case "--slack-webhook":
		c.slack()
	case "--slack-notify":
		c.slackNotify()
	case "--update-go-modules":
		c.regenerates = true
		c.exact(name, "regenerate: in "+policy.File+", which does what update_go_modules.sh did and keeps its commit subject. rules: marks the same files generated, so a conflict in one takes upstream's version for regenerate to rebuild. As before, the fork's own go.mod edits, such as replace lines, last only as far as go mod tidy restores them")
	case "--dry-run":
		c.addSync(name, "--dry-run")
		c.exact(name, "--dry-run on sync")
	case "--tag-policy":
		c.tagPolicy()
	case "--conflict-policy":
		c.conflictPolicy()
	case "--bot-emails":
		c.differs(name, "", "Python moved these authors' commits to the end and squashed each author's into one. The Go CLI replays them where they are, one by one, so the PR has more commits.")
	case "--exclude-commits":
		var shas []string
		for _, w := range vals {
			shas = append(shas, w.String())
		}
		c.not(name, "The Go CLI drops a commit once, with a reason, and the drop reaches the destination with that sync. Passed on every run, --exclude-commits fails as soon as the commits are no longer waiting to be replayed.",
			`Run one sync with --exclude-commits `+strings.Join(shas, ",")+` --reason "<why>". If it says that no carry in this sync matches one, an earlier sync already dropped the commit and nothing is left to do.`)
	case "--ignore-manual-label":
		c.exact(name, "nothing: the policy names no pause label")
	case "--pre-rebase-hook", "--pre-carry-commit-hook", "--post-rebase-hook", "--pre-push-rebase-branch-hook", "--pre-create-pr-hook":
		c.hook(name)
	case "--force-rebase":
		c.addSync(name, "--force-rebase")
		c.exact(name, "--force-rebase on sync, with --onto")
	case "--always-run-hooks":
		// Settled in finish, once every hook is known.
	case "--title-prefix":
		switch s, ok := c.f.first(name).Static(); {
		case ok && s == "":
			c.exact(name, "nothing: an empty prefix adds nothing")
			return
		case ok:
			c.title = escapeTemplate(s) + ": "
			c.exact(name, "pr.title in "+policy.File)
			return
		}
		c.not(name, c.f.first(name).Why()+", and pr.title in "+policy.File+" is fixed text.", "Put the prefix in pr.title.")
	case "--sync-mode":
		c.syncMode()
	}
}

// source converts --source. The repository is policy, and so is a ref the
// input spells out. A ref the job computes stays with the job.
func (c *converter) source() {
	const name = "--source"
	if c.upstream.empty() {
		c.not(name, "The input does not say what the source repository is: "+c.f.first(name).Why()+".",
			"Set upstream: and onto: in "+policy.File+", and check pr.title.")
		c.onto = `"$onto"`
		c.setup = append(c.setup, "# Set onto to the upstream ref to replay onto.")
		return
	}
	c.pol.upstreamFlag, c.pol.upstreamURL = name, c.upstream.String()
	ref := c.ref
	if s, ok := ref.Static(); ok {
		if o, err := policy.ParseOnto(s); err == nil && o.Kind == "" {
			c.pol.ontoRef = s
			if c.f.has("--force-rebase") {
				c.onto = policy.ShellWord("refs/remotes/" + c.upstreamRemote() + "/" + s)
				c.suggest("--force-rebase needs an explicit --onto, and the command assumes %s is a branch. For a tag, pass --onto refs/tags/%s.", s, s)
			}
			c.exact(name, "upstream: and onto: in "+policy.File)
			return
		}
		c.notPart(name, "upstream: in "+policy.File, fmt.Sprintf("%q is not a ref the Go CLI accepts as onto:.", s), "Pass --onto to sync.")
		return
	}
	why := ref.Why()
	hidden := slices.ContainsFunc(ref.Parts, func(p Part) bool { return p.Hidden })
	branch, tag := strings.Contains(why, "refs/heads/") || strings.Contains(why, "--heads"), strings.Contains(why, "refs/tags/") || strings.Contains(why, "--tags")
	do := "Keep the job's own lines that set it, before the sync command."
	switch {
	case branch && !tag && !hidden:
		c.onto = Word{Parts: append(known("refs/remotes/"+c.upstreamRemote()+"/"), ref.Parts...)}.Shell()
	case tag && !branch && !hidden:
		c.onto = Word{Parts: append(known("refs/tags/"), ref.Parts...)}.Shell()
	default:
		c.onto = `"$onto"`
		do += " Then set onto to refs/remotes/" + c.upstreamRemote() + "/<branch> or refs/tags/<tag> from that value."
		c.setup = append(c.setup, "# Set onto from "+ref.String()+": refs/remotes/"+c.upstreamRemote()+"/<branch> or refs/tags/<tag>.")
	}
	if c.onto != `"$onto"` {
		do += " sync then gets the result as --onto " + c.onto + "."
		for _, p := range ref.Parts {
			if p.Var != "" {
				c.setup = append(c.setup, "# Set "+p.Var+" as the old job does.")
			}
		}
	}
	c.notPart(name, "upstream: in "+policy.File, "The input does not give the source ref: "+why+". The converter runs nothing, so it cannot tell which ref that is.", do)
	if m := refGlob.FindStringSubmatch(why); m != nil {
		kind := map[string]string{"heads": policy.LatestBranch, "tags": policy.LatestTag}[m[1]]
		c.suggest("onto: %s:%s in %s could replace the job's own lookup. It picks the highest version among every matching name, so check that it picks the same ref the job does.", kind, m[2], policy.File)
	}
}

// refGlob finds a ref pattern that a lookup passes to git ls-remote.
var refGlob = regexp.MustCompile(`refs/(heads|tags)/([^\s'"|]*\*)['"\s]`)

const latestStable = "_BUILTIN_/source-ref-hooks/latest-stable-release.sh"

func (c *converter) sourceHook() {
	const name = "--source-ref-hook"
	loc := c.f.first(name)
	if s, _ := loc.Static(); s == latestStable && !c.upstream.empty() {
		c.setup = append(c.setup, "tag=$(git ls-remote --tags --refs "+policy.ShellWord(c.upstream.String())+` | sed 's|.*refs/tags/||' |`+
			` grep -vE '(alpha|beta|rc)' | sed '/-/!{s/$/_/}' | sort -V | sed 's/_$//' | tail -n1)`)
		c.onto = `"refs/tags/$tag"`
		c.exact(name, "the job's tag= line, which picks the tag as latest-stable-release.sh does, and --onto on sync")
		c.suggest("onto: latest-tag:<glob> in %s would replace the tag= line, but it also picks alpha, beta and rc tags of a newer version.", policy.File)
		return
	}
	h, repo := c.locate(loc), c.repo
	if repo.empty() {
		repo = c.f.first("--source-repo")
	}
	c.onto = `"$onto"`
	c.setup = append(c.setup, "# Set onto from the ref "+oneLine(h.path)+" prints: refs/tags/<tag> or refs/remotes/"+c.upstreamRemote()+"/<branch>.")
	c.not(name, "The Go CLI runs no script to choose the upstream ref.",
		"Run "+obtain([]hook{h})+" in the job with REBASEBOT_SOURCE_REPO="+repo.String()+" set, and pass the ref it prints to sync as --onto refs/tags/<tag> or --onto refs/remotes/"+c.upstreamRemote()+"/<branch>.")
}

func (c *converter) rebaseTarget() {
	const name = "--rebase"
	if sameRepo(c.rebase, c.dest) && c.branch.String() == c.base.String() {
		c.not(name, "It is the destination branch itself, and the Go CLI writes its result only to a branch of its own.",
			"Pass --to origin/<another branch> to sync.")
		return
	}
	c.exact(name, "--to "+c.to+" on sync")
}

// sameApp reports whether one App serves the destination and the rebase
// repository, so the Go CLI's single credential is enough.
func (c *converter) sameApp() bool {
	return c.appID("--github-app-id") == c.appID("--github-cloner-id")
}

// defaultApps are the App IDs the Python CLI falls back to.
var defaultApps = map[string]string{"--github-app-id": "137509", "--github-cloner-id": "137497"}

func (c *converter) appID(name string) string {
	if c.f.has(name) {
		return c.f.first(name).String()
	}
	return defaultApps[name]
}

func (c *converter) cloner(name string) {
	if c.f.has("--github-user-token") {
		c.exact(name, "nothing: --github-user-token takes its place, as it did in Python")
		return
	}
	if c.sameApp() {
		c.exact(name, "nothing more: one App serves both repositories")
		return
	}
	if name == "--github-cloner-key" && c.f.has("--github-cloner-id") {
		c.not(name, "It belongs to App "+c.appID("--github-cloner-id")+"; see --github-cloner-id.", "Nothing further, once --github-cloner-id is settled.")
		return
	}
	c.not(name, "Python pushed the rebase branch as a second App, "+c.appID("--github-cloner-id")+". The Go CLI uses one App for both repositories.",
		"Install App "+c.appID("--github-app-id")+" on "+c.rebase.String()+" with write access to contents, so it can push there.")
}

// notifyOn maps --slack-notify to the outcomes the Go sender posts for.
// Python reports a paused PR as an error.
var notifyOn = map[string]string{
	"all":     "ready,up-to-date,paused,needs-resolver,verification-failed,error",
	"changes": "ready,paused,needs-resolver,verification-failed,error",
	"errors":  "paused,needs-resolver,verification-failed,error",
}

func (c *converter) notifyMode() string {
	mode := "all"
	if c.f.has("--slack-notify") {
		mode, _ = c.f.first("--slack-notify").Static()
	}
	return mode
}

func (c *converter) slack() {
	const name = "--slack-webhook"
	mode := c.notifyMode()
	if mode == "none" {
		c.exact(name, "nothing: --slack-notify none sends no message")
		return
	}
	on, ok := notifyOn[mode]
	if !ok {
		on = notifyOn["all"]
	}
	hook := c.f.first(name)
	file, static := hook.Static()
	if !namesFile(hook) {
		file, static = redacted, true
	}
	cmd := `"rebasebot-notify-slack --webhook-file '` + hook.inDouble() + `' --on ` + on + `"`
	if static {
		cmd = `'rebasebot-notify-slack --webhook-file ` + strings.ReplaceAll(policy.ShellWord(file), "'", `'\''`) + ` --on ` + on + `'`
	}
	c.addSync(name, "--notify", cmd)
	c.differs(name, "--notify on sync, which runs rebasebot-notify-slack",
		"The message text changes, and it does not link the job log. Python stayed silent in Prow rehearsals; this posts from any run.")
}

func (c *converter) slackNotify() {
	const name = "--slack-notify"
	mode, static := c.f.first(name).Static()
	switch on, ok := notifyOn[mode]; {
	case !static:
		c.not(name, c.f.first(name).Why()+".", "Set --on of rebasebot-notify-slack to the outcomes to post.")
	case mode == "none":
		c.exact(name, "no --notify on sync")
	case !ok:
		c.not(name, mode+" is not a value the Python rebasebot accepts.", "Set --on of rebasebot-notify-slack to the outcomes to post.")
	case !c.f.has("--slack-webhook"):
		c.exact(name, "nothing: there is no webhook to post to")
	case mode == "changes":
		c.differs(name, "--on "+on, "Python stayed silent when the PR did not change. The Go sender posts every ready sync, changed or not.")
	default:
		c.exact(name, "--on "+on)
	}
}

func (c *converter) tagPolicy() {
	const name = "--tag-policy"
	mode, static := c.f.first(name).Static()
	if len(c.f.values[name]) == 0 {
		mode, static = "none", true
	}
	tags := "Python failed the run on an UPSTREAM: tag it does not know, such as UPSTREAM: revert:. The Go CLI keeps that commit. " +
		"Python asked GitHub whether a numbered commit's PR merged; the Go CLI looks for it in upstream's history as a subject ending in (#N) or a Merge pull request #N commit, and keeps the commit when it finds neither."
	switch {
	case !static:
		c.not(name, c.f.first(name).Why()+".", "Convert again with --tag-policy none, soft or strict.")
	case mode == "none":
		c.exact(name, "nothing: the Go CLI replays every commit unless "+policy.File+" says otherwise")
	case mode == "soft" || mode == "strict":
		c.pol.tags = mode
		how := tags
		if mode == "strict" {
			how += " Commits without an UPSTREAM: tag are dropped as before, and listed in the report with their diff."
		}
		c.differs(name, "classify: in "+policy.File+", and the subject of the commits rebasebot writes", how)
	default:
		c.not(name, mode+" is not a value the Python rebasebot accepts.", "Use none, soft or strict.")
	}
}

const autoText = "Python settled every conflict with -Xtheirs, which takes the fork's side and can lose upstream content without a word. " +
	"The Go CLI has no equivalent, on purpose. A conflict that no rules: entry settles leaves a draft PR that waits for a person, where Python went on. " +
	"The job still exits 0 then, unless sync has --exit-code. " +
	"List the files the fork decides on alone under rules: with as: owned, such as OWNERS and the upstream files the fork deleted. " +
	"Until then each upstream change to one of them can stop a sync."

func (c *converter) conflictPolicy() {
	const name = "--conflict-policy"
	mode, static := c.f.first(name).Static()
	if len(c.f.values[name]) == 0 {
		mode, static = "auto", true
	}
	always := "nothing to set: the Go CLI checks every commit for lost upstream content"
	switch {
	case !static:
		c.not(name, c.f.first(name).Why()+".", "Nothing to set. The Go CLI always checks for lost upstream content and stops at conflicts.")
	case mode == "auto":
		c.differs(name, "", autoText)
	case mode == "warn":
		c.differs(name, always, autoText+" Python logged the upstream lines it lost and opened the PR anyway. The Go CLI holds the PR until a person fixes each loss or accepts it with a reason.")
	case mode == "strict":
		c.differs(name, always, "Python failed the run when a conflict lost upstream lines, and settled the others with -Xtheirs. "+
			"The Go CLI leaves every conflict that no rules: entry settles, and every loss, in a draft PR for a person to finish. The job still exits 0 then, unless sync has --exit-code.")
	default:
		c.not(name, mode+" is not a value the Python rebasebot accepts.", "Nothing to set.")
	}
}

func (c *converter) syncMode() {
	const name = "--sync-mode"
	switch mode, static := c.f.first(name).Static(); {
	case !static:
		c.not(name, c.f.first(name).Why()+". The policy assumes replay.", "For merge mode, convert again with --sync-mode merge.")
	case mode == policy.StrategyReplay:
		c.exact(name, "nothing: replay is the default strategy")
	case mode == policy.StrategyMerge:
		c.pol.merge = true
		c.differs(name, "strategy: merge in "+policy.File,
			"On a conflict Python pushed upstream's commit and asked for a manual merge. The Go CLI pushes the merge with conflict markers in a draft PR, and rebasebot resume continues from it.")
	default:
		c.not(name, mode+" is not a value the Python rebasebot accepts.", "Use strategy: replay or merge.")
	}
}

// defaults reports what Python did without a flag asking for it.
func (c *converter) defaults() {
	add := func(list *[]Item, setting, now, how string) {
		*list = append(*list, Item{Setting: setting, Default: true, Now: now, Differs: how})
	}
	app := c.f.has("--github-app-key") && !c.f.has("--github-user-token")
	if app && !c.f.has("--github-app-id") {
		add(&c.out.Exact, "--github-app-id "+defaultApps["--github-app-id"], "--github-app-id on sync, since the Go CLI has no default App", "")
	}
	if !c.f.has("--ignore-manual-label") {
		c.pol.pause = true
		if c.merge {
			add(&c.out.Exact, "rebase/manual label", "pr.pause-labels in "+policy.File, "")
		} else {
			add(&c.out.Different, "rebase/manual label", "pr.pause-labels in "+policy.File,
				"Python skipped the sync when any open PR in the destination had the label. The Go CLI looks only at the sync's own PR.")
		}
	}
	c.prTitle()
	title := "pr.title in " + policy.File
	if strings.Contains(c.pol.title, "{{.Onto.Short}}") {
		title += ". Its commit ID has 12 characters instead of 7"
	}
	if strings.Contains(c.pol.title, "{{.Onto.Ref}}") && !strings.HasPrefix(c.onto, `"refs/tags/`) {
		title += ". It names an upstream branch as " + c.upstreamRemote() + "/<branch>"
	}
	add(&c.out.Exact, "PR title", title, "")
	if !c.cmd.noProw {
		add(&c.out.Different, "job log link in the PR", "",
			"In Prow, Python linked the job's log from the PR body. The Go CLI does not. The PR body holds the sync's report instead.")
	}
	if c.merge {
		return
	}
	if !c.f.has("--conflict-policy") {
		add(&c.out.Different, "--conflict-policy auto", "", autoText)
	}
	add(&c.out.Different, "changes made in merge commits", "",
		"Python skipped merge commits, so a change made only in a merge, such as its conflict resolution, was lost at the next sync. The Go CLI replays it as a commit of its own.")
	if s, ok := c.dest.Static(); ok && !strings.HasPrefix(strings.ToLower(s), "openshift") {
		// ART opens its PRs in OpenShift's organizations alone.
		return
	}
	add(&c.out.Different, "open ART PRs", "",
		`Python added the commits of an open "consistent with ART" PR by openshift-bot to each sync. The Go CLI does not. Such a PR merges on its own, and the sync PR's CI runs without it.`)
}

// finish settles what depends on the whole command line, writes the
// policy and the commands, and checks that the Go CLI accepts the policy.
func (c *converter) finish() error {
	if c.f.has("--update-go-modules") && c.f.conds["--update-go-modules"] == "" && !c.merge {
		// Python attached it after every post-rebase hook.
		s := goModules("--update-go-modules", true)
		s.drops = []string{modulesCarry}
		c.pol.steps = append(c.pol.steps, s)
	}
	if c.f.has("--always-run-hooks") && c.f.conds["--always-run-hooks"] == "" && !c.merge {
		c.alwaysRunHooks()
	}
	c.pol.from = path.Base(c.cmd.Source.File) + prefixed(", job ", c.cmd.Source.Job)
	c.out.CommitSubject = "Add rebasebot policy"
	if c.pol.tags != "" {
		c.out.CommitSubject = "UPSTREAM: <carry>: Add rebasebot policy"
	}
	c.out.Policy = c.pol.render(c.out.CommitSubject)
	p, err := policy.Parse([]byte(c.out.Policy))
	for _, cmd := range p.Commands() {
		_, refErr := policy.References(cmd)
		err = errors.Join(err, refErr)
	}
	if err != nil {
		return fmt.Errorf("the Go CLI would refuse the converted policy, which is a bug in the converter: %w", err)
	}
	c.commands()
	c.beforeFirstRun()
	if c.sameBranch() {
		c.suggest("Source and destination are the same branch, so no commit is ever replayed. With refresh: declared, sync opens a PR only when refresh: changes a file.")
	}
	c.out.Suggestions = append(c.out.Suggestions, c.cmd.notes...)
	c.out.Status = Converted
	if len(c.out.NotConverted) > 0 {
		c.out.Status = NeedsPerson
	}
	return nil
}

// sameBranch reports a configuration whose source is its destination. It
// replays nothing and exists to run hooks.
func (c *converter) sameBranch() bool {
	return sameRepo(c.repo, c.dest) && c.ref.String() == c.base.String()
}

func (c *converter) alwaysRunHooks() {
	const name = "--always-run-hooks"
	switch {
	case c.leftHooks && c.sameBranch():
		c.not(name, "It applies to the hooks that were not converted.", "Declare them under refresh:, which runs on every sync, even when upstream has nothing new.")
	case c.leftHooks:
		c.not(name, "It applies to the hooks that were not converted.",
			"Declare the ones that pull in outside content as refresh:, which runs on every sync even when upstream has not moved. regenerate: runs only when commits are replayed.")
	case c.regenerates:
		c.pol.refresh = true
		c.exact(name, "refresh: in "+policy.File+", which repeats the regenerate command on every sync, even when upstream has not moved")
	default:
		c.exact(name, "nothing: the command configures no hooks")
	}
}

// prTitle writes the title Python gave its PRs. A ref the input does not
// give is named by the Go CLI's own reference.
func (c *converter) prTitle() {
	s, static := c.ref.Static()
	from := c.upstream.String()
	switch {
	case c.merge && static && s != "":
		c.pol.title = c.title + "Sync upstream " + escapeTemplate(s) + " into {{.Dest.Branch}}"
		return
	case c.merge:
		c.pol.title = c.title + "Sync upstream {{.Onto.Ref}} into {{.Dest.Branch}}"
		return
	case from == "":
		from = "{{.Onto.Ref}}"
	case static && s != "":
		from += "/tree/" + escapeTemplate(url.PathEscape(s))
	case strings.HasPrefix(c.onto, `"refs/tags/`):
		from += "/tree/{{.Onto.Ref}}"
	default:
		from += " {{.Onto.Ref}}"
	}
	c.pol.title = c.title + "Merge " + from + " ({{.Onto.Short}}) into {{.Dest.Branch}}"
}

func escapeTemplate(s string) string { return strings.ReplaceAll(s, "{{", `{{"{{"}}`) }

// commands writes the job's checkout and the sync command.
func (c *converter) commands() {
	dir := c.f.first("--working-dir")
	if dir.empty() {
		if _, name, ok := c.dest.Cut("/"); ok && name.Why() == "" {
			dir = name
		} else {
			dir = literal("fork")
		}
	}
	repoURL := func(repo Word) string {
		return Word{Parts: append(known("https://github.com/"), repo.Parts...)}.Shell()
	}
	setup := []string{
		"git clone --no-tags --branch " + c.base.Shell() + " " + repoURL(c.dest) + " " + dir.Shell(),
		"cd " + dir.Shell(),
	}
	if remote := c.upstreamRemote(); remote == "upstream" {
		up := repoURL(c.repo)
		if c.repo.empty() {
			up = `"$upstream"`
			setup = append(setup, "# Set upstream to the source repository's URL.")
		}
		setup = append(setup, "git remote add upstream "+up)
	}
	if !sameRepo(c.rebase, c.dest) {
		setup = append(setup, "git remote add rebase "+repoURL(c.rebase))
	}
	setup = append(setup, "git fetch --tags "+c.upstreamRemote())
	if c.f.has("--git-username") {
		setup = append(setup, "git config user.name "+c.f.first("--git-username").Shell())
	}
	if c.f.has("--git-email") {
		setup = append(setup, "git config user.email "+c.f.first("--git-email").Shell())
	}
	if c.f.has("--github-user-token") {
		setup = append(setup, `export GITHUB_TOKEN="$(cat `+c.secretWord("--github-user-token")+`)"`)
	}
	if cond := c.f.when("--rebase"); cond != "" {
		setup = append(setup, "# Set $to to the <remote>/<branch> for sync's result. The old job passes --rebase "+c.rebase.String()+":"+c.branch.String()+" only when: "+oneLine(cond))
		c.to = `"$to"`
	} else if sameRepo(c.rebase, c.dest) && c.branch.String() == c.base.String() {
		setup = append(setup, "# Set $to to origin/<branch> for sync's result, a branch other than the destination.")
		c.to = `"$to"`
	}
	c.out.Setup = append(setup, c.setup...)

	args := []string{"--to " + c.to, "--base " + c.base.Shell()}
	if c.onto != "" {
		args = append(args, "--onto "+c.onto)
	}
	if !c.f.has("--github-user-token") && (c.f.has("--github-app-key") || c.f.has("--github-app-id")) {
		id := literal(defaultApps["--github-app-id"])
		if c.f.has("--github-app-id") {
			id = c.f.first("--github-app-id")
		}
		args = append(args, "--github-app-id "+id.Shell())
		if c.f.has("--github-app-key") {
			args = append(args, "--github-app-key "+c.secretWord("--github-app-key"))
		}
	}
	c.out.Sync = "rebasebot sync " + strings.Join(append(args, c.sync...), " \\\n    ")
	c.hidden()
}

// hidden asks for the arguments that the report leaves out of a command
// the setup or sync lines repeat.
func (c *converter) hidden() {
	for _, name := range c.f.order {
		for _, w := range c.f.values[name] {
			for _, p := range w.Parts {
				if p.Hidden && strings.Contains(strings.Join(c.out.Setup, "\n")+c.out.Sync, p.Text) {
					c.out.Setup = append([]string{"# " + oneLine(p.Text) + " stands for the old job's command. Put its arguments back."}, c.out.Setup...)
				}
			}
		}
	}
}

func (c *converter) secretWord(name string) string {
	if w := c.f.first(name); namesFile(w) {
		return w.Shell()
	}
	return policy.ShellWord(redacted)
}

// secretFlags take the path of a file that holds a secret. A value that is
// no path may be the secret itself.
var secretFlags = map[string]bool{"--github-user-token": true, "--github-app-key": true, "--github-cloner-key": true, "--slack-webhook": true}
