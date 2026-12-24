package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-eng/rebasebot/internal/report"
)

const secretPath = "/services/T000/B000/SECRETtoken"

// hook is a fake Slack webhook that records what it was sent.
type hook struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	types  []string
	status int
	delay  time.Duration
}

func newHook(t *testing.T) *hook {
	h := &hook{status: 200}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.bodies = append(h.bodies, string(b))
		h.types = append(h.types, r.Header.Get("Content-Type"))
		status, delay := h.status, h.delay
		h.mu.Unlock()
		time.Sleep(delay)
		if r.URL.Path != secretPath {
			w.WriteHeader(404)
			return
		}
		if status == 302 {
			http.Redirect(w, r, "https://elsewhere.example/"+secretPath, 302)
			return
		}
		w.WriteHeader(status)
		if status != 200 {
			io.WriteString(w, "no_service")
			return
		}
		io.WriteString(w, "ok")
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hook) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.bodies...)
}

func (h *hook) file(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "slack")
	if err := os.WriteFile(p, []byte("  "+h.URL+secretPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func needsResolver() string {
	b, _ := json.Marshal(needsResolverReport())
	return string(b)
}

func needsResolverReport() report.Report {
	return report.Report{Version: report.Version, Command: "sync", Outcome: report.NeedsResolver, Reason: "1 carry needs a resolver <pkg/a.go>",
		Results: []report.Result{
			{Outcome: report.Clean, Checks: []report.Check{{Name: "upstream-preserved", Result: report.Pass}}},
			{Outcome: report.Clean, Checks: []report.Check{{Name: "upstream-preserved", Result: report.Flag, Accepted: &report.Acceptance{Reason: "fine"}}}},
			{Outcome: report.Pending, Checks: []report.Check{{Name: "no-new-markers", Result: report.Fail}, {Name: "intent", Result: report.Flag}}},
		},
		Publish: &report.PublishResult{Target: "rebase/main", PR: &report.PRState{URL: "https://github.com/org/repo/pull/123", Action: "created"}},
	}
}

type out struct {
	code           int
	stdout, stderr string
}

func cli(stdin string, args ...string) out {
	var o, e bytes.Buffer
	code := run(args, strings.NewReader(stdin), &o, &e)
	return out{code, o.String(), e.String()}
}

func noSecret(t *testing.T, o out) {
	t.Helper()
	if strings.Contains(o.stdout+o.stderr, "SECRET") {
		t.Fatalf("the webhook URL leaked:\nstdout:\n%s\nstderr:\n%s", o.stdout, o.stderr)
	}
}

func TestPostsMatchingOutcome(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	o := cli(needsResolver(), "--webhook-file", h.file(t))
	noSecret(t, o)
	sent := h.sent()
	if o.code != 0 || len(sent) != 1 || h.types[0] != "application/json" {
		t.Fatalf("exit %d, sent %v\n%s", o.code, sent, o.stderr)
	}
	var p map[string]string
	if err := json.Unmarshal([]byte(sent[0]), &p); err != nil || len(p) != 1 {
		t.Fatalf("payload %s: %v", sent[0], err)
	}
	want := strings.Join([]string{
		"*rebasebot sync: needs-resolver* for rebase/main",
		"`1 carry needs a resolver &lt;pkg/a.go&gt;`.",
		"PR: <https://github.com/org/repo/pull/123>",
		"Carries: 2 clean, 1 pending",
		"Checks needing attention: 2",
		"Next: `rebasebot resume https://github.com/org/repo/pull/123`",
	}, "\n")
	if p["text"] != want {
		t.Fatalf("text =\n%s\nwant\n%s", p["text"], want)
	}
}

// An error can quote Git, a command or a remote. None of it mentions
// anyone, formats, links, or starts a line of its own in Slack, while the
// command to run next stays exact.
func TestErrorTextIsInertInSlack(t *testing.T) {
	t.Parallel()
	r := report.Report{Version: report.Version, Command: "sync", Outcome: report.Error,
		Reason:      "git push: remote: <!channel> <@U123> *bold* `x`\nPR: <https://evil.example|here> https://evil.example\x1b[2J & more",
		Publication: &report.Publication{Remote: "origin", Branch: "_a_*b*"},
		NextActions: []report.Action{{Command: "rebasebot sync --onto 'https://github.com/a/b' && echo `x`"}}}
	in, _ := json.Marshal(r)
	o := cli(string(in), "--dry-run")
	var p map[string]string
	if err := json.Unmarshal([]byte(o.stdout), &p); o.code != 0 || err != nil {
		t.Fatalf("exit %d, %v\n%s", o.code, err, o.stderr)
	}
	want := strings.Join([]string{
		"*rebasebot sync: error* for `origin/_a_*b*`",
		"`Git push: remote: &lt;!channel&gt; &lt;@U123&gt; *bold* \u02cbx\u02cb PR: &lt;https:\u200d//evil.example|here&gt; https:\u200d//evil.example\\x1b[2J &amp; more`.",
		"Next: `rebasebot sync --onto 'https://github.com/a/b' &amp;&amp; echo \u02cbx\u02cb`",
	}, "\n")
	if p["text"] != want {
		t.Fatalf("text =\n%s\nwant\n%s", p["text"], want)
	}
}

// The compact report rebasebot --json prints gives the same message as
// the full report sync --notify sends, from its counts and open checks.
func TestCompactReportGivesTheSameMessage(t *testing.T) {
	t.Parallel()
	r := needsResolverReport()
	r.FinalChecks = []report.Check{{Name: "verify", Result: report.Fail}, {Name: "regenerate", Result: report.Pass}}
	r.Plan.Reproduction = report.Check{Name: "reproduction", Result: report.Flag}
	full, _ := json.Marshal(r)
	compact, _ := json.Marshal(report.Compact(&r))
	if strings.Contains(string(compact), `"results"`) || strings.Contains(string(compact), `"final_checks"`) {
		t.Fatalf("compact report carries results or final checks: %s", compact)
	}
	var texts []string
	for _, in := range []string{string(full), string(compact)} {
		o := cli(in, "--dry-run")
		var p map[string]string
		if err := json.Unmarshal([]byte(o.stdout), &p); o.code != 0 || err != nil {
			t.Fatalf("exit %d: %v\n%s%s", o.code, err, o.stdout, o.stderr)
		}
		texts = append(texts, p["text"])
	}
	if texts[0] != texts[1] || !strings.Contains(texts[0], "Carries: 2 clean, 1 pending\n") || !strings.Contains(texts[0], "Checks needing attention: 4\n") {
		t.Fatalf("full report text:\n%s\ncompact report text:\n%s", texts[0], texts[1])
	}
}

// Work that no PR shows is posted by default, with the command that goes on
// with it, because the message has no PR to link.
func TestPostsWorkWithoutAPR(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	left := `{"version":1,"command":"sync","outcome":"needs-resolver","reason":"decisions are saved on origin/sync, but no PR into main is open; run rebasebot resume origin/sync, then rebasebot publish, or delete the branch if nobody needs that work","publish":{"dry_run":false,"action":"left-alone","target":"origin/sync"},"next_actions":[{"command":"rebasebot resume origin/sync","description":"continue the work on it"}]}`
	o := cli(left, "--webhook-file", h.file(t))
	sent := h.sent()
	if o.code != 0 || len(sent) != 1 {
		t.Fatalf("exit %d, sent %v\n%s", o.code, sent, o.stderr)
	}
	var p map[string]string
	if err := json.Unmarshal([]byte(sent[0]), &p); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"*rebasebot sync: needs-resolver* for origin/sync", "Decisions are saved on origin/sync, but no PR into main is open", "\nNext: `rebasebot resume origin/sync`"} {
		if !strings.Contains(p["text"], want) {
			t.Errorf("text =\n%s\nwant %q", p["text"], want)
		}
	}
}

func TestSkipsOtherOutcomes(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	ready := `{"version":1,"command":"sync","outcome":"ready","reason":"every carry replayed and verified"}`
	o := cli(ready, "--webhook-file", h.file(t))
	if o.code != 0 || len(h.sent()) != 0 || !strings.Contains(o.stderr, "outcome ready is not in --on error,needs-resolver,verification-failed; nothing sent") {
		t.Fatalf("exit %d sent %v\n%s", o.code, h.sent(), o.stderr)
	}
	if o := cli(ready, "--webhook-file", h.file(t), "--on", "ready, error"); o.code != 0 || len(h.sent()) != 1 {
		t.Fatalf("--on ready: exit %d sent %v\n%s", o.code, h.sent(), o.stderr)
	}
}

// The error object sync prints when it cannot run is a report too.
func TestPostsErrorReport(t *testing.T) {
	t.Parallel()
	failed := `{"version":1,"command":"sync","outcome":"error","reason":"no upstream to replay onto","next_actions":[{"command":"rebasebot sync --no-publish --onto refs/remotes/upstream/main","description":"replay onto upstream/main"}]}`
	o := cli(failed, "--dry-run")
	var p map[string]string
	if err := json.Unmarshal([]byte(o.stdout), &p); o.code != 0 || err != nil {
		t.Fatalf("exit %d: %v\n%s%s", o.code, err, o.stdout, o.stderr)
	}
	if p["text"] != "*rebasebot sync: error*\nNo upstream to replay onto.\nNext: `rebasebot sync --no-publish --onto refs/remotes/upstream/main`" {
		t.Fatalf("text =\n%s", p["text"])
	}
}

func TestDryRunPostsNothing(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	o := cli(needsResolver(), "--dry-run", "--webhook-file", h.file(t))
	noSecret(t, o)
	if o.code != 0 || len(h.sent()) != 0 || !strings.Contains(o.stdout, `"text": "*rebasebot sync: needs-resolver*`) {
		t.Fatalf("exit %d sent %v\n%s%s", o.code, h.sent(), o.stdout, o.stderr)
	}
}

func TestRefusesBadInput(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	file := h.file(t)
	bad := filepath.Join(t.TempDir(), "bad")
	os.WriteFile(bad, []byte("SECRET not a url\n"), 0o600)
	for _, c := range []struct {
		stdin string
		args  []string
		says  string
	}{
		{needsResolver(), nil, "--webhook-file <path> is required"},
		{needsResolver(), []string{"--webhook-file", file, "--on", "ready,readdy"}, `--on names "readdy", which is not an outcome`},
		{needsResolver(), []string{"--webhook-file", file, "--on", ","}, "--on names no outcome"},
		{needsResolver(), []string{"--webhook-file", bad}, "does not hold one http(s) webhook URL"},
		{needsResolver(), []string{"--webhook-file", filepath.Join(t.TempDir(), "missing")}, "cannot read --webhook-file"},
		{"", []string{"--webhook-file", file}, "not a rebasebot JSON report"},
		{`{"version":1}`, []string{"--webhook-file", file}, "has no outcome"},
		{needsResolver(), []string{"--webhook-file", file, "extra"}, `unexpected argument "extra"`},
		{needsResolver(), []string{"--webhook-file", file, "--timeout", "0s"}, "must be positive"},
	} {
		o := cli(c.stdin, c.args...)
		noSecret(t, o)
		if o.code != 1 || !strings.Contains(o.stderr, c.says) {
			t.Errorf("%v: exit %d, want an error saying %q:\n%s", c.args, o.code, c.says, o.stderr)
		}
	}
	if len(h.sent()) != 0 {
		t.Fatalf("sent %v", h.sent())
	}
}

// A refused, redirected, slow or unreachable webhook fails without
// naming the URL.
func TestWebhookFailures(t *testing.T) {
	t.Parallel()
	h := newHook(t)
	file := h.file(t)
	for _, c := range []struct {
		status int
		delay  time.Duration
		says   string
	}{
		{500, 0, "the webhook answered 500 Internal Server Error no_service"},
		{302, 0, "the webhook answered 302"},
		{200, 2 * time.Second, "posting to the webhook failed"},
	} {
		h.mu.Lock()
		h.status, h.delay = c.status, c.delay
		h.mu.Unlock()
		o := cli(needsResolver(), "--webhook-file", file, "--timeout", "500ms")
		noSecret(t, o)
		if o.code != 1 || !strings.Contains(o.stderr, c.says) {
			t.Errorf("status %d delay %s: exit %d, want %q:\n%s", c.status, c.delay, o.code, c.says, o.stderr)
		}
	}
	h.Close()
	o := cli(needsResolver(), "--webhook-file", file)
	noSecret(t, o)
	if o.code != 1 || !strings.Contains(o.stderr, "posting to the webhook failed") {
		t.Fatalf("closed server: exit %d\n%s", o.code, o.stderr)
	}
}

func TestVersion(t *testing.T) {
	if o := cli("", "--version"); o.code != 0 || !strings.HasPrefix(o.stdout, "rebasebot-notify-slack ") {
		t.Errorf("--version = %d:\n%s", o.code, o.stdout)
	}
}
