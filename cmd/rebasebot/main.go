// Command rebasebot keeps a downstream fork equal to upstream plus its
// carries. This build works offline: it plans, replays and verifies a sync
// locally and audits past syncs. It never pushes.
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

const usage = `rebasebot keeps a fork equal to upstream plus its carries.
This build works offline on a local repository. It never pushes.

Commands
  sync     replay the current branch's carries onto upstream and verify (--no-publish)
  plan     show which commits replay and in which order (--explain for why)
  replay   replay without stopping (--sync <merge> replays a past sync and compares)
  audit    check the carries that landed after a past sync for lost upstream lines
  verify   rerun every check against the saved local session
  report   show the saved local session

Every command accepts --json for one versioned report object on stdout.

Exit codes
  0  ready or up to date
  1  the command could not run
  2  a carry needs a resolver
  3  a check needs review
  sync returns 2 and 3 only with --exit-code. report exits 0 once it
  shows a session.

Examples
  rebasebot sync --onto refs/remotes/upstream/main --no-publish
  rebasebot plan --onto upstream/main --explain
  rebasebot audit --sync <synthetic-merge> --json
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet("rebasebot "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print one JSON report on stdout")
	var onto, syncRev, landed, stateDir *string
	var noPublish, exitCode, explain, force *bool
	examples := map[string]string{
		"sync":   "  rebasebot sync --onto refs/remotes/upstream/main --no-publish\n  rebasebot sync --onto <sha> --no-publish --exit-code --json > report.json\n  rebasebot sync --force-rebase --onto <release-sha> --no-publish",
		"plan":   "  rebasebot plan --onto upstream/main --explain",
		"replay": "  rebasebot replay --onto upstream/main\n  rebasebot replay --sync <synthetic-merge> --json",
		"audit":  "  rebasebot audit --sync <synthetic-merge>\n  rebasebot audit --sync <synthetic-merge> --landed <pr-head> --json",
		"verify": "  rebasebot verify\n  rebasebot verify --state-dir .git/rebasebot/<id> --json",
		"report": "  rebasebot report\n  rebasebot report --json",
	}
	ex, ok := examples[cmd]
	if !ok {
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return 1
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage of rebasebot %s:\n", cmd)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nExamples\n%s\n", ex)
	}
	switch cmd {
	case "sync":
		onto = fs.String("onto", "", "upstream commit or ref to replay onto (required)")
		noPublish = fs.Bool("no-publish", false, "keep the result local (required: this build cannot publish)")
		exitCode = fs.Bool("exit-code", false, "exit 2 when a resolver is needed and 3 when verification fails")
		force = fs.Bool("force-rebase", false, "replay even when the destination already contains --onto")
	case "plan":
		onto = fs.String("onto", "", "upstream commit or ref to plan onto (required)")
		explain = fs.Bool("explain", false, "show why each commit is a carry and how it is ordered")
	case "replay":
		onto = fs.String("onto", "", "upstream commit or ref to replay onto")
		syncRev = fs.String("sync", "", "replay a past synthetic sync merge and compare with what landed")
		landed = fs.String("landed", "", "with --sync: the head of the PR that landed the sync, when no branch shows it")
	case "audit":
		syncRev = fs.String("sync", "", "the past synthetic sync merge to audit (required)")
		landed = fs.String("landed", "", "the head of the PR that landed the sync, when no branch shows it")
	case "verify", "report":
		stateDir = fs.String("state-dir", "", "session directory (default: the only saved session, or the only one whose destination is HEAD)")
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 1
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}

	var r *report.Report
	codes := true
	switch cmd {
	case "sync":
		if !*noPublish {
			return fail(stdout, stderr, cmd, *asJSON, errors.New("this build cannot publish; rerun with --no-publish to keep the result local"))
		}
		codes = *exitCode
		r, err = engine.Sync(dir, *onto, "sync", *force)
	case "plan":
		r, err = engine.Plan(dir, *onto)
	case "replay":
		switch {
		case *syncRev != "" && *onto != "":
			err = errors.New("use either --onto or --sync, not both")
		case *syncRev != "":
			r, err = engine.ReplaySync(dir, *syncRev, *landed)
		default:
			r, err = engine.Sync(dir, *onto, "replay", false)
		}
	case "audit":
		if *syncRev == "" {
			err = errors.New("--sync <synthetic-merge> is required")
		} else {
			r, err = engine.Audit(dir, *syncRev, *landed)
		}
	case "verify":
		r, err = engine.Verify(dir, *stateDir)
	case "report":
		codes = false
		r, err = engine.LoadReport(dir, *stateDir)
	}
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return fail(stdout, stderr, cmd, false, err)
		}
	} else {
		report.WriteText(stdout, r, explain != nil && *explain)
	}
	if !codes {
		return 0
	}
	return r.Outcome.ExitCode()
}

// fail reports an operational error. With --json, stdout still carries one
// report object with outcome error.
func fail(stdout, stderr io.Writer, cmd string, asJSON bool, err error) int {
	out := map[string]any{"version": report.Version, "command": cmd, "outcome": report.Error, "reason": err.Error()}
	var amb *engine.AmbiguousError
	if errors.As(err, &amb) {
		out["next_actions"] = amb.Choices
	}
	if asJSON {
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(stdout, string(b))
	}
	fmt.Fprintf(stderr, "rebasebot %s: %v\n", cmd, err)
	if amb != nil {
		for _, a := range amb.Choices {
			fmt.Fprintf(stderr, "  %s\n      %s\n", a.Command, a.Description)
		}
	}
	return 1
}
