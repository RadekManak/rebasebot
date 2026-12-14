package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// publishing reports whether runPublish handles cmd.
func publishing(cmd string) bool {
	return cmd == "publish" || cmd == "push" || cmd == "resume"
}

// runPublish runs publish, push and resume. Each exits 0 once it did its
// work, whatever the session's outcome, and 1 when it could not.
func runPublish(cmd string, rest []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebasebot "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print one JSON report on stdout")
	colorMode := fs.String("color", "auto", colorUsage)
	forgeDir := fs.String("forge-dir", "", "the local forge's directory (default: rebasebot-forge inside the bare repository)")
	var to, base, shape, stateDir, onto *string
	var dryRun *bool
	switch cmd {
	case "publish", "push":
		to = fs.String("to", "", "<remote>/<branch> to push to (default: the target resume or the last publish remembered)")
		base = fs.String("base", "", "the branch the PR targets (default: the remembered one, or the local branch at the destination)")
		shape = fs.String("shape", "", "synthetic (default) keeps the merge of dest and upstream under the carries; linear omits it")
		dryRun = fs.Bool("dry-run", false, "show what would be pushed and changed on the PR; touch neither the remote, the forge nor the session")
		stateDir = fs.String("state-dir", "", "session directory (default: the only saved session, the one whose repair worktree you are in, or the only one whose destination is HEAD)")
	case "resume":
		onto = fs.String("onto", "", "replay the PR onto this newer upstream commit or ref and recheck its decisions")
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage of rebasebot %s:\n", cmd)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nExamples\n%s\n", examples[cmd])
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
			fmt.Fprintln(stderr, "resume needs the PR URL, as in rebasebot resume local:///srv/fork.git/pull/1")
		} else {
			fmt.Fprintf(stderr, "unexpected argument %q\n", pos[len(pos)-1])
		}
		fs.Usage()
		return 1
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	var r *report.Report
	if cmd == "resume" {
		r, err = engine.Resume(dir, pos[0], engine.ResumeOptions{Onto: *onto, ForgeDir: *forgeDir})
	} else {
		r, err = engine.Publish(dir, *stateDir, engine.PublishOptions{To: *to, Base: *base, Shape: *shape, ForgeDir: *forgeDir, DryRun: *dryRun, PushOnly: cmd == "push"})
	}
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	engine.ScopeActions(r)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return fail(stdout, stderr, cmd, false, err)
		}
		return 0
	}
	report.WriteTextWith(stdout, r, textOptions(dir, r, color))
	return 0
}
