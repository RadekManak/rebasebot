// Command rebasebot-notify-slack posts a rebasebot report to a Slack
// incoming webhook. It reads the report on stdin, as sync --notify passes
// it, and posts only for the outcomes --on names. The webhook URL is a
// secret: it is read from a file and never printed.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
	"github.com/openshift-eng/rebasebot/internal/version"
)

const usage = `rebasebot-notify-slack posts a rebasebot report to a Slack incoming webhook.
It reads the JSON report on stdin and posts a short summary when the
report's outcome is one --on names. Run it from sync --notify, or by hand
on a saved report.

Examples
  rebasebot sync --to rebase/main --json \
      --notify 'rebasebot-notify-slack --webhook-file /secrets/slack' > report.json
  rebasebot-notify-slack --webhook-file /secrets/slack --on error,needs-resolver,verification-failed,ready < report.json
  rebasebot-notify-slack --dry-run --on ready < report.json

Exit codes
  0  posted, or the outcome is not in --on
  1  the report, flags or webhook failed; nothing or not all was sent

Flags
`

// outcomes lists every outcome a report can have, in the order --on
// documents them.
var outcomes = []report.Outcome{report.Ready, report.UpToDate, report.Paused, report.NeedsResolver, report.VerificationFailed, report.Error}

const defaultOn = "error,needs-resolver,verification-failed"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("rebasebot-notify-slack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	webhookFile := fs.String("webhook-file", "", "read the Slack webhook URL from this file (required unless --dry-run)")
	on := fs.String("on", defaultOn, "post only for these comma-separated outcomes: "+names(outcomes))
	dryRun := fs.Bool("dry-run", false, "print the Slack payload on stdout and post nothing")
	timeout := fs.Duration("timeout", 15*time.Second, "give up on the webhook after this long")
	showVersion := fs.Bool("version", false, "print the release, commit and Go version it was built from")
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if *showVersion {
		fmt.Fprint(stdout, version.Text("rebasebot-notify-slack"))
		return 0
	}
	if err := send(stdin, stdout, stderr, *webhookFile, *on, *dryRun, *timeout, fs.Args()); err != nil {
		fmt.Fprint(stderr, report.Printable(fmt.Sprintf("rebasebot-notify-slack: %v\n", err)))
		return 1
	}
	return 0
}

func send(stdin io.Reader, stdout, stderr io.Writer, webhookFile, on string, dryRun bool, timeout time.Duration, extra []string) error {
	if len(extra) > 0 {
		return fmt.Errorf("unexpected argument %q; the report comes on stdin", extra[0])
	}
	want, err := parseOn(on)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		return fmt.Errorf("--timeout %s must be positive", timeout)
	}
	if webhookFile == "" && !dryRun {
		return errors.New("--webhook-file <path> is required; --dry-run prints the payload instead")
	}
	var hook string
	if webhookFile != "" {
		if hook, err = readWebhook(webhookFile); err != nil {
			return err
		}
	}
	r, err := readReport(stdin)
	if err != nil {
		return err
	}
	if !slices.Contains(want, r.Outcome) {
		fmt.Fprintf(stderr, "rebasebot-notify-slack: outcome %s is not in --on %s; nothing sent\n", r.Outcome, names(want))
		return nil
	}
	payload, err := json.Marshal(map[string]string{"text": message(r)})
	if err != nil {
		return err
	}
	if dryRun {
		var b bytes.Buffer
		json.Indent(&b, payload, "", "  ")
		fmt.Fprintln(stdout, b.String())
		return nil
	}
	return post(hook, payload, timeout)
}

func names(list []report.Outcome) string {
	var s []string
	for _, o := range list {
		s = append(s, string(o))
	}
	return strings.Join(s, ",")
}

// parseOn reads --on, refusing an outcome no report has, so a typo
// cannot silence a notification.
func parseOn(on string) ([]report.Outcome, error) {
	var out []report.Outcome
	for _, f := range strings.Split(on, ",") {
		o := report.Outcome(strings.TrimSpace(f))
		if o == "" {
			continue
		}
		if !slices.Contains(outcomes, o) {
			return nil, fmt.Errorf("--on names %q, which is not an outcome; use some of %s", o, names(outcomes))
		}
		out = append(out, o)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--on names no outcome; use some of %s", names(outcomes))
	}
	return out, nil
}

// readWebhook reads the URL from path. Its errors never quote the file's
// content.
func readWebhook(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read --webhook-file: %w", err)
	}
	hook := strings.TrimSpace(string(b))
	u, err := url.Parse(hook)
	if hook == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.ContainsAny(hook, " \n\t") {
		return "", fmt.Errorf("--webhook-file %s does not hold one http(s) webhook URL", path)
	}
	return hook, nil
}

// slackReport is a full or a compact report. A compact one has no
// results or final checks, only their counts and open checks.
type slackReport struct {
	report.Report
	CompactCounts     map[report.CarryOutcome]int `json:"counts"`
	CompactOpenChecks int                         `json:"open_checks"`
}

func readReport(stdin io.Reader) (*slackReport, error) {
	b, err := io.ReadAll(io.LimitReader(stdin, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("cannot read the report on stdin: %w", err)
	}
	var r slackReport
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("stdin is not a rebasebot JSON report: %w", err)
	}
	if r.Outcome == "" {
		return nil, errors.New("stdin is not a rebasebot report: it has no outcome")
	}
	return &r, nil
}

// message is the Slack text: the verdict, the reason, where it
// published, what the carries and checks need, and the command that
// picks the work up.
func message(r *slackReport) string {
	cmd := r.Command
	if cmd == "" {
		cmd = "sync"
	}
	var ls []string
	head := fmt.Sprintf("*rebasebot %s: %s*", esc(cmd), esc(string(r.Outcome)))
	if t := target(&r.Report); t != "" {
		head += " for " + said(t)
	}
	ls = append(ls, head)
	if r.Reason != "" {
		ls = append(ls, said(capitalize(r.Reason))+".")
	}
	pr := prURL(&r.Report)
	if pr != "" {
		ls = append(ls, "PR: <"+linkEsc(pr)+">")
	}
	if c := counts(r); c != "" {
		ls = append(ls, "Carries: "+c)
	}
	if n := openChecks(r); n > 0 {
		ls = append(ls, fmt.Sprintf("Checks needing attention: %d", n))
	}
	switch {
	case pr != "" && (r.Outcome == report.NeedsResolver || r.Outcome == report.VerificationFailed || r.Outcome == report.Paused):
		ls = append(ls, "Next: "+code("rebasebot resume "+pr))
	case len(r.NextActions) > 0:
		ls = append(ls, "Next: "+code(r.NextActions[0].Command))
	}
	return strings.Join(ls, "\n")
}

func target(r *report.Report) string {
	switch {
	case r.Publish != nil && r.Publish.Target != "":
		return r.Publish.Target
	case r.Publication != nil && r.Publication.Branch != "":
		return r.Publication.Remote + "/" + r.Publication.Branch
	}
	return ""
}

func prURL(r *report.Report) string {
	switch {
	case r.Publish != nil && r.Publish.PR != nil && r.Publish.PR.URL != "":
		return r.Publish.PR.URL
	case r.Publication != nil:
		return r.Publication.PR
	}
	return ""
}

func counts(r *slackReport) string {
	c := r.Counts()
	if len(r.Results) == 0 && len(r.CompactCounts) > 0 {
		c = r.CompactCounts
	}
	var parts []string
	for _, o := range []report.CarryOutcome{report.Clean, report.Rule, report.Proposed, report.Pending, report.Empty, report.Dropped} {
		if c[o] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c[o], strings.ToLower(string(o))))
		}
	}
	return strings.Join(parts, ", ")
}

// openChecks counts failed checks and flags nobody accepted.
func openChecks(r *slackReport) int {
	if len(r.Results) == 0 && len(r.FinalChecks) == 0 && r.CompactOpenChecks > 0 {
		return r.CompactOpenChecks
	}
	return r.OpenChecks()
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// words matches prose with nothing in it that Slack could format or link.
var words = regexp.MustCompile(`^[A-Za-z0-9 ,;()/#-]*$`)

// said shows text the tool may not have written, such as an error that
// quotes Git or a remote: as prose when it is only words, else as code
// with its URLs split so that Slack links and unfurls none.
func said(s string) string {
	if words.MatchString(s) {
		return s
	}
	return code(strings.ReplaceAll(s, "://", ":\u200d//"))
}

// code shows text on one line as inline code, where Slack formats
// nothing. Slack cannot escape a backtick there, so a mark that looks the
// same stands in for it.
func code(s string) string {
	return "`" + strings.ReplaceAll(esc(report.OneLine(s)), "`", "\u02cb") + "`"
}

// esc escapes the three characters Slack's mrkdwn reserves. Mentions such
// as <!channel> and links need them, so none survives.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// linkEsc escapes a URL inside <...>, where | would start the label.
func linkEsc(s string) string {
	return strings.ReplaceAll(esc(s), "|", "%7C")
}

var client = &http.Client{}

// post sends the payload and requires a 2xx answer. Its errors never
// name the URL.
func post(hook string, payload []byte, timeout time.Duration) error {
	req, err := http.NewRequest("POST", hook, bytes.NewReader(payload))
	if err != nil {
		return errors.New("cannot build the webhook request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "rebasebot-notify-slack")
	c := *client
	c.Timeout = timeout
	// A redirect would carry the payload somewhere the file did not name.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("posting to the webhook failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(body))
		if strings.Contains(msg, hook) {
			msg = ""
		}
		return fmt.Errorf("the webhook answered %d %s", resp.StatusCode, strings.TrimSpace(http.StatusText(resp.StatusCode)+" "+msg))
	}
	return nil
}
