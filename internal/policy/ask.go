package policy

import (
	"context"
	"fmt"
	"time"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// Answer is one run of a command that reads a question on stdin and
// answers on stdout. Its Output holds the last lines of stderr alone.
type Answer struct {
	Result
	Stdout []byte
}

// Ask checks out commit as Run does and runs one step there once for each
// question, in order, with the question on stdin. The runs share the
// checkout, as verify commands do, and one timeout. A run that writes more
// than limit bytes to stdout is stopped. It returns one answer for each
// question; only a Passed one holds a complete reply.
func Ask(g git.Repo, commit string, st Step, in Inputs, questions [][]byte, limit int, timeout time.Duration) ([]Answer, error) {
	box, why := isolate(g, commit, in)
	defer box.remove()
	var out []Answer
	deadline := time.Now().Add(timeout)
	for _, q := range questions {
		if why != "" {
			out = append(out, Answer{Result: broken([]Step{st}, why)[0]})
			continue
		}
		left := time.Until(deadline)
		if left <= 0 {
			out = append(out, Answer{Result: Result{Command: st.Command, Status: TimedOut, ExitCode: -1,
				Detail: fmt.Sprintf("did not run: earlier runs of it used up the %s limit", timeout)}})
			continue
		}
		t := &talk{in: q, max: limit}
		res, err := box.ask(g, st, t, left)
		if err != nil {
			return nil, err
		}
		if res.Status == TimedOut {
			res.Detail = fmt.Sprintf("ran past the %s limit; its process group was killed", timeout)
		}
		out = append(out, Answer{Result: res, Stdout: t.out})
	}
	return out, nil
}

// talk is what one run reads on stdin and writes to stdout. It keeps at
// most max bytes and stops the command at the first byte past them.
type talk struct {
	in, out []byte
	max     int
	over    bool
	stop    context.CancelFunc
}

func (t *talk) Write(b []byte) (int, error) {
	if len(t.out)+len(b) > t.max {
		t.over = true
		t.stop()
		return 0, fmt.Errorf("more than %d bytes", t.max)
	}
	t.out = append(t.out, b...)
	return len(b), nil
}
