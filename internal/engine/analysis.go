package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	pathpkg "path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/policy"
	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/verify"
)

// advisoryVersion is the version of the JSON that analyze and triage read
// and that analyze writes.
const advisoryVersion = 1

// What an advisory command may say at most. A response past any bound is
// discarded whole.
const (
	maxAnalysis = 1 << 20 // bytes of an analyze response
	maxTriage   = 8 << 10 // bytes of a triage answer
	maxNotes    = 100     // notes in a response
	maxCites    = 10      // locations a note cites
	maxCited    = 100     // lines a location covers
	maxMessage  = 2000    // characters of a message
)

// advice is what earlier checks of the same session got from the advisory
// commands.
type advice struct {
	analysis *report.Analysis
	notes    map[string][]report.Check
	triage   []report.Triage
}

// savedAdvice collects it before the checks are rebuilt. prev holds the
// results before a replay; without a replay they are still r's own.
func savedAdvice(r *report.Report, prev []report.Result) advice {
	if prev == nil {
		prev = r.Results
	}
	was := advice{analysis: r.Analysis, notes: map[string][]report.Check{}, triage: r.Triage}
	for _, res := range prev {
		for _, c := range res.Checks {
			if c.Name == report.CheckAnalysis {
				was.notes[res.Carry.SHA] = append(was.notes[res.Carry.SHA], c)
			}
		}
	}
	return was
}

// advise runs the policy's analyze command on a complete candidate and
// adds its notes to the results they name, then asks triage about each
// group of findings. It reuses an answer in was only for the same
// question, so inspection and publication never repeat a command. Neither
// command can change a verdict: what they return is notes and text, and
// whatever they do wrong becomes a reason beside them. The only errors are
// Git's own and an interrupt.
func advise(g git.Repo, r *report.Report, mode checkMode, was advice) error {
	r.Analysis, r.Triage = nil, nil
	p := r.Inputs.Policy
	if p.Analyze == "" && p.Triage == "" {
		return nil
	}
	why := unfinished(r, mode)
	if p.Analyze != "" {
		r.Analysis = &report.Analysis{Status: report.AdvisoryDeferred, Command: p.Analyze, Reason: why}
		targets := survivors(r)
		switch {
		case mode == historical:
			r.Analysis.Status = report.AdvisoryDisabled
		case why != "":
		case len(targets) == 0:
			r.Analysis.Status, r.Analysis.Reason = report.AdvisoryDisabled, "no carry survives, so there is nothing a note could be about"
		default:
			if err := analyze(g, r, targets, was); err != nil {
				return err
			}
		}
	}
	if p.Triage == "" || why != "" {
		return nil
	}
	return triage(g, r, was)
}

// unfinished says why the advisory commands may not run on r's candidate
// yet, or returns empty.
func unfinished(r *report.Report, mode checkMode) string {
	if _, why := held(r, mode); why != "" {
		return why
	}
	for _, pr := range r.Preparation {
		if !pr.Ran() {
			return pr.Name + " did not complete, so the candidate is not prepared"
		}
	}
	if n := len(openUnmapped(r)); n > 0 {
		return plural(n, "commit on the PR branch belongs", "commits on the PR branch belong") + " to no carry"
	}
	return ""
}

// survivor is a surviving carry and the commit that holds it.
type survivor struct {
	Original string `json:"original_sha"`
	Replayed string `json:"replayed_sha"`
}

// survivors lists the carries a note can name, in replay order. Carries
// folded into one commit share it.
func survivors(r *report.Report) []survivor {
	var out []survivor
	for _, grp := range groupsOf(r) {
		sha := ""
		for _, i := range grp {
			if s := r.Results[i].ReplayedSHA; s != "" {
				sha = s
			}
		}
		for _, i := range kept(r, grp) {
			if sha != "" && r.Results[i].Outcome != report.Empty {
				out = append(out, survivor{r.Results[i].Carry.SHA, sha})
			}
		}
	}
	return out
}

// analysisRequest is what analyze reads on stdin.
type analysisRequest struct {
	Version       int        `json:"version"`
	Strategy      string     `json:"strategy"`
	SourceOld     string     `json:"source_old"`
	SourceNew     string     `json:"source_new"`
	DestTip       string     `json:"dest_tip"`
	Head          string     `json:"head"`
	FinalTree     string     `json:"final_tree"`
	Carries       []survivor `json:"carries"`
	RegenCommit   *string    `json:"regen_commit"`
	RefreshCommit *string    `json:"refresh_commit"`
}

// analysisResponse is what analyze writes. Pointers tell a missing field
// from an empty one.
type analysisResponse struct {
	Version *int            `json:"version"`
	Notes   *[]analysisNote `json:"notes"`
}

type analysisNote struct {
	Target   string         `json:"target"`
	Check    string         `json:"check"`
	Message  string         `json:"message"`
	Evidence []analysisCite `json:"evidence"`
}

type analysisCite struct {
	Commit  string `json:"commit"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine *int   `json:"end_line"`
}

func strategyName(r *report.Report) string {
	if r.Plan.Merge() {
		return policy.StrategyMerge
	}
	return policy.StrategyReplay
}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// analyze asks the analyze command about the candidate and records its
// notes, or why there are none.
func analyze(g git.Repo, r *report.Report, targets []survivor, was advice) error {
	a := r.Analysis
	question, err := json.Marshal(analysisRequest{Version: advisoryVersion, Strategy: strategyName(r), SourceOld: r.Plan.SourceOld, SourceNew: r.Inputs.Onto,
		DestTip: r.Inputs.DestTip, Head: r.Head, FinalTree: r.FinalTree, Carries: targets, RegenCommit: orNull(r.RegenCommit), RefreshCommit: orNull(r.RefreshCommit)})
	if err != nil {
		return err
	}
	a.Key = askKey(r, a.Command, question)
	if w := was.analysis; w != nil && w.Status == report.AdvisoryComplete && w.Key == a.Key && w.Notes == count(was.notes) {
		*a = *w
		addNotes(r, was.notes)
		return nil
	}
	answers, why, err := ask(g, r, a.Command, [][]byte{question}, maxAnalysis)
	if err != nil {
		return err
	}
	var notes map[string][]report.Check
	if why == "" {
		if why = failure(answers[0].Result); why != "" {
			for _, l := range answers[0].Output {
				if l = plain(l); l != "" {
					a.Output = append(a.Output, l)
				}
			}
		} else if notes, why, err = readNotes(g, r, targets, answers[0].Stdout); err != nil {
			return err
		}
	}
	if why != "" {
		a.Status, a.Reason = report.AdvisoryUnavailable, plain(why)
		return nil
	}
	a.Status, a.Reason, a.Notes = report.AdvisoryComplete, "", count(notes)
	addNotes(r, notes)
	return nil
}

func count(notes map[string][]report.Check) int {
	n := 0
	for _, cs := range notes {
		n += len(cs)
	}
	return n
}

func addNotes(r *report.Report, notes map[string][]report.Check) {
	for i := range r.Results {
		res := &r.Results[i]
		res.Checks = append(res.Checks, notes[res.Carry.SHA]...)
	}
}

// askKey identifies a question: the command, the scripts it runs as the
// destination pins them, and what it reads.
func askKey(r *report.Report, command string, question []byte) string {
	b, _ := json.Marshal([]any{command, r.Inputs.Policy.Scripts, r.Inputs.Onto, r.Inputs.DestTip, r.Plan.SourceOld, r.Head, question})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ask runs an advisory command on the final head once for each question,
// or says why it may not run.
func ask(g git.Repo, r *report.Report, command string, questions [][]byte, limit int) ([]policy.Answer, string, error) {
	step, why, err := stepFor(g, r.FinalTree, command, pinnedScripts(r.Inputs.Policy))
	if err != nil {
		return nil, "", err
	}
	if why != "" {
		return nil, "not run: " + why, nil
	}
	timeout, err := policy.Timeout()
	if err != nil {
		return nil, "not run: " + err.Error(), nil
	}
	answers, err := policy.Ask(g, r.Head, step, commandInputs(r), questions, limit, timeout)
	return answers, "", err
}

// failure says why a run's answer cannot be used, or returns empty. It
// names no duration, so the same failure always reads the same.
func failure(res policy.Result) string {
	switch res.Status {
	case policy.Passed:
		return ""
	case policy.Failed:
		if res.ExitCode >= 0 {
			return fmt.Sprintf("exited %d", res.ExitCode)
		}
		return res.Detail
	case policy.TimedOut:
		return res.Detail + "; set REBASEBOT_VERIFY_TIMEOUT to allow longer"
	case policy.Blocked:
		return "not run: " + res.Detail
	case policy.Oversized:
		return res.Detail
	}
	return "could not run: " + res.Detail
}

var (
	// checkName is what a note may call its check. It holds nothing that
	// Markdown or a terminal reads as more than a word.
	checkName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)
	// coreNames are the names rebasebot gives its own checks. A note that
	// took one would read as that check's result.
	coreNames = []string{forge.CheckName, report.CheckAnalysis, report.CheckInventory,
		verify.CheckMarkers, verify.CheckUpstream, verify.CheckIntent, verify.CheckEmpty, verify.CheckOutputs, CheckReproducible, verify.CheckVendored, CheckLanding,
		checkSquashed, report.CheckOldUpstream, report.CheckForkChange, report.CheckCarryOrigin, report.CheckFolded, "classify", "decision", "dependencies-resolved", "drops-accounted", "plan-reproduces-dest", "policy-from-destination",
		"preparation", report.CheckRecovered, "regeneration-required", "repository-check", "repository-checks"}
	fullID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// coreName reports whether name reads as one of coreNames.
func coreName(name string) bool {
	return slices.Contains(coreNames, strings.NewReplacer("_", "-", ".", "-").Replace(strings.ToLower(name)))
}

// readNotes turns a response into notes by carry. Anything wrong anywhere
// in it rejects all of it and is explained in the second result.
func readNotes(g git.Repo, r *report.Report, targets []survivor, stdout []byte) (map[string][]report.Check, string, error) {
	var resp analysisResponse
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	err := dec.Decode(&resp)
	if err == nil {
		if _, next := dec.Token(); !errors.Is(next, io.EOF) {
			err = errors.New("text follows it")
		}
	}
	switch {
	case errors.Is(err, io.EOF):
		return nil, "the response is not one JSON object of the contract: it is empty", nil
	case err != nil:
		return nil, "the response is not one JSON object of the contract: " + quoted(err.Error()), nil
	case resp.Version == nil:
		return nil, "the response names no version", nil
	case *resp.Version != advisoryVersion:
		return nil, fmt.Sprintf("the response has version %d; this build reads version %d", *resp.Version, advisoryVersion), nil
	case resp.Notes == nil:
		return nil, "the response has no notes; a run without findings returns an empty list", nil
	case len(*resp.Notes) > maxNotes:
		return nil, fmt.Sprintf("the response has %d notes; at most %d are read", len(*resp.Notes), maxNotes), nil
	}

	originals := map[string]string{}
	for _, t := range targets {
		if r.Plan.Merge() {
			originals[report.GroupMerge] = t.Original
		} else {
			originals[t.Original] = t.Original
		}
	}
	tr := newTracer(g, r)
	commits := map[string]bool{}
	for i, n := range *resp.Notes {
		bad := func(format string, a ...any) (map[string][]report.Check, string, error) {
			return nil, fmt.Sprintf("note %d ", i+1) + fmt.Sprintf(format, a...), nil
		}
		switch size := len([]rune(n.Message)); {
		case originals[n.Target] == "" && r.Plan.Merge():
			return bad("names target %s; the only target under strategy: merge is merge", quoted(n.Target))
		case originals[n.Target] == "":
			return bad("names target %s, which is not the full original SHA of a surviving carry", quoted(n.Target))
		case !checkName.MatchString(n.Check):
			return bad("has check name %s, which is not 1 to 40 letters, digits, dots, dashes or underscores", quoted(n.Check))
		case coreName(n.Check):
			return bad("has check name %s, which is a name of rebasebot's own; choose another", quoted(n.Check))
		case plain(n.Message) == "":
			return bad("has an empty message")
		case size > maxMessage:
			return bad("has a message of %d characters; at most %d are read", size, maxMessage)
		case len(n.Evidence) > maxCites:
			return bad("cites %d locations; at most %d are read", len(n.Evidence), maxCites)
		}
		for _, c := range n.Evidence {
			switch {
			case !fullID.MatchString(c.Commit):
				return bad("cites %s, which is not a commit of this candidate by its full ID", quoted(c.Commit))
			case c.Line < 1:
				return bad("cites line %d of %s; lines count from 1", c.Line, quoted(c.Path))
			case c.EndLine != nil && *c.EndLine < c.Line:
				return bad("cites lines %d to %d of %s, which ends before it starts", c.Line, *c.EndLine, quoted(c.Path))
			case c.EndLine != nil && *c.EndLine-c.Line >= maxCited:
				return bad("cites %d lines of %s at once; at most %d are read", *c.EndLine-c.Line+1, quoted(c.Path), maxCited)
			}
			commits[c.Commit] = true
		}
	}
	foreign, err := tr.foreign(slices.Sorted(maps.Keys(commits)))
	if err != nil {
		return nil, "", err
	}
	out := map[string][]report.Check{}
	for i, n := range *resp.Notes {
		c := report.Check{Name: report.CheckAnalysis, Kind: n.Check, Result: report.Note, Evidence: plain(n.Message)}
		for _, e := range n.Evidence {
			if foreign[e.Commit] {
				return nil, fmt.Sprintf("note %d cites %s, which is not a commit of this candidate: its head does not contain it", i+1, e.Commit), nil
			}
			cite := report.Cite{Commit: e.Commit, Path: e.Path, Line: e.Line, EndLine: e.Line}
			if e.EndLine != nil {
				cite.EndLine = *e.EndLine
			}
			why, err := tr.check(cite)
			if err != nil {
				return nil, "", err
			}
			if why != "" {
				return nil, fmt.Sprintf("note %d %s", i+1, why), nil
			}
			c.Cites = append(c.Cites, cite)
		}
		original := originals[n.Target]
		b, _ := json.Marshal(c)
		sum := sha256.Sum256(append(b, original...))
		c.ID = "n" + hex.EncodeToString(sum[:])[:10]
		out[original] = append(out[original], c)
	}
	// Every location is valid, so what is left only describes them.
	for _, cs := range out {
		for i := range cs {
			for j := range cs[i].Cites {
				if err := tr.trace(&cs[i].Cites[j]); err != nil {
					return nil, "", err
				}
			}
		}
	}
	return out, "", nil
}

// repoPath reports whether p names a file the way a tree does, in
// characters that print as themselves.
func repoPath(p string) bool {
	return p != "" && p == pathpkg.Clean(p) && !pathpkg.IsAbs(p) && p != "." && p != ".." && !strings.HasPrefix(p, "../") &&
		utf8.ValidString(p) && !strings.ContainsFunc(p, func(c rune) bool {
		return unicode.IsControl(c) || unicode.In(c, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// plain keeps text an advisory command wrote on one line of ordinary
// characters. It drops control and formatting characters, which could move
// a terminal's cursor or reorder a line, and folds white space.
func plain(s string) string {
	s = strings.Map(func(c rune) rune {
		switch {
		case unicode.IsSpace(c):
			return ' '
		case unicode.IsControl(c), unicode.Is(unicode.Cf, c):
			return -1
		}
		return c
	}, strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Join(strings.Fields(s), " ")
}

// quoted names a value from a response in a reason, cut short.
func quoted(s string) string {
	s = plain(s)
	if rs := []rune(s); len(rs) > 100 {
		s = string(rs[:100]) + "..."
	}
	if s == "" {
		return "(empty)"
	}
	return s
}

// triageRequest is what triage reads on stdin: one group of findings.
type triageRequest struct {
	Version   int             `json:"version"`
	Strategy  string          `json:"strategy"`
	Head      string          `json:"head"`
	FinalTree string          `json:"final_tree"`
	Group     string          `json:"group"`
	Subject   string          `json:"subject,omitempty"`
	Findings  []triageFinding `json:"findings"`
}

type triageFinding struct {
	ID       string        `json:"id,omitempty"`
	Level    report.Level  `json:"level"`
	Check    string        `json:"check"`
	Kind     string        `json:"kind,omitempty"`
	Command  string        `json:"command,omitempty"`
	Path     string        `json:"path,omitempty"`
	Paths    []string      `json:"paths,omitempty"`
	Line     int           `json:"line,omitempty"`
	Message  string        `json:"message"`
	Lines    []string      `json:"lines,omitempty"`
	Evidence []report.Cite `json:"evidence,omitempty"`
}

// triageGroups lists the groups that have findings: each result, then the
// preparation commits, then the rest of the final tree. Flags count
// whether or not they are accepted, so accepting one asks nothing new.
func triageGroups(r *report.Report) []triageRequest {
	var out []triageRequest
	add := func(group, subject string, cs []report.Check) {
		q := triageRequest{Version: advisoryVersion, Strategy: strategyName(r), Head: r.Head, FinalTree: r.FinalTree, Group: group, Subject: subject}
		for _, c := range cs {
			if c.Result == report.Flag || c.Result == report.Fail || c.Advisory() {
				q.Findings = append(q.Findings, triageFinding{ID: c.ID, Level: c.Result, Check: c.Name, Kind: c.Kind, Command: c.Command,
					Path: c.Path, Paths: c.Paths, Line: c.Line, Message: c.Evidence, Lines: c.Lines, Evidence: c.Cites})
			}
		}
		if len(q.Findings) > 0 {
			out = append(out, q)
		}
	}
	for _, res := range r.Results {
		add(r.GroupOf(res), res.Carry.Subject, res.Checks)
	}
	byStep := map[string][]report.Check{}
	for _, c := range r.FinalChecks {
		step := prepStep(r, c)
		byStep[step] = append(byStep[step], c)
	}
	for _, pr := range r.Preparation {
		add(pr.Name, pr.Subject, byStep[pr.Name])
	}
	add(report.GroupFinal, "", byStep[report.GroupFinal])
	return out
}

// prepStep names the preparation step whose commit a final check is
// about, or GroupFinal.
func prepStep(r *report.Report, c report.Check) string {
	for _, pr := range r.Preparation {
		if pr.Commit != "" && strings.HasSuffix(c.Evidence, prepTag(pr)) {
			return pr.Name
		}
	}
	return report.GroupFinal
}

// triage asks the triage command about each group with findings, once,
// and records its text or why there is none. Its answers are text, so none
// can start another round.
func triage(g git.Repo, r *report.Report, was advice) error {
	command := r.Inputs.Policy.Triage
	var questions [][]byte
	var open []int
	for _, q := range triageGroups(r) {
		b, err := json.Marshal(q)
		if err != nil {
			return err
		}
		t := report.Triage{Group: q.Group, Key: askKey(r, command, b)}
		if i := slices.IndexFunc(was.triage, func(w report.Triage) bool { return w.Status == report.AdvisoryComplete && w.Key == t.Key }); i >= 0 {
			t = was.triage[i]
		} else {
			questions, open = append(questions, b), append(open, len(r.Triage))
		}
		r.Triage = append(r.Triage, t)
	}
	if len(questions) == 0 {
		return nil
	}
	answers, why, err := ask(g, r, command, questions, maxTriage)
	if err != nil {
		return err
	}
	for n, i := range open {
		t, reason := &r.Triage[i], why
		if reason == "" {
			reason = failure(answers[n].Result)
		}
		if reason != "" {
			t.Status, t.Reason = report.AdvisoryUnavailable, plain(reason)
			continue
		}
		var ls []string
		for _, l := range strings.Split(string(answers[n].Stdout), "\n") {
			if l = plain(l); l != "" {
				ls = append(ls, l)
			}
		}
		t.Status, t.Text = report.AdvisoryComplete, strings.Join(ls, "\n")
	}
	return nil
}
