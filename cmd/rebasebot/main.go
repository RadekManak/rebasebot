// Command rebasebot keeps a downstream fork equal to upstream plus its
// carries. It plans, replays and verifies a sync locally, audits past
// syncs, and publishes to GitHub or to a local bare repository and its
// local forge.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/engine"
	"github.com/openshift-eng/rebasebot/internal/forge/github"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/version"
)

const usage = `rebasebot keeps a fork equal to upstream plus its carries.
It publishes to GitHub or to a local bare repository and its local forge.
Use trusted inputs. Sync, repair and verify can run the destination's
verify, regenerate and refresh commands with your permissions in a
temporary checkout.

Run a sync
  sync      replay the current branch's carries onto upstream and verify, then
            publish with --to <remote>/<branch> or keep it local with --no-publish
            (upstream is --onto, else what .rebasebot.yaml's onto: selects:
            latest-branch:<glob>, latest-tag:<glob> or a ref)
            (--notify <command> gets the full JSON report on stdin, even after an error)
            (an open PR with a pr.pause-labels label stays as it is; --ignore-pause)

Repair it, one carry at a time
  status    show saved progress, local edits and the next safe command (--all lists sessions)
  next      open the next carry that needs work in a repair worktree
            (--edit opens conflicted files in your editor; --mergetool runs git mergetool)
  show      inspect a carry, its original diff, checks and decisions
  continue  save the repair worktree as the resolution and recheck what follows
  edit      open any carry, even a clean one, in a repair worktree
            (--edit or --mergetool opens it directly; --fold-in <commit> applies a reviewer's fix)
  drop      preview, omit or restore (--undo) a carry in this sync only
  accept    record a reason for accepting specific flags
  arrange   reorder, squash, fixup and reword the commits the session writes
            (opens a todo in your editor; --file applies one; --reset undoes it)
  publish   push the session with a lease and update its PR and rebasebot check
  resume    rebuild the session of a published PR or branch in any checkout (--dest/--onto <new>)

Onboard
  init      write a commented skeleton .rebasebot.yaml; infers nothing (--upstream, --onto)

Inspect
  plan      show which commits replay and in which order (--explain for why)
  replay    replay every carry (--stop-at conflicts|all|<carry> opens one to step through;
            --sync <merge> redoes a past sync and compares it with what landed)
  audit     find past syncs in the branch and check what each one lost or
            brought back (--sync <merge> checks one sync of either strategy)
  verify    rerun every check against the saved local session
            (--regenerate reruns regenerate and diffs its output;
            --pr <url> checks a PR's head against its published session and posts its check)
  report    show the saved local session
  push      push the branch, session refs and review notes without the PR
            (--shape linear omits the synthetic merge)
  pr        open or update the PR and its rebasebot check from the saved session;
            the branch must already be pushed

GitHub credentials come only from the job, never from the repository:
GITHUB_TOKEN or GH_TOKEN, a GitHub App (--github-app-id and --github-app-key,
or REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY), or gh auth login.
They reach git only through the environment of each fetch and push, and
repository commands never see them. GitHub Enterprise hosts other than
*.ghe.com need GH_HOST; REBASEBOT_GITHUB_API_URL overrides the API URL.

Every command accepts --json for one compact, versioned report object on
stdout: the outcome, counts, open checks, session, repair, focus and next
actions. Add --full for the whole report with the plan, every result,
check and decision.
sync and resume bind the worktree they run in to their session; repair
commands accept --state-dir for another session. Repair worktrees live
under .rebasebot/wt/ in the main checkout, which stays unchanged.
Nothing leaves the checkout until sync --to, publish or push.

Exit codes
  0  ready, up to date, or paused by a pause label
  1  the command could not run
  2  a carry needs a resolver
  3  a check needs review
  sync returns 2 and 3 only with --exit-code. status, show, next, edit
  and previews exit 0 once they show a session. continue, drop, accept
  and arrange return the session's outcome code. replay --stop-at returns 2
  while the replay is stopped at a carry. publish, push, pr and resume exit
  0 once they did their work; a stale lease exits 1. verify --pr returns
  the PR's outcome code.

Examples
  rebasebot init --upstream https://github.com/org/repo --onto refs/remotes/upstream/main
  rebasebot sync --onto refs/remotes/upstream/main --no-publish
  rebasebot sync --onto refs/remotes/upstream/main --to origin/rebase-main
  rebasebot resume https://github.com/org/repo/pull/123
  rebasebot status --all
  rebasebot next
  rebasebot next --edit
  rebasebot next --mergetool
  rebasebot continue
  rebasebot drop --reason "Upstream now handles this case"
  rebasebot arrange
  rebasebot publish --dry-run
  rebasebot verify --pr https://github.com/org/repo/pull/123 --dry-run
  rebasebot edit <carry> --fold-in <commit> --dry-run
  rebasebot plan --onto upstream/main --explain
  rebasebot replay --onto upstream/main --stop-at conflicts
  rebasebot audit --onto upstream/main
  rebasebot audit --sync <merge> --json
  rebasebot report --json --full > report.json

rebasebot help <command> shows a command's flags and examples;
rebasebot help --all shows them for every command. rebasebot version
shows the release, commit and Go version it was built from.
`

var examples = map[string]string{
	"sync":     "  rebasebot sync --onto refs/remotes/upstream/main --no-publish\n  rebasebot sync --to rebase/main --json > report.json\n  rebasebot sync --to rebase/main --json --notify 'rebasebot-notify-slack --webhook-file /secrets/slack' > report.json\n  rebasebot sync --onto <sha> --no-publish --exit-code --json > report.json\n  rebasebot sync --force-rebase --onto <release-sha> --no-publish\n  rebasebot sync --onto refs/remotes/upstream/main --to origin/rebase-main --json\n  rebasebot sync --onto refs/remotes/upstream/main --to origin/rebase-main --dry-run\n  rebasebot sync --onto refs/remotes/upstream/main --to rebase/main --ignore-pause\n  rebasebot sync --onto <sha> --to rebase/main --github-app-id 12345 --github-app-key /secrets/app.pem --json",
	"plan":     "  rebasebot plan --onto upstream/main --explain\n  rebasebot plan",
	"replay":   "  rebasebot replay --onto upstream/main\n  rebasebot replay --onto upstream/main --stop-at conflicts\n  rebasebot replay --onto upstream/main --stop-at all\n  rebasebot replay --onto upstream/main --stop-at <carry>\n  rebasebot replay --sync <merge> --json\n  rebasebot replay --sync <merge> --onto upstream/main",
	"audit":    "  rebasebot audit\n  rebasebot audit --onto upstream/main --json\n  rebasebot audit --onto upstream/main --replays all\n  rebasebot audit --sync <merge>\n  rebasebot audit --sync <merge> --onto upstream/main\n  rebasebot audit --sync <merge> --landed <last-commit> --json",
	"verify":   "  rebasebot verify\n  rebasebot verify --regenerate\n  rebasebot verify --state-dir .git/rebasebot/<id> --json\n  rebasebot verify --pr https://github.com/org/repo/pull/123 --dry-run\n  rebasebot verify --pr local:///srv/fork.git/pull/1 --json",
	"report":   "  rebasebot report\n  rebasebot report --json\n  rebasebot report --json --full",
	"status":   "  rebasebot status\n  rebasebot status --json\n  rebasebot status --all",
	"next":     "  rebasebot next\n  rebasebot next --edit\n  rebasebot next --mergetool\n  rebasebot next --mergetool --tool=vimdiff\n  rebasebot next <carry>\n  rebasebot next --reset",
	"edit":     "  rebasebot edit <carry>\n  rebasebot edit <carry> --edit\n  rebasebot edit <carry> --mergetool\n  rebasebot edit <carry> --fold-in <commit> --dry-run\n  rebasebot edit <carry> --fold-in <commit>",
	"show":     "  rebasebot show\n  rebasebot show <carry> --json",
	"continue": "  rebasebot continue\n  rebasebot continue --allow-unchanged",
	"drop":     "  rebasebot drop\n  rebasebot drop <carry> --reason \"Upstream now handles this case\"\n  rebasebot drop --undo <carry>",
	"arrange":  "  rebasebot arrange\n  rebasebot arrange --print > todo\n  rebasebot arrange --file todo --dry-run\n  rebasebot arrange --file todo\n  rebasebot arrange --file - < todo\n  rebasebot arrange --reset --dry-run\n  rebasebot arrange --reset",
	"init":     "  rebasebot init\n  rebasebot init --upstream https://github.com/org/repo --onto refs/remotes/upstream/main --dry-run\n  rebasebot init --force",
	"accept":   "  rebasebot accept --check upstream-preserved --reason \"explain why\"\n  rebasebot accept --flag f12 --flag f13 --dry-run",
	"publish":  "  rebasebot publish --dry-run\n  rebasebot publish\n  rebasebot publish --to origin/rebase-main --json",
	"resume":   "  rebasebot resume https://github.com/org/repo/pull/123\n  rebasebot resume https://github.com/org/repo/pull/123 --onto refs/remotes/upstream/main --json\n  rebasebot resume https://github.com/org/repo/pull/123 --dest origin/main\n  rebasebot resume origin/rebase-main\n  rebasebot resume local:///srv/fork.git/pull/1",
	"push":     "  rebasebot push --to origin/rebase-main --dry-run\n  rebasebot push --to origin/rebase-main --shape linear",
	"pr":       "  rebasebot push --to origin/rebase-main && rebasebot pr --dry-run\n  rebasebot pr\n  rebasebot pr --to origin/rebase-main --base main --json",
}

// exitNotes says what each command's exit code means, for help <cmd>.
var exitNotes = map[string]string{
	"sync":     "0 unless --exit-code is set (then 2 resolver needed, 3 check needs review), 1 on error.",
	"status":   "0 once it prints the session, 1 on error.",
	"next":     "0 once it opens or prints the session, 1 on error.",
	"show":     "0 once it prints the session, 1 on error.",
	"continue": "returns the session outcome code: 0 ready, 1 command error, 2 resolver needed, 3 check needs review. Exit 2 or 3 means the command succeeded and the session still needs work.",
	"edit":     "0 once it opens the carry or previews --fold-in, 1 on error.",
	"drop":     "with --reason or --undo, returns the session outcome code: 0 ready, 1 command error, 2 resolver needed, 3 check needs review. Exit 2 or 3 means the command succeeded and the session still needs work. A preview exits 0.",
	"accept":   "with --reason, returns the session outcome code: 0 ready, 1 command error, 2 resolver needed, 3 check needs review. Exit 2 or 3 means the command succeeded and the session still needs work. A preview exits 0.",
	"arrange":  "returns the session outcome code: 0 ready, 1 command error, 2 resolver needed, 3 check needs review. Exit 2 or 3 means the command succeeded and the session still needs work. --print and --dry-run exit 0.",
	"publish":  "0 once it finished, 1 on error or stale lease.",
	"resume":   "0 once it finished, 1 on error.",
	"init":     "0 once it writes or previews the policy, 1 on error.",
	"plan":     "returns the planned outcome code: 0 ready or up to date, 1 error, 2 a carry would need a resolver, 3 a check would need review.",
	"replay":   "returns the replay's outcome code: 0 ready or up to date, 1 error, 2 resolver needed or stopped at a carry with --stop-at, 3 check needs review.",
	"audit":    "returns the audit's outcome code: 0 ready, 1 error, 2 resolver needed, 3 check needs review. Without --sync, 3 means a sync it checked has findings or cannot be audited.",
	"verify":   "returns the session or PR outcome code: 0 ready, 1 error, 2 resolver needed, 3 check needs review.",
	"report":   "0 once it prints the session, 1 on error.",
	"push":     "0 once it finished, 1 on error or stale lease.",
	"pr":       "0 once it finished, 1 on error.",
}

// commands lists every command in the order help --all shows them.
var commands = []string{"sync", "status", "next", "show", "continue", "edit", "drop", "accept", "arrange", "publish", "resume", "init", "plan", "replay", "audit", "verify", "report", "push", "pr"}

func main() {
	// Git exports these to an alias, a hook or rebase --exec, and a Git
	// command with another directory would still use the caller's repository
	// and index. The current directory names the repository.
	for _, v := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"} {
		os.Unsetenv(v)
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if args[0] == "help" {
		return help(args[1:], stdout, stderr)
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Fprint(stdout, version.Text("rebasebot"))
		return 0
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet("rebasebot "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON, full := jsonFlags(fs)
	colorMode := fs.String("color", "auto", colorUsage)
	var onto, syncRev, replays, landed, stateDir, reason, check, upstream, stopAt, foldIn, to, base, shape, dest, forgeDir, tool, file, appID, appKey, prURL *string
	var noPublish, exitCode, explain, force, reset, allowUnchanged, undo, dryRun, all, regenerate, edit, mergetool, printTodo, ignorePause *bool
	var exclude, flagIDs listFlag
	var notifyCmds notifyFlag
	ex, ok := examples[cmd]
	if !ok {
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return 1
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage of rebasebot %s:\n", cmd)
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nExamples\n%s\n", ex)
		fmt.Fprintf(stderr, "\nExit codes\n  %s\n", exitNotes[cmd])
	}
	switch cmd {
	case "sync":
		onto = fs.String("onto", "", "upstream commit or ref to replay onto (default: what the destination's onto: selects; --force-rebase needs it)")
		noPublish = fs.Bool("no-publish", false, "keep the result local; publish later with rebasebot publish --to <remote>/<branch>")
		to = fs.String("to", "", "publish the verified result to <remote>/<branch> and open or update its PR; a branch that holds resolver work is left alone")
		base = fs.String("base", "", "with --to: the branch the PR targets (default: the local branch at the destination)")
		forgeDir = fs.String("forge-dir", "", "with --to: the local forge's directory (default: rebasebot-forge inside the bare repository)")
		dryRun = fs.Bool("dry-run", false, "with --to: show what would be published; save no session and touch no remote, forge or ref")
		ignorePause = fs.Bool("ignore-pause", false, "with --to: update an open PR even when it carries one of the policy's pr.pause-labels")
		appID, appKey = githubAppFlags(fs)
		exitCode = fs.Bool("exit-code", false, "exit 2 when a resolver is needed and 3 when verification fails")
		force = fs.Bool("force-rebase", false, "replay even when the destination already contains --onto")
		fs.Var(&exclude, "exclude-commits", "omit these carries from this sync, by SHA or prefix (repeat or separate with commas; needs --reason)")
		reason = fs.String("reason", "", "why --exclude-commits omits them")
		fs.Var(&notifyCmds, "notify", "after the sync, even one that fails, run this shell command with the full JSON report on stdin (repeat for more; REBASEBOT_NOTIFY_TIMEOUT bounds each, default 30s; a failure is a warning; --dry-run sends none)")
	case "plan":
		onto = fs.String("onto", "", "upstream commit or ref to plan onto (default: what the destination's onto: selects)")
		explain = fs.Bool("explain", false, "show why each commit is a carry and how it is ordered")
	case "replay":
		onto = fs.String("onto", "", "upstream commit or ref to replay onto (default: what the destination's onto: selects); with --sync, the upstream branch that tells the merge's destination parent from its upstream one")
		syncRev = fs.String("sync", "", "redo a past sync from the parents of its sync merge and compare with what landed; runs no repository command or merge driver")
		landed = fs.String("landed", "", "with --sync: the sync's last commit, such as its PR's head, when no branch shows it")
		stopAt = fs.String("stop-at", "", "stop at the first conflict (conflicts), at every carry in turn (all), or at one carry by SHA or prefix, and open it in a repair worktree; continue goes on to the next stop")
		fs.Var(&exclude, "exclude-commits", "omit these carries from this replay, by SHA or prefix (repeat or separate with commas; needs --reason)")
		reason = fs.String("reason", "", "why --exclude-commits omits them")
	case "audit":
		onto = fs.String("onto", "", "upstream branch whose history tells a sync from another merge, and the destination parent from the upstream one (default: what the onto: of HEAD's policy selects)")
		syncRev = fs.String("sync", "", "audit only this past sync merge, of either strategy (default: the syncs in the history of HEAD)")
		replays = fs.String("replays", "", "without --sync: check this many of the newest replay syncs, or all; each takes longer than a merge sync, and every merge sync is checked (default 3)")
		landed = fs.String("landed", "", "with --sync: the sync's last commit, such as its PR's head, when no branch shows it or the merge was pushed straight to the branch")
	case "init":
		upstream = fs.String("upstream", "", "write this upstream repository URL instead of a commented placeholder")
		onto = fs.String("onto", "", "write this upstream ref or commit to replay onto instead of a commented placeholder")
		force = fs.Bool("force", false, "replace an existing .rebasebot.yaml")
		dryRun = fs.Bool("dry-run", false, "print the skeleton without writing it")
	}
	if cmd != "sync" && cmd != "plan" && cmd != "replay" && cmd != "audit" && cmd != "init" && cmd != "resume" {
		stateDir = fs.String("state-dir", "", "session directory (default: the only saved session, the one whose repair worktree you are in, the one sync or resume bound this worktree to, or the only one whose destination is HEAD)")
	}
	switch cmd {
	case "status":
		all = fs.Bool("all", false, "list every saved session with the --state-dir commands that continue it")
	case "next", "edit":
		reset = fs.Bool("reset", false, "save the open repair worktree to a backup ref, then reopen the carry from the session")
		edit = fs.Bool("edit", false, "then open the conflicted or flagged files in $VISUAL, $EDITOR or Git's editor, and show the status once it exits")
		mergetool = fs.Bool("mergetool", false, "then launch git mergetool on the unmerged conflicts in the repair worktree, and show the status once it exits")
		tool = fs.String("tool", "", "with --mergetool: use this merge tool (passed as git mergetool --tool=<name>)")
		if cmd == "edit" {
			foldIn = fs.String("fold-in", "", "apply this commit's change to the carry in its repair worktree, uncommitted; continue saves and verifies it")
			dryRun = fs.Bool("dry-run", false, "with --fold-in: say whether the change applies cleanly, and change nothing")
		}
	case "verify":
		regenerate = fs.Bool("regenerate", false, "also rerun regenerate from the saved pre-generation commit in a fresh checkout and fail with the diff if the result differs")
		prURL = fs.String("pr", "", "check this open PR's current head against its published session, in any checkout, and post its rebasebot check; no local session changes")
		forgeDir = fs.String("forge-dir", "", "with --pr: the local forge's directory (default: rebasebot-forge inside the bare repository)")
		dryRun = fs.Bool("dry-run", false, "with --pr: rerun the checks and post nothing")
		appID, appKey = githubAppFlags(fs)
	case "continue":
		allowUnchanged = fs.Bool("allow-unchanged", false, "keep the files as next left them on purpose; markers, conflicts and intent are still checked")
	case "drop":
		reason = fs.String("reason", "", "why this carry leaves the sync; without it, drop only previews")
		undo = fs.Bool("undo", false, "restore a dropped carry to its place")
		dryRun = fs.Bool("dry-run", false, "preview only, even with --reason")
	case "accept":
		check = fs.String("check", "", "accept the one open flag of this check on the carry")
		fs.Var(&flagIDs, "flag", "accept the flag with this ID (repeat for related flags)")
		reason = fs.String("reason", "", "why the flagged change is right; without it, accept only previews")
		dryRun = fs.Bool("dry-run", false, "preview only, even with --reason")
	case "arrange":
		file = fs.String("file", "", "apply this todo instead of opening one in your editor (- reads stdin)")
		printTodo = fs.Bool("print", false, "print the arrangement in effect, or plan order, as a todo; change nothing")
		reset = fs.Bool("reset", false, "undo the active arrangement and write the carries in plan order")
		dryRun = fs.Bool("dry-run", false, "replay and verify the todo or --reset, and change nothing")
	case "publish", "push", "pr", "resume":
		forgeDir = fs.String("forge-dir", "", "the local forge's directory (default: rebasebot-forge inside the bare repository)")
		appID, appKey = githubAppFlags(fs)
		switch cmd {
		case "pr":
			to = fs.String("to", "", "<remote>/<branch> that already holds the session, as push left it (default: the target resume or the last push remembered)")
			dryRun = fs.Bool("dry-run", false, "show what would change on the PR and its check; touch neither the forge nor the session")
			shape = new(string)
		case "resume":
			onto = fs.String("onto", "", "replay the PR onto this newer upstream commit or ref and recheck its decisions")
			dest = fs.String("dest", "", "move the PR onto a newer destination commit and carry forward its decisions")
		default:
			to = fs.String("to", "", "<remote>/<branch> to push to (default: the target resume or the last publish remembered)")
			dryRun = fs.Bool("dry-run", false, "show what would be pushed and changed on the PR; touch neither the remote, the forge nor the session")
			shape = fs.String("shape", "", "synthetic (default) keeps the merge of dest and upstream under the carries; linear omits it")
		}
		if cmd != "resume" {
			base = fs.String("base", "", "the branch the PR targets (default: the remembered one, or the local branch at the destination)")
		}
	}
	// Flags may follow a carry argument, as in drop <carry> --reason x.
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
	if len(notifyCmds) > 0 && *dryRun {
		fmt.Fprintf(stderr, "rebasebot sync: --dry-run sends no notifications; skipping %s\n", report.Plural(len(notifyCmds), "notify command", "notify commands"))
		notifyCmds = nil
	}
	var r *report.Report
	var err error
	if len(notifyCmds) > 0 {
		// After the report is out, whatever the outcome. Every return below
		// that a sync can reach sets err.
		defer func() { notify(notifyCmds, cmd, r, err, stderr) }()
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if *full && !*asJSON {
		err = errFullNeedsJSON
		return fail(stdout, stderr, cmd, false, err)
	}
	color, err := colorOn(*colorMode, *asJSON, stdout)
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	if cmd == "resume" && len(pos) != 1 {
		fmt.Fprintln(stderr, "resume needs the PR URL, as in rebasebot resume https://github.com/org/repo/pull/123, or <remote>/<branch> when no PR is open")
		fs.Usage()
		return 1
	}
	takes := map[string]bool{"next": true, "edit": true, "show": true, "drop": true, "accept": true, "resume": true}
	if len(pos) > 1 || len(pos) == 1 && !takes[cmd] {
		err = fmt.Errorf("unexpected argument %q", pos[len(pos)-1])
		fmt.Fprintln(stderr, err)
		fs.Usage()
		return 1
	}
	carry := ""
	if len(pos) == 1 {
		carry = pos[0]
	}
	switch {
	case edit != nil && *edit && mergetool != nil && *mergetool:
		return fail(stdout, stderr, cmd, *asJSON, errors.New("use either --edit or --mergetool, not both"))
	case tool != nil && *tool != "" && (mergetool == nil || !*mergetool):
		return fail(stdout, stderr, cmd, *asJSON, errors.New("--tool applies only with --mergetool"))
	case edit != nil && *edit && *asJSON:
		return fail(stdout, stderr, cmd, true, errors.New("--edit opens an interactive editor and cannot be combined with --json"))
	case mergetool != nil && *mergetool && *asJSON:
		return fail(stdout, stderr, cmd, true, errors.New("--mergetool opens an interactive merge tool and cannot be combined with --json"))
	case edit != nil && *edit && dryRun != nil && *dryRun:
		return fail(stdout, stderr, cmd, false, errors.New("--edit opens the repair worktree; --dry-run changes nothing, so there is nothing to edit"))
	case mergetool != nil && *mergetool && dryRun != nil && *dryRun:
		return fail(stdout, stderr, cmd, false, errors.New("--mergetool opens the repair worktree; --dry-run changes nothing, so there is nothing to merge"))
	}
	if cmd == "edit" && carry == "" {
		fmt.Fprintln(stderr, "edit needs the carry to open, as in rebasebot edit <sha>")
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
	if cmd == "init" {
		res, err := engine.Init(dir, engine.InitOptions{Upstream: *upstream, Onto: *onto, Force: *force, DryRun: *dryRun})
		if err != nil {
			return fail(stdout, stderr, cmd, *asJSON, err)
		}
		return emit(stdout, stderr, cmd, *asJSON, res, func(w io.Writer) { report.WriteInit(w, res, textOptions(dir, nil, color)) })
	}
	if all != nil && *all {
		if *stateDir != "" {
			return fail(stdout, stderr, cmd, *asJSON, errors.New("use either --all or --state-dir, not both"))
		}
		l, err := engine.StatusAll(dir)
		if err != nil {
			return fail(stdout, stderr, cmd, *asJSON, err)
		}
		return emit(stdout, stderr, cmd, *asJSON, l, func(w io.Writer) { report.WriteListing(w, l, textOptions(dir, nil, color)) })
	}

	if cmd == "audit" && *syncRev == "" {
		if *landed != "" {
			return fail(stdout, stderr, cmd, *asJSON, errors.New("--landed names the last commit of one sync; use it with --sync <merge>"))
		}
		n, err := replaysLimit(*replays)
		if err != nil {
			return fail(stdout, stderr, cmd, *asJSON, err)
		}
		h, err := engine.AuditHistory(dir, *onto, n)
		if err != nil {
			return fail(stdout, stderr, cmd, *asJSON, err)
		}
		if code := emit(stdout, stderr, cmd, *asJSON, h, func(w io.Writer) { report.WriteHistory(w, h, textOptions(dir, nil, color)) }); code != 0 {
			return code
		}
		return h.Outcome.ExitCode()
	}

	if replays != nil && *replays != "" {
		return fail(stdout, stderr, cmd, *asJSON, errors.New("--replays limits an audit of the branch's history; --sync already names the one sync to check"))
	}

	codes := true
	switch cmd {
	case "arrange":
		if given["file"] && strings.TrimSpace(*file) == "" {
			return fail(stdout, stderr, cmd, *asJSON, errors.New("--file needs a path, or - for stdin; nothing changed"))
		}
		f := arrangeFlags{stateDir: *stateDir, file: *file, print: *printTodo, reset: *reset, dry: *dryRun}
		if err := arrangeFlagsErr(f, *asJSON); err != nil {
			return fail(stdout, stderr, cmd, *asJSON, err)
		}
		codes = !*dryRun
		if r, err = arrange(dir, f, stdout, stderr); err == nil && r == nil {
			return 0
		}
	case "sync":
		o := engine.SyncOptions{Force: *force, Exclude: exclude, Reason: *reason}
		switch {
		case *noPublish && *to != "":
			err = errors.New("use either --to to publish or --no-publish to keep the result local, not both")
		case *noPublish && *dryRun:
			err = errors.New("--dry-run previews publication with --to; --no-publish already publishes nothing")
		case *noPublish && *ignorePause:
			err = errors.New("--ignore-pause lets --to update a paused PR; --no-publish already publishes nothing")
		case *to == "" && (*base != "" || *forgeDir != "" || *dryRun || *ignorePause || *appID != "" || *appKey != ""):
			err = errors.New("--base, --forge-dir, --dry-run, --ignore-pause, --github-app-id and --github-app-key apply only with --to <remote>/<branch>")
		case *to != "":
			o.Publish = &engine.PublishOptions{To: *to, Base: *base, ForgeDir: *forgeDir, DryRun: *dryRun, IgnorePause: *ignorePause,
				GitHub: github.Credentials{AppID: *appID, AppKey: *appKey}}
		case !*noPublish:
			err = errors.New("say where to publish with --to <remote>/<branch>, or keep the result local with --no-publish")
		}
		codes = *exitCode
		if err == nil {
			r, err = engine.Sync(dir, *onto, "sync", o)
		}
	case "plan":
		r, err = engine.Plan(dir, *onto)
	case "replay":
		switch {
		case *syncRev != "" && *stopAt != "":
			err = errors.New("--stop-at steps through a replay --onto; replay --sync compares a past sync and does not stop")
		case *syncRev != "":
			r, err = engine.ReplaySync(dir, engine.PastOptions{Sync: *syncRev, Landed: *landed, Onto: *onto})
		default:
			r, err = engine.Sync(dir, *onto, "replay", engine.SyncOptions{Exclude: exclude, Reason: *reason, StopAt: strings.TrimSpace(*stopAt)})
		}
	case "audit":
		r, err = engine.Audit(dir, engine.PastOptions{Sync: *syncRev, Landed: *landed, Onto: *onto})
	case "verify":
		switch {
		case *prURL != "" && *stateDir != "":
			err = errors.New("--pr verifies a PR from its published session; --state-dir names a local session; use one, not both")
		case *prURL != "":
			r, err = engine.VerifyPR(dir, *prURL, engine.VerifyPROptions{ForgeDir: *forgeDir, DryRun: *dryRun, Regenerate: *regenerate,
				GitHub: github.Credentials{AppID: *appID, AppKey: *appKey}})
		case *forgeDir != "" || *dryRun || *appID != "" || *appKey != "":
			err = errors.New("--forge-dir, --dry-run, --github-app-id and --github-app-key apply only with --pr <url>")
		default:
			r, err = engine.Verify(dir, *stateDir, *regenerate)
		}
	case "report":
		codes = false
		r, err = engine.LoadReport(dir, *stateDir)
	case "status":
		codes = false
		r, err = engine.Status(dir, *stateDir)
	case "show":
		codes = false
		r, err = engine.Show(dir, *stateDir, carry)
	case "edit":
		codes = false
		switch {
		case given["fold-in"] && strings.TrimSpace(*foldIn) == "":
			err = errors.New("--fold-in needs a commit; nothing changed")
		case given["fold-in"]:
			r, err = engine.FoldIn(dir, *stateDir, carry, *foldIn, *reset, *dryRun)
		case *dryRun:
			err = errors.New("--dry-run previews --fold-in; edit without it only opens the carry, which you can undo with rebasebot next --reset")
		default:
			r, err = engine.Next(dir, *stateDir, carry, *reset, cmd)
		}
	case "next":
		codes = false
		r, err = engine.Next(dir, *stateDir, carry, *reset, cmd)
	case "continue":
		r, err = engine.Continue(dir, *stateDir, *allowUnchanged)
	case "drop":
		codes = (*undo || *reason != "") && !*dryRun
		r, err = engine.Drop(dir, *stateDir, carry, *reason, *undo, *dryRun)
	case "accept":
		codes = *reason != "" && !*dryRun
		r, err = engine.Accept(dir, *stateDir, carry, *check, flagIDs, *reason, *dryRun)
	case "resume":
		codes = false
		r, err = engine.Resume(dir, pos[0], engine.ResumeOptions{Onto: *onto, Dest: *dest, ForgeDir: *forgeDir,
			GitHub: github.Credentials{AppID: *appID, AppKey: *appKey}})
	case "publish", "push", "pr":
		codes = false
		r, err = engine.Publish(dir, *stateDir, engine.PublishOptions{To: *to, Base: *base, Shape: *shape, ForgeDir: *forgeDir, DryRun: *dryRun,
			PushOnly: cmd == "push", PROnly: cmd == "pr", GitHub: github.Credentials{AppID: *appID, AppKey: *appKey}})
	}
	if err != nil {
		return fail(stdout, stderr, cmd, *asJSON, err)
	}
	engine.ScopeActions(dir, r)
	if r.Repair != nil && edit != nil && (*edit || *mergetool) {
		o, code := textOptions(dir, r, color), 0
		if *edit {
			code = editRepair(dir, cmd, r, o, stdout, stderr)
		} else {
			code = mergetoolRepair(dir, cmd, *tool, r, o, stdout, stderr)
		}
		if code != 0 {
			return code
		}
		if r, err = engine.Status(dir, r.Session.Dir); err != nil {
			return fail(stdout, stderr, cmd, false, err)
		}
		engine.ScopeActions(dir, r)
	}
	var v any = r
	if !*full {
		v = report.Compact(r)
	}
	code := emit(stdout, stderr, cmd, *asJSON, v, func(w io.Writer) {
		o := textOptions(dir, r, color)
		o.Explain = explain != nil && *explain
		report.WriteTextWith(w, r, o)
	})
	if code != 0 || !codes {
		return code
	}
	return r.Outcome.ExitCode()
}

// listFlag collects a repeatable flag whose values may also be comma or
// space separated.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error {
	for _, f := range strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ' ' }) {
		*l = append(*l, f)
	}
	return nil
}

// fail reports an operational error. With --json, stdout still carries one
// report object with outcome error.
func fail(stdout, stderr io.Writer, cmd string, asJSON bool, err error) int {
	out := errorReport(cmd, err)
	var amb *engine.AmbiguousError
	errors.As(err, &amb)
	if asJSON {
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Fprintln(stdout, string(b))
	}
	say(stderr, "rebasebot %s: %v\n", cmd, err)
	var pushed *engine.PushedError
	if errors.As(err, &pushed) {
		// Somebody may have pushed since, so this says what the run did.
		line := fmt.Sprintf("This run left %s at %s", pushed.Publish.Target, pushed.Publish.Head)
		if pr := pushed.Publish.PR; pr != nil {
			line += fmt.Sprintf("; its PR is #%d (%s)", pr.Number, pr.URL)
		}
		say(stderr, "  %s\n", line)
	}
	if amb != nil {
		for _, a := range amb.Choices {
			say(stderr, "  %s\n    %s\n", report.Capitalize(report.OneLine(a.Description)), report.CommandLine(a.Command))
		}
	}
	return 1
}

// say writes a message that may hold text from Git, a repository command
// or a remote.
func say(w io.Writer, format string, a ...any) {
	fmt.Fprint(w, report.Printable(fmt.Sprintf(format, a...)))
}

// errorReport is the report object of a command that could not run.
func errorReport(cmd string, err error) map[string]any {
	out := map[string]any{"version": report.Version, "command": cmd, "outcome": report.Error, "reason": err.Error()}
	var amb *engine.AmbiguousError
	if errors.As(err, &amb) {
		out["next_actions"] = amb.Choices
	}
	var pushed *engine.PushedError
	if errors.As(err, &pushed) {
		out["publish"] = pushed.Publish
	}
	return out
}

// replaysLimit reads --replays. A negative limit is none.
func replaysLimit(s string) (int, error) {
	switch s {
	case "":
		return 3, nil
	case "all":
		return -1, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("--replays takes a number of syncs or all, not %q", s)
	}
	return n, nil
}

var errFullNeedsJSON = errors.New("--full requires --json")

// jsonFlags adds --json and --full. --json prints the compact report;
// --full adds the plan, results, checks and decisions.
func jsonFlags(fs *flag.FlagSet) (asJSON, full *bool) {
	asJSON = fs.Bool("json", false, "print a compact JSON report on stdout (add --full for plan, results, checks and decisions)")
	full = fs.Bool("full", false, "with --json: print the full report including plan, results, checks and decisions")
	return asJSON, full
}

// githubAppFlags adds the GitHub App flags. Their defaults stay empty in
// help, so a key in the environment is never printed; the forge reads
// REBASEBOT_GITHUB_APP_ID and REBASEBOT_GITHUB_APP_KEY itself.
func githubAppFlags(fs *flag.FlagSet) (id, key *string) {
	id = fs.String("github-app-id", "", "GitHub App ID to publish as, with --github-app-key (default: REBASEBOT_GITHUB_APP_ID)")
	key = fs.String("github-app-key", "", "the GitHub App's private key: a PEM file path or the PEM itself (default: REBASEBOT_GITHUB_APP_KEY)")
	return id, key
}

// emit prints a result: one JSON object with --json, else its text. It
// returns 0 unless the JSON could not be written.
func emit(stdout, stderr io.Writer, cmd string, asJSON bool, v any, text func(io.Writer)) int {
	if !asJSON {
		text(stdout)
		return 0
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fail(stdout, stderr, cmd, false, err)
	}
	return 0
}

// help prints the overview, one command's flags and examples, or, with
// --all, the overview followed by every command's flags and examples. It
// writes to stdout so it can be paged or piped.
func help(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 0:
		fmt.Fprint(stdout, usage)
		return 0
	case len(args) == 1 && (args[0] == "--all" || args[0] == "-all"):
		fmt.Fprint(stdout, usage)
		for _, c := range commands {
			fmt.Fprintf(stdout, "\n")
			run([]string{c, "-h"}, stdout, stdout)
		}
		return 0
	case len(args) == 1:
		if _, ok := examples[args[0]]; ok {
			return run([]string{args[0], "-h"}, stdout, stdout)
		}
		fmt.Fprintf(stderr, "unknown command %q; rebasebot help lists them\n", args[0])
		return 1
	}
	fmt.Fprintln(stderr, "help takes one command or --all, as in rebasebot help sync")
	return 1
}
