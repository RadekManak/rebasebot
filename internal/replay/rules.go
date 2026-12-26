package replay

import (
	"cmp"
	"fmt"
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
	ownedTypes = append(slices.Clone(textTypes), "CONFLICT (modify/delete)", binaryType)
	// renameTypes are what Git reports when it pairs a removed file, or a
	// directory, with an added one.
	renameTypes = []string{"CONFLICT (rename/delete)", "CONFLICT (rename/rename)", "CONFLICT (directory rename suggested)", "CONFLICT(directory rename unclear split)"}
)

// settle applies the policy's first matching rule per conflicted path.
// Each path whose rule succeeds is written into the returned tree, even
// when other conflicted paths in the same carry still need a resolver.
// Unsettled paths keep Git's merge and are returned in unsettled. Every
// matched rule is recorded in records. parent is the tree the carry was
// replayed onto and gitTree Git's merge. drv is nil where no driver may
// run.
func settle(g git.Repo, pol policy.Policy, drv *policy.Drivers, parent, gitTree string, conflicts []report.Conflict) (string, []report.PathRule, []report.Conflict, error) {
	var records []report.PathRule
	var unsettled []report.Conflict
	var applied strings.Builder
	for _, c := range conflicts {
		rule, ok := pol.RuleFor(c.Path)
		if !ok {
			unsettled = append(unsettled, c)
			continue
		}
		rec := report.PathRule{Path: c.Path, Rule: rule.As, Line: rule.Line}
		entry, why, err := apply(g, pol, rule.As, parent, c, &rec)
		if err == nil && why == "" && rule.As == policy.RuleDriver {
			if drv == nil {
				why = "not run: historical audits and replays never run merge drivers, so Git's merge is kept"
			} else {
				entry, why, err = runDriver(g, rule, drv, c, &rec)
			}
		}
		if err != nil {
			return "", nil, nil, err
		}
		if why != "" {
			rec.Evidence = why
			unsettled = append(unsettled, c)
		} else {
			rec.Applied = true
			applied.WriteString(entry)
		}
		records = append(records, rec)
	}
	if applied.Len() == 0 {
		return gitTree, records, unsettled, nil
	}
	tree, err := updateTree(g, gitTree, []byte(applied.String()))
	return tree, records, unsettled, err
}

// apply works out one rule's index entry for one conflicted path, or why
// the rule cannot settle it. For a driver rule it only checks the
// conflict's shape; runDriver merges.
func apply(g git.Repo, pol policy.Policy, kind, parent string, c report.Conflict, rec *report.PathRule) (string, string, error) {
	st := stages(c)
	if kind == policy.RuleGenerated {
		return generated(g, pol, parent, c, st, rec)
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
		// This repository need not have the commits of a submodule, so there
		// is nothing to show for review.
		if slices.ContainsFunc(c.Stages, func(s report.Stage) bool { return s.Mode == "160000" }) {
			return "", "an owned rule cannot settle a submodule conflict; it needs a resolver", nil
		}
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
	mode, why := textMode(kind, st)
	if why != "" || kind == policy.RuleDriver {
		return "", why, nil
	}
	ours, fork := st[2], st[3]
	baseOID, err := blobOrEmpty(g, st[1].OID)
	if err != nil {
		return "", "", err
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

func stages(c report.Conflict) map[int]report.Stage {
	st := map[int]report.Stage{}
	for _, s := range c.Stages {
		st[s.Stage] = s
	}
	return st
}

// textMode is the mode a line merge of two regular files gets, or why
// the conflict has another shape.
func textMode(kind string, st map[int]report.Stage) (string, string) {
	ours, okOurs := st[2]
	fork, okFork := st[3]
	base := st[1]
	if !okOurs || !okFork || !regular(ours.Mode) || !regular(fork.Mode) || base.OID != "" && !regular(base.Mode) {
		return "", fmt.Sprintf("a %s rule merges two regular files, and this conflict has another shape", kind)
	}
	switch {
	case ours.Mode == fork.Mode, fork.Mode == base.Mode:
		return ours.Mode, ""
	case ours.Mode == base.Mode, kind == policy.RulePreferFork:
		return fork.Mode, ""
	}
	return "", "both sides changed the file mode differently"
}

// blobOrEmpty is oid, or the empty blob for a side without the path.
func blobOrEmpty(g git.Repo, oid string) (string, error) {
	if oid != "" {
		return oid, nil
	}
	empty, err := g.Run([]byte{}, []string{"hash-object", "-w", "-t", "blob", "--stdin"})
	return strings.TrimSpace(string(empty)), err
}

// runDriver runs a driver rule's command on one conflicted text file. A
// driver that exits 0 settles the path with what it wrote to %A. One that
// exits 1 to 125 leaves the conflict for a resolver. One that cannot run
// or finish is an error.
func runDriver(g git.Repo, rule policy.Rule, drv *policy.Drivers, c report.Conflict, rec *report.PathRule) (string, string, error) {
	st := stages(c)
	mode, _ := textMode(rule.As, st)
	blobs := make([][]byte, 3)
	for i, s := range []report.Stage{st[1], st[2], st[3]} {
		if s.OID == "" {
			blobs[i] = []byte{}
			continue
		}
		b, err := g.Run(nil, []string{"cat-file", "blob", s.OID})
		if err != nil {
			return "", "", err
		}
		blobs[i] = b
	}
	m, err := drv.Merge(rule, c.Path, blobs[0], blobs[1], blobs[2])
	if err != nil {
		return "", "", err
	}
	said := ""
	if len(m.Output) > 0 {
		said = "; it printed: " + strings.Join(m.Output, " / ")
	}
	if !m.Clean {
		return "", fmt.Sprintf("the driver exited %d, so the conflict stays for a resolver and Git's merge is kept%s", m.ExitCode, said), nil
	}
	out, err := g.Run(m.Content, []string{"hash-object", "-w", "-t", "blob", "--stdin"})
	if err != nil {
		return "", "", err
	}
	rec.Evidence = fmt.Sprintf("merged by the driver %s from the destination, which exited 0; markers still fail and line-level preservation findings are advisory notes", rule.Driver)
	return fmt.Sprintf("%s %s\t%s\x00", mode, strings.TrimSpace(string(out)), c.Path), "", nil
}

// generated hands a generated path to regenerate: it takes upstream's
// entry, which regenerate rebuilds after replay, when regenerate's outputs
// cover the path. Otherwise the carry's change stays in the conflict.
func generated(g git.Repo, pol policy.Policy, parent string, c report.Conflict, st map[int]report.Stage, rec *report.PathRule) (string, string, error) {
	if !pol.CoversGenerated(c.Path) {
		return "", RegenerationRequired(pol, c.Path), nil
	}
	renamed := false
	for _, t := range c.Types {
		renamed = renamed || slices.Contains(renameTypes, t)
		if !slices.Contains(ownedTypes, t) && !slices.Contains(renameTypes, t) {
			return "", fmt.Sprintf("a generated rule cannot settle %s; it needs a resolver", t), nil
		}
	}
	line := pol.Regenerate.Line
	entry := ""
	if up, ok := st[2]; ok {
		entry = up.Mode + " " + up.OID
	}
	if renamed {
		// Git moved content between paths, so upstream's stage can hold a
		// file upstream has elsewhere. Every path of the rename that is
		// generated takes what upstream has at that very path. A path can
		// also name a directory, which has no entry of its own.
		up, err := entries(g, parent, []string{c.Path})
		if err != nil {
			return "", "", err
		}
		entry = up[c.Path]
	}
	if entry == "" {
		rec.Evidence = fmt.Sprintf("deleted the path as upstream did, pending regeneration: regenerate (line %d) lists it in its outputs and rebuilds it after replay, so the carry's change here must come back from regeneration", line)
		if renamed {
			rec.Evidence = fmt.Sprintf("left the path out, since upstream has no file here, pending regeneration: regenerate (line %d) lists it in its outputs and rebuilds it after replay, so the carry's change here must come back from regeneration", line)
		}
		return remove(c.Path, parent), "", nil
	}
	rec.Evidence = fmt.Sprintf("kept upstream's version pending regeneration: regenerate (line %d) lists the path in its outputs and rebuilds it after replay, so the carry's change here must come back from regeneration", line)
	return fmt.Sprintf("%s\t%s\x00", entry, c.Path), "", nil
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
	a, err := blobOrEmpty(g, a)
	if err != nil {
		return "", err
	}
	if b, err = blobOrEmpty(g, b); err != nil {
		return "", err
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
