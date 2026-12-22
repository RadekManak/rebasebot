package policy

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Ask gives each question on stdin and keeps stdout apart from stderr,
// whole or not at all.
func TestAsk(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	g, _, _, sha := initTestRepo(t)
	in := Inputs{Onto: sha}
	ask := func(command string, limit int, timeout time.Duration, qs ...string) []Answer {
		t.Helper()
		var bs [][]byte
		for _, q := range qs {
			bs = append(bs, []byte(q))
		}
		as, err := Ask(g, sha, Step{Command: command}, in, bs, limit, timeout)
		if err != nil || len(as) != len(qs) {
			t.Fatalf("%s: %d answers, %v", command, len(as), err)
		}
		return as
	}

	as := ask(`cat; echo " $REBASEBOT_ONTO"; echo noise >&2; echo x >> n; wc -l < n >&2`, 100, time.Minute, "one", "two")
	if as[0].Status != Passed || string(as[0].Stdout) != "one "+sha+"\n" || string(as[1].Stdout) != "two "+sha+"\n" ||
		!slices.Equal(as[0].Output, []string{"noise", "1"}) || !slices.Equal(as[1].Output, []string{"noise", "2"}) {
		t.Fatalf("answers %+v", as)
	}
	// Exactly the limit is a reply; one byte more is not.
	if a := ask("printf 12345", 5, time.Minute, "")[0]; a.Status != Passed || string(a.Stdout) != "12345" {
		t.Errorf("at the limit: %+v", a)
	}
	if a := ask("printf 123456", 5, time.Minute, "")[0]; a.Status != Oversized || !strings.Contains(a.Detail, "more than 5 bytes") {
		t.Errorf("past the limit: %+v", a)
	}
	// A command that never reads a long question, or ignores SIGPIPE, is
	// still bounded.
	if a := ask("exit 0", 5, time.Minute, strings.Repeat("q", 1<<20))[0]; a.Status != Passed {
		t.Errorf("unread stdin: %+v", a)
	}
	start := time.Now()
	if a := ask("trap '' PIPE; while :; do echo spam; done", 5, time.Minute, "")[0]; a.Status != Oversized {
		t.Errorf("endless output: %+v", a)
	}
	if a := ask("echo ok; setsid sleep 30 & exit 0", 100, time.Minute, "")[0]; a.Status != Broken || !strings.Contains(a.Detail, "kept its stdout or stdin open") {
		t.Errorf("escaped child: %+v", a)
	}
	// One limit covers every question.
	late := ask("echo part; sleep 30", 100, time.Second, "a", "b", "c")
	for i, a := range late {
		if a.Status != TimedOut || !strings.Contains(a.Detail, "1s limit") {
			t.Errorf("answer %d past the limit: %+v", i, a)
		}
	}
	if took := time.Since(start); took > 25*time.Second {
		t.Errorf("took %s", took)
	}
	if as, err := Ask(g, strings.Repeat("0", 40), Step{Command: "true"}, Inputs{}, [][]byte{nil, nil}, 5, time.Minute); err != nil || len(as) != 2 || as[1].Status != Broken {
		t.Errorf("no checkout: %+v %v", as, err)
	}
	if es, err := os.ReadDir(tmp); err != nil || len(es) != 0 {
		t.Errorf("left behind %v (%v)", es, err)
	}
}
