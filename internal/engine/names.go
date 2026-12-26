package engine

import (
	"strings"

	"github.com/openshift-eng/rebasebot/internal/replay"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// ontoName names onto as the user did, by the ref --onto or onto: chose
// with its short SHA, or by the short SHA alone when a commit was named.
func ontoName(in report.Inputs) string {
	if namesCommit(in) {
		return short(in.Onto)
	}
	return refName(in.OntoArg) + " (" + short(in.Onto) + ")"
}

// namesCommit reports whether --onto or onto: gave the commit by its ID, whole
// or abbreviated, or not at all. Git takes no fewer than 4 digits for an ID.
func namesCommit(in report.Inputs) bool {
	arg := strings.ToLower(in.OntoArg)
	return arg == "" || len(arg) >= 4 && strings.HasPrefix(in.Onto, arg)
}

// destName names the destination by its branch, when the sync ran on
// one, else by its short SHA.
func destName(in report.Inputs) string {
	if in.DestBranch != "" {
		return in.DestBranch
	}
	return short(in.DestTip)
}

// mergeSubject is the subject of a strategy: merge commit. It reads only
// pinned inputs, so a rerun writes the same merge.
func mergeSubject(in report.Inputs) string {
	return "Merge upstream " + quiet(ontoName(in)) + " into " + quiet(destName(in))
}

// carryLabels names the sides of the conflict markers in carry c, the
// i-th carry replayed onto onto. Under strategy: merge the sides are
// upstream, the merge base and downstream.
func carryLabels(r *report.Report, c report.Carry, i int) replay.Labels {
	if c.Kind == report.KindMerge {
		dest := short(r.Inputs.DestTip)
		if r.Inputs.DestBranch != "" {
			dest = r.Inputs.DestBranch + " (" + dest + ")"
		}
		return replay.Labels{Ours: "upstream " + ontoName(r.Inputs), Base: "merge base " + short(r.Plan.SourceOld), Theirs: "downstream " + dest}
	}
	l := replay.Labels{Ours: "upstream " + ontoName(r.Inputs), Base: "parent of " + short(c.SHA), Theirs: short(c.SHA) + " " + c.Subject}
	if i > 0 {
		l.Ours += " with the carries before " + short(c.SHA)
	}
	if c.Kind == report.KindRecovered {
		l.Base = "Git's merge of the parents of " + short(c.SHA)
	}
	if c.Kind == report.KindFolded {
		l.Base = "the carries before " + short(c.SHA) + " on the old upstream"
	}
	return l
}
