package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// publishing reports whether runPublish handles cmd.
func publishing(cmd string) bool {
	return cmd == "publish" || cmd == "push" || cmd == "pr" || cmd == "resume"
}

// runPublish runs publish, push, pr and resume. Each exits 0 once it did its
// work, whatever the session's outcome, and 1 when it could not.
func runPublish(cmd string, rest []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebasebot "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON, full := jsonFlags(fs)
	colorMode := fs.String("color", "auto", colorUsage)
	forgeDir := fs.String("forge-dir", "", "the local forge's directory (default: rebasebot-forge inside the bare repository)")
	appID, appKey := githubAppFlags(fs)
	var to, base, stateDir, onto, dest *string
	shape := new(string)
	var dryRun *bool
	switch cmd {
	case "pr":
		to = fs.String("to", "", "<remote>/<branch> that already holds the session, as push left it (default: the target resume or the last push remembered)")
		base = fs.String("base", "", "the branch the PR targets (default: the remembered one, or the local branch at the destination)")
		dryRun = fs.Bool("dry-run", false, "show what would change on the PR and its check; touch neither the forge nor the session")
		stateDir = fs.String("state-dir", "", "session directory (default: the only saved session, the one whose repair worktree you are in, the one sync or resume bound this worktree to, or the only one whose destination is HEAD)")
	case "publish", "push":
		to = fs.String("to", "", "<remote>/<branch> to push to (default: the target resume or the last publish remembered)")
		base = fs.String("base", "", "the branch the PR targets (default: the remembered one, or the local branch at the destination)")
		shape = fs.String("shape", "", "synthetic (default) keeps the merge of dest and upstream under the carries; linear omits it")
		dryRun = fs.Bool("dry-run", false, "show what would be pushed and changed on the PR; touch neither the remote, the forge nor the session")
		stateDir = fs.String("state-dir", "", "session directory (default: the only saved session, the one whose repair worktree you are in, the one sync or resume bound this worktree to, or the only one whose destination is HEAD)")
	case "resume":
		onto = fs.String("onto", "", "replay the PR onto this newer upstream commit or ref and recheck its decisions")
		dest = fs.String("dest", "", "move the PR onto a newer destination commit and carry forward its decisions")
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage of rebasebot %s:\n", cmd)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nExamples\n%s\n", examples[cmd])
		fmt.Fprintf(stderr, "\nExit codes\n  %s\n", exitNotes[cmd])
	}
	var pos []string
	for {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 1
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *full && !*asJSON {
		return fail(stdout, stderr, cmd, false, errFullNeedsJSON)
	}
	color, err := colorOn(*colorMode, *asJSON, stdout)
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	want := 0
	if cmd == "resume" {
		want = 1
	}
	if len(pos) != want {
		if want == 1 {
			fmt.Fprintln(stderr, "resume needs the PR URL, as in rebasebot resume https://github.com/org/repo/pull/123, or <remote>/<branch> when no PR is open")
		} else {
			fmt.Fprintf(stderr, "unexpected argument %q\n", pos[len(pos)-1])
		}
		fs.Usage()
		return 1
	}
	dir, err := os.Getwd()
	if err == nil {
		err = git.Supported()
	}
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	var r *report.Report
	creds := github.Credentials{AppID: *appID, AppKey: *appKey}
	if cmd == "resume" {
		r, err = engine.Resume(dir, pos[0], engine.ResumeOptions{Onto: *onto, Dest: *dest, ForgeDir: *forgeDir, GitHub: creds})
	} else {
		r, err = engine.Publish(dir, *stateDir, engine.PublishOptions{To: *to, Base: *base, Shape: *shape, ForgeDir: *forgeDir, DryRun: *dryRun, PushOnly: cmd == "push", PROnly: cmd == "pr", GitHub: creds})
		err = tellActions(r, err, *dryRun)
	}
	if err != nil {
		return failOn(r, stdout, stderr, cmd, *asJSON, err)
	}
	engine.ScopeActions(dir, r)
	if *asJSON {
		if err := writeReport(stdout, r, *full); err != nil {
			return fail(stdout, stderr, cmd, false, err)
		}
		return 0
	}
	report.WriteTextWith(stdout, r, textOptions(dir, r, color))
	return 0
}

// githubAppFlags adds the GitHub App flags. Their defaults stay empty in
// help, so a key in the environment is never printed; the forge reads
// REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY itself.
func githubAppFlags(fs *flag.FlagSet) (id, key *string) {
	id = fs.String("github-app-id", "", "GitHub App ID to publish as, with --github-app-key (default: REBASEBOT_GITHUB_APP_ID)")
	key = fs.String("github-app-key", "", "the GitHub App's private key: a PEM file path or the PEM itself (default: REBASEBOT_GITHUB_APP_KEY)")
	return id, key
}
