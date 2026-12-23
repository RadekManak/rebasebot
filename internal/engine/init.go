package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// InitOptions are the choices init takes. Upstream and Onto are written
// as given; empty ones stay commented placeholders.
type InitOptions struct {
	Upstream, Onto string
	Force, DryRun  bool
}

// Init writes a commented skeleton policy to the root of the current
// worktree. It infers nothing from the repository, refuses to replace an
// existing file without Force, and touches no other path.
func Init(dir string, o InitOptions) (*report.InitResult, error) {
	g := git.Repo{Dir: dir}
	root, err := g.Out("rev-parse", "--show-toplevel")
	if err != nil || root == "" {
		return nil, fmt.Errorf("init writes %s to the root of a working tree, and %s is not in one", policy.File, dir)
	}
	// A repair worktree is temporary; a policy written there would be lost
	// or stranded when the repair closes.
	if main, err := mainWorktree(g); err == nil {
		wt := resolve(filepath.Join(main, ".rebasebot", "wt"))
		if r := resolve(root); strings.HasPrefix(r, wt+string(filepath.Separator)) {
			again := initCommand(o)
			if o.Force {
				again += " --force"
			}
			if o.DryRun {
				again += " --dry-run"
			}
			return nil, &AmbiguousError{Msg: fmt.Sprintf("%s is a rebasebot repair worktree, and init writes only to the main worktree; nothing changed", root),
				Choices: []report.Action{{Command: "cd " + quote(main) + " && " + again, Description: "run it from the main worktree"}}}
		}
	}
	for _, v := range []struct{ name, val string }{{"--upstream", o.Upstream}, {"--onto", o.Onto}} {
		if strings.IndexFunc(v.val, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("%s must be one line without control characters", v.name)
		}
		if v.val != "" && strings.TrimSpace(v.val) == "" {
			return nil, fmt.Errorf("%s must not be blank", v.name)
		}
	}
	content, err := skeleton(o.Upstream, o.Onto)
	if err != nil {
		return nil, err
	}
	// The skeleton must be a policy this build applies as written.
	if _, err := policy.Parse([]byte(content)); err != nil {
		return nil, fmt.Errorf("the skeleton would not parse, so nothing was written: %w", err)
	}
	path := filepath.Join(root, policy.File)
	res := &report.InitResult{Version: report.Version, Command: "init", Path: path, DryRun: o.DryRun, Content: content, Summary: []string{}, NextActions: []report.Action{}}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case info.IsDir():
		return nil, fmt.Errorf("%s is a directory; init replaces only a file; nothing changed", path)
	case !o.Force:
		again := initCommand(o) + " --force"
		return nil, &AmbiguousError{Msg: fmt.Sprintf("%s already exists; init leaves it unchanged unless you pass --force; nothing changed", path),
			Choices: []report.Action{
				{Command: again + " --dry-run", Description: "preview the skeleton that would replace it"},
				{Command: again, Description: "replace it with the skeleton"},
			}}
	default:
		res.Replaced = true
	}
	verb := "Wrote"
	if res.Replaced {
		verb = "Replaced"
	}
	if o.DryRun {
		res.Summary = append(res.Summary, fmt.Sprintf("Would write %s. Nothing changed.", path))
		if res.Replaced {
			res.Summary[0] = fmt.Sprintf("Would replace %s. Nothing changed.", path)
		}
	} else {
		if res.Replaced {
			err = writeAtomic(path, []byte(content))
		} else {
			err = writeNew(path, []byte(content))
		}
		if err != nil {
			return nil, err
		}
		res.Written = true
		res.Summary = append(res.Summary, fmt.Sprintf("%s %s. Nothing else changed.", verb, path))
	}
	var set []string
	if o.Upstream != "" {
		set = append(set, "upstream "+o.Upstream)
	}
	if o.Onto != "" {
		set = append(set, "onto "+o.Onto)
	}
	if len(set) > 0 {
		res.Summary = append(res.Summary, "It sets "+strings.Join(set, " and ")+". Every other setting is a commented placeholder.")
	} else {
		res.Summary = append(res.Summary, "Every setting is a commented placeholder. Uncomment the ones this fork needs.")
	}
	res.Summary = append(res.Summary, "rebasebot reads the policy from the destination branch's commit, so it applies once you commit it.")
	if o.DryRun {
		a := initCommand(o)
		if res.Replaced {
			a += " --force"
		}
		res.NextActions = append(res.NextActions, report.Action{Command: a, Description: "write it"})
		return res, nil
	}
	onto := "<upstream>"
	if o.Onto != "" {
		onto = quote(o.Onto)
	}
	res.NextActions = append(res.NextActions,
		report.Action{Command: "git -C " + quote(root) + " add -- " + policy.File + " && git -C " + quote(root) + " commit -m 'Add rebasebot policy' -- " + policy.File, Description: "commit it after editing"},
		report.Action{Command: "rebasebot plan --onto " + onto + " --explain", Description: "preview a sync"},
	)
	return res, nil
}

// initCommand repeats init with the caller's values.
func initCommand(o InitOptions) string {
	cmd := "rebasebot init"
	if o.Upstream != "" {
		cmd += " --upstream " + quote(o.Upstream)
	}
	if o.Onto != "" {
		cmd += " --onto " + quote(o.Onto)
	}
	return cmd
}

// skeleton is the commented starter policy. It names only settings this
// build applies.
func skeleton(upstream, onto string) (string, error) {
	setting := func(name, val, placeholder string) (string, error) {
		if val == "" {
			return "# " + name + ": " + placeholder + "\n", nil
		}
		b, err := yaml.Marshal(val)
		if err != nil {
			return "", err
		}
		return name + ": " + string(b), nil
	}
	up, err := setting("upstream", upstream, "https://github.com/<org>/<repo>")
	if err != nil {
		return "", err
	}
	on, err := setting("onto", onto, "refs/remotes/upstream/main")
	if err != nil {
		return "", err
	}
	return `# rebasebot policy for this fork.
#
# rebasebot reads this file from the destination branch's commit, never from
# a working tree, so commit it before the next sync. Unknown settings are
# errors, so nothing here is silently ignored.

# The upstream repository this fork follows.
` + up + `
# What sync, plan and replay replay onto when --onto is omitted: a ref, a
# commit, latest-tag:<glob> or latest-branch:<glob>. --onto overrides it.
` + on + `
# How carries reach the new upstream. replay, the default, replays them one
# by one. merge merges upstream into the destination in one merge commit
# and leaves every downstream commit as it was; it takes no classify, and
# a downstream commit is dropped by reverting it in an ordinary PR.
# strategy: replay

# Commands that must pass on the replayed result before it is ready. Each
# runs in a temporary checkout of the result, with your permissions, and
# can read what you can. Scripts they name are taken from the destination.
# REBASEBOT_ONTO, REBASEBOT_DEST and REBASEBOT_BASE hold the sync's pinned
# commit SHAs when present.
# verify:
#   - make verify
#   - go test ./...

# Commit classification by subject or trailer, first match wins. Unmatched
# commits stay untagged carries. drop carries still replay in the plan
# reproduction check, then are omitted with their diff in the report. An
# upstream-pr carry is omitted the same way once onto's history merges one of
# its PRs, as a squash merge ending in (#N) or a "Merge pull request #N" merge.
# classify:
#   - subject: "^UPSTREAM: <carry>:"
#     as: carry
#   - subject: "^UPSTREAM: <drop>:"
#     as: drop
#   - subject: "^UPSTREAM: ([0-9]+):"
#     as: upstream-pr
#     pr: "$1"
#   - trailer: Upstream-PR
#     as: upstream-pr

# Path rules for conflicted paths, first match wins. Git's unmodified merge
# is always kept for comparison.
# rules:
#   - paths: ["OWNERS", "**/OWNERS"]
#     as: owned
#   - paths: ["Makefile"]
#     as: prefer-fork
#   - paths: [".gitignore"]
#     as: union
#   - paths: ["vendor/**", "**/zz_generated*.go"]
#     as: generated
#   # A merge driver uses Git's protocol: %O, %A and %B are the base,
#   # upstream and carry versions, and it writes the result to %A. It runs
#   # from the destination; exit 1 leaves the conflict.
#   - paths: ["i18n/*.json"]
#     as: driver
#     driver: ./hack/merge-json %O %A %B %P

# Preparation commands, run in this order on the complete replayed result,
# each in a temporary checkout with your permissions. Each nonempty result
# becomes its own trailing commit, and every path it changes must match its
# outputs. A file that .gitignore matches is committed only if outputs names
# it. Listing a file in outputs lets the command change it; the file is
# still checked for lost upstream changes unless a rule above marks it
# generated. Scripts they name are taken from the destination.
# regenerate derives files from the tree. Conflicts on generated paths its
# outputs cover take upstream's version for it to rebuild.
# regenerate:
#   run: go mod tidy && go mod vendor
#   outputs: ["go.mod", "go.sum", "vendor/**"]
# refresh pulls external inputs; it runs on every sync, even when upstream
# has not moved.
# refresh:
#   run: ./hack/update-dependency.sh
#   outputs: ["go.mod", "go.sum"]

# Commit subject templates for commits rebasebot writes. They can use
# .Merge, .Onto and .Dest with .SHA and .Short. regenerate and refresh
# default to "rebasebot: regenerate" and "rebasebot: refresh", which the
# plan drops after your classify entries; a custom subject needs a classify
# entry that tags it drop.
# subjects:
#   recovered: "UPSTREAM: <carry>: changes made in merge {{.Merge.Short}}"
#   regenerate: "UPSTREAM: <drop>: regenerate"
#   refresh: "UPSTREAM: <drop>: refresh"

# Pull request settings. pr.title can use .Onto (.SHA, .Short, .Ref) and
# .Dest (.SHA, .Short, .Branch). Pause labels stop sync --to (unless
# --ignore-pause is passed), while resume and publish always go ahead.
# hold-auto-merge lists what keeps a ready PR from merging on its own:
# kept-commits (the default), resolutions, accepted-findings, dropped-carries.
# pr:
#   title: "Sync upstream {{.Onto.Short}} into {{.Dest.Branch}}"
#   pause-labels: ["hold"]
#   needs-resolver: [draft, labels]
#   needs-resolver-labels: ["needs-resolver"]
#   rebuild-when-dest-moves: true
#   hold-auto-merge: [kept-commits]
`, nil
}

// writeNew creates path with data and fails if it exists, so a file that
// appears meanwhile is never replaced.
func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s appeared while init ran; nothing changed", path)
		}
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}
