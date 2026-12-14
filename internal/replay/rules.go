package replay

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// maxDelta bounds the upstream delta kept for an owned path.
const maxDelta = 16 << 10

// Conflict types a rule may settle. Anything else, such as a rename,
// directory or submodule conflict, stays for a resolver.
var (
	textTypes  = []string{"CONFLICT (contents)", "CONFLICT (add/add)"}
	ownedTypes = append(slices.Clone(textTypes), "CONFLICT (modify/delete)", "CONFLICT (binary)")
)

// settle applies the policy's first matching rule to each conflicted path.
// It returns the settled tree and true only when every conflicted path is
// settled; otherwise Git's tree stays, so the carry's changes are kept for
// repair. Either way it records each rule it matched.
func settle(g git.Repo, pol policy.Policy, gitTree string, conflicts []report.Conflict) (string, []report.PathRule, bool, error) {
	var records []report.PathRule
	var info bytes.Buffer
	settled := true
	for _, c := range conflicts {
		rule, ok := pol.RuleFor(c.Path)
		if !ok {
			settled = false
			continue
		}
		rec := report.PathRule{Path: c.Path, Rule: rule.As, Line: rule.Line}
		entry, why, err := apply(g, pol, rule.As, c, &rec)
		if err != nil {
			return "", nil, false, err
		}
		if why != "" {
			rec.Evidence = why
			settled = false
		} else {
			rec.Applied = true
			info.WriteString(entry)
		}
		records = append(records, rec)
	}
	if !settled {
		for i := range records {
			if records[i].Applied {
				records[i].Applied = false
				records[i].Evidence = "not applied: other conflicted paths in this carry need a resolver, so Git's merge is kept whole; " + records[i].Evidence
			}
		}
		return gitTree, records, false, nil
	}
	tree, err := writeEntries(g, gitTree, info.Bytes())
	return tree, records, true, err
}

// apply works out one rule's index entry for one conflicted path, or why
// the rule cannot settle it.
func apply(g git.Repo, pol policy.Policy, kind string, c report.Conflict, rec *report.PathRule) (string, string, error) {
	st := map[int]report.Stage{}
	for _, s := range c.Stages {
		st[s.Stage] = s
	}
	if kind == policy.RuleGenerated {
		return generated(pol, c, st, rec)
	}
	allowed := textTypes
	if kind == policy.RuleOwned {
		allowed = ownedTypes
	}
	for _, t := range c.Types {
		if !slices.Contains(allowed, t) {
			return "", fmt.Sprintf("a %s rule cannot settle %s; it needs a resolver", kind, t), nil
		}
	}
	if kind == policy.RuleOwned {
		ours, base := st[2], st[1]
		delta, err := blobDiff(g, base.OID, ours.OID)
		if err != nil {
			return "", "", err
		}
		rec.UpstreamDelta = delta
		fork, ok := st[3]
		if !ok {
			rec.Evidence = "took the carry's version whole, which deletes the path; upstream_delta shows what upstream changed here for review"
			return remove(c.Path, cmp.Or(ours.OID, base.OID)), "", nil
		}
		rec.Evidence = "took the carry's version whole; upstream_delta shows what upstream changed here for review"
		return fmt.Sprintf("%s %s\t%s\x00", fork.Mode, fork.OID, c.Path), "", nil
	}
	ours, okOurs := st[2]
	fork, okFork := st[3]
	base := st[1]
	if !okOurs || !okFork || !regular(ours.Mode) || !regular(fork.Mode) || base.OID != "" && !regular(base.Mode) {
		return "", fmt.Sprintf("a %s rule merges two regular files, and this conflict has another shape", kind), nil
	}
	mode := ours.Mode
	switch {
	case ours.Mode == fork.Mode, fork.Mode == base.Mode:
	case ours.Mode == base.Mode:
		mode = fork.Mode
	case kind == policy.RulePreferFork:
		mode = fork.Mode
	default:
		return "", "both sides changed the file mode differently", nil
	}
	baseOID := base.OID
	if baseOID == "" {
		empty, err := g.Run([]byte{}, []string{"hash-object", "-w", "-t", "blob", "--stdin"})
		if err != nil {
			return "", "", err
		}
		baseOID = strings.TrimSpace(string(empty))
	}
	flag, what := "--theirs", "resolved colliding hunks toward the carry with git merge-file --theirs"
	if kind == policy.RuleUnion {
		flag, what = "--union", "kept both sides' lines with git merge-file --union"
	}
	out, err := g.Run(nil, []string{"merge-file", "--object-id", flag, ours.OID, baseOID, fork.OID})
	if err != nil {
		if git.ExitCode(err) >= 0 {
			return "", "git merge-file cannot merge it: " + strings.TrimSpace(err.Error()), nil
		}
		return "", "", err
	}
	rec.Evidence = what + "; the result is checked like any other resolution"
	return fmt.Sprintf("%s %s\t%s\x00", mode, strings.TrimSpace(string(out)), c.Path), "", nil
}

// generated hands a generated path to regenerate: it takes upstream's
// entry, which regenerate rebuilds after replay, when regenerate's outputs
// cover the path. Otherwise the carry's change stays in the conflict.
func generated(pol policy.Policy, c report.Conflict, st map[int]report.Stage, rec *report.PathRule) (string, string, error) {
	if !pol.CoversGenerated(c.Path) {
		return "", RegenerationRequired(pol, c.Path), nil
	}
	for _, t := range c.Types {
		if !slices.Contains(ownedTypes, t) {
			return "", fmt.Sprintf("a generated rule cannot settle %s; it needs a resolver", t), nil
		}
	}
	line := pol.Regenerate.Line
	up, ok := st[2]
	if !ok {
		rec.Evidence = fmt.Sprintf("deleted the path as upstream did, pending regeneration: regenerate (line %d) lists it in its outputs and rebuilds it after replay, so the carry's change here must come back from regeneration", line)
		return remove(c.Path, cmp.Or(st[1].OID, st[3].OID)), "", nil
	}
	rec.Evidence = fmt.Sprintf("kept upstream's version pending regeneration: regenerate (line %d) lists the path in its outputs and rebuilds it after replay, so the carry's change here must come back from regeneration", line)
	return fmt.Sprintf("%s %s\t%s\x00", up.Mode, up.OID, c.Path), "", nil
}

// RegenerationRequired says why a generated path that regenerate does not
// cover keeps the carry's change in the conflict.
func RegenerationRequired(pol policy.Policy, path string) string {
	why := "the policy sets no regenerate command to rebuild it"
	if pol.Regenerate != nil {
		why = fmt.Sprintf("regenerate's outputs (line %d) do not cover it", pol.Regenerate.Line)
	}
	return "regeneration required: the path is generated, and " + why + ", so the carry's change is kept in the conflict for repair"
}

func regular(mode string) bool { return mode == "100644" || mode == "100755" }

// remove is an index-info line that deletes path. like is any object
// ID of the repository, for the hash length.
func remove(path, like string) string {
	return fmt.Sprintf("0 %s\t%s\x00", strings.Repeat("0", len(like)), path)
}

// blobDiff is the diff from a to b, two blobs or empty for absent, cut at
// maxDelta.
func blobDiff(g git.Repo, a, b string) (string, error) {
	if a == b {
		return "", nil
	}
	empty := ""
	if a == "" || b == "" {
		out, err := g.Run([]byte{}, []string{"hash-object", "-w", "-t", "blob", "--stdin"})
		if err != nil {
			return "", err
		}
		empty = strings.TrimSpace(string(out))
	}
	if a == "" {
		a = empty
	}
	if b == "" {
		b = empty
	}
	out, err := g.Run(nil, []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", a, b})
	if err != nil {
		return "", err
	}
	if len(out) > maxDelta {
		return string(out[:maxDelta]) + fmt.Sprintf("\n... %d more bytes; run git diff %s %s\n", len(out)-maxDelta, short(a), short(b)), nil
	}
	return string(out), nil
}

// writeEntries writes tree with the index-info lines applied.
func writeEntries(g git.Repo, tree string, info []byte) (string, error) {
	dir, err := os.MkdirTemp("", "rebasebot-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := g.RunEnv(env, nil, []string{"read-tree", tree}); err != nil {
		return "", err
	}
	if _, err := g.RunEnv(env, info, []string{"update-index", "-z", "--index-info"}); err != nil {
		return "", err
	}
	out, err := g.RunEnv(env, nil, []string{"write-tree"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
