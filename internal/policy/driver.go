package policy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"github.com/openshift-eng/rebasebot/internal/git"
)

// DriverMarkerSize is what %L expands to: Git's default conflict marker
// size.
const DriverMarkerSize = "7"

// placeholders are Git's merge-driver placeholders a driver command may
// use. %O, %A and %B name temporary files, %P the conflicted path, %L the
// marker size and %% a literal %.
const placeholders = "OABPL%"

// scanPlaceholders returns each placeholder letter in command in order,
// with '%' for %%, or an error for an unknown or unfinished one.
func scanPlaceholders(command string) ([]byte, error) {
	var out []byte
	for i := 0; i < len(command); i++ {
		if command[i] != '%' {
			continue
		}
		if i+1 == len(command) {
			return nil, errors.New("driver ends in a lone %; write %% for a literal %")
		}
		c := command[i+1]
		if !strings.ContainsRune(placeholders, rune(c)) {
			return nil, fmt.Errorf("driver uses %%%c, which is not a merge-driver placeholder; use %%O, %%A, %%B, %%L, %%P, or %%%% for a literal %%", c)
		}
		if c != '%' && c != 'L' && i > 0 && (command[i-1] == '\\' || command[i-1] == '$') {
			return nil, fmt.Errorf("driver has %c right before %%%c; the quoted value would not stay one word", command[i-1], c)
		}
		out = append(out, c)
		i++
	}
	return out, nil
}

// substitute replaces each placeholder in command: %%, %L and the letters in
// values. Each value is single-quoted for sh, so a path with spaces,
// quotes, $ or backquotes stays one word and expands to nothing else.
func substitute(command string, values map[byte]string) string {
	var b strings.Builder
	for i := 0; i < len(command); i++ {
		if command[i] != '%' || i+1 == len(command) {
			b.WriteByte(command[i])
			continue
		}
		i++
		switch c := command[i]; c {
		case '%':
			b.WriteByte('%')
		case 'L':
			b.WriteString(DriverMarkerSize)
		default:
			b.WriteString(shellQuote(values[c]))
		}
	}
	return b.String()
}

// ShellWord writes s as one shell word for a command that a person pastes,
// quoted only where it has to be.
func ShellWord(s string) string {
	if s != "" && strings.IndexFunc(s, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./:@%+=,", c))
	}) < 0 {
		return s
	}
	return shellQuote(s)
}

// shellQuote quotes s as one POSIX sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// checkDriver refuses a driver command this build cannot run safely: an
// unknown placeholder, no %A for the merged result, a file placeholder
// that a quote, escape, comment or heredoc would change the meaning of,
// or a local script the scanner cannot name.
func checkDriver(command string) error {
	if strings.ContainsRune(command, 0) {
		return errors.New("driver contains a NUL byte")
	}
	letters, err := scanPlaceholders(command)
	if err != nil {
		return err
	}
	if !slices.Contains(letters, 'A') {
		return errors.New("driver never names %A, the file a merge driver overwrites with its result")
	}
	if err := unquotedPlaceholders(command); err != nil {
		return err
	}
	_, err = DriverScripts(command)
	return err
}

// filePlaceholders counts the placeholders in s, part of a command that
// scanPlaceholders accepts, that stand for a file or its path.
func filePlaceholders(s string) int {
	s = strings.ReplaceAll(s, "%%", "")
	return strings.Count(s, "%") - strings.Count(s, "%L")
}

// unquotedPlaceholders checks that every %O, %A, %B and %P is plain,
// unquoted text in a command argument, assignment or redirection, where
// its quoted value is exactly one word. Inside quotes, in a comment or in
// a heredoc the quoting would break.
func unquotedPlaceholders(command string) error {
	f, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(command), "")
	if err != nil {
		return fmt.Errorf("cannot parse driver %q as POSIX sh: %v", command, err)
	}
	got := 0
	word := func(w *syntax.Word) {
		if w == nil {
			return
		}
		for _, p := range w.Parts {
			if l, ok := p.(*syntax.Lit); ok {
				got += filePlaceholders(l.Value)
			}
		}
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CallExpr:
			for _, a := range n.Args {
				word(a)
			}
			for _, as := range n.Assigns {
				word(as.Value)
			}
		case *syntax.Redirect:
			if n.Hdoc == nil {
				word(n.Word)
			}
		}
		return true
	})
	if got != filePlaceholders(command) {
		return errors.New("driver names %O, %A, %B or %P inside quotes, a comment, a heredoc or an expansion; write each as plain unquoted text, since rebasebot quotes the value itself")
	}
	return nil
}

// DriverScripts returns the repository scripts a driver command runs
// directly, as References names them for verify commands. The
// placeholders stand for files outside the repository, so a driver that
// runs one as a script is refused, and so is one that makes one part of
// shell code, where a file's name could run commands.
func DriverScripts(command string) ([]string, error) {
	stand := map[byte]string{}
	for _, c := range []byte("OABP") {
		stand[c] = "rebasebot-driver/placeholder-" + string(c)
	}
	refs, err := scan(substitute(command, stand))
	if err != nil {
		return nil, fmt.Errorf("cannot tell which local scripts the driver runs: %w", err)
	}
	for c, s := range stand {
		if slices.Contains(refs.paths, s) {
			return nil, fmt.Errorf("driver runs %%%c as a program, but it names a file being merged, not a script in the destination", c)
		}
	}
	for _, code := range refs.inner {
		if strings.Contains(code, "rebasebot-driver/placeholder-") {
			return nil, errors.New("driver passes %O, %A, %B or %P to eval, sh -c or trap, which would evaluate the value again as shell code")
		}
	}
	return refs.paths, nil
}

// HasDrivers reports whether any rule runs a merge driver.
func (p Policy) HasDrivers() bool {
	return slices.ContainsFunc(p.Rules, func(r Rule) bool { return r.As == RuleDriver })
}

// Drivers runs a policy's merge drivers. Every driver runs in one fresh
// checkout of the destination commit, made on first use outside the
// caller's repository, so relative scripts and the files they import come
// from the destination and never from a carry or candidate. Close removes
// the checkout.
type Drivers struct {
	g       git.Repo
	dest    string
	pinned  map[string]Script
	timeout time.Duration
	cache   driverCache

	mu  sync.Mutex // guards box
	box *sandbox
	// watch tells whether a driver wrote to box. One that does may leave
	// files there for the next one to read, so from then on serial is set
	// and drivers run one at a time. warmed holds the driver commands that
	// already ran in box, so what they write only once is there.
	watch  *watch
	warmed map[string]bool
	serial bool
}

// NewDrivers prepares to run p's drivers from dest, p's destination
// commit, each under timeout.
func NewDrivers(g git.Repo, dest string, p Policy, timeout time.Duration) *Drivers {
	pinned := map[string]Script{}
	for _, s := range p.Scripts {
		pinned[s.Path] = s
	}
	return &Drivers{g: g, dest: dest, pinned: pinned, timeout: timeout, cache: driverCache{g: g}}
}

// Close removes the checkout.
func (d *Drivers) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.box != nil {
		d.box.remove()
		d.box, d.watch, d.warmed = nil, nil, nil
	}
}

// checkout returns the shared checkout, or why there is none.
func (d *Drivers) checkout() (*sandbox, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.box == nil {
		box, why := isolate(d.g, d.dest, Inputs{})
		if why != "" {
			box.remove()
			return nil, why
		}
		d.box = &box
	}
	return d.box, ""
}

// Merged is a driver's answer for one path. Clean means it exited 0 and
// Content is what it left in %A. Otherwise it exited 1 to 125 to say the
// conflict remains.
type Merged struct {
	Clean   bool
	Content []byte
	// OID is the blob MergeAll wrote Content to, or found in the cache,
	// where Content is empty.
	OID      string
	ExitCode int
	// Output holds the last lines the driver printed.
	Output []string
	// intact means the pinned scripts still matched after the run.
	intact bool
}

// DriverError is a driver that could not run or did not finish: a
// command that was not found or not executable, a signal, a timeout or
// a destination checkout that no longer matches its pins. A sync stops
// on it rather than leave the path for a resolver.
type DriverError struct {
	Rule   Rule
	Path   string
	Detail string
	Output []string
}

func (e *DriverError) Error() string {
	msg := fmt.Sprintf("the merge driver on %s line %d (%s) could not merge %s: %s", File, e.Rule.Line, e.Rule.Driver, e.Path, e.Detail)
	if len(e.Output) > 0 {
		msg += "\nIts last output:\n  " + strings.Join(e.Output, "\n  ")
	}
	return msg
}

// ErrDriverInterrupted reports that the caller was interrupted while a
// merge driver ran. Its process group was killed.
var ErrDriverInterrupted = errors.New("interrupted while running a merge driver; its processes were stopped")

// Merge runs rule's driver on path. base, ours and theirs are the three
// versions; ours is upstream's, and theirs is the carry's. Git's merge
// driver protocol applies: each version is written to a private file
// outside the checkout, the driver writes its result into %A, and its
// exit code says whether it merged. It is safe for concurrent use; what
// drivers that write to the shared checkout do to each other is for
// MergeAll to tell.
func (d *Drivers) Merge(rule Rule, path string, base, ours, theirs []byte) (Merged, error) {
	return d.merge(context.Background(), rule, path, base, ours, theirs)
}

func (d *Drivers) merge(ctx context.Context, rule Rule, path string, base, ours, theirs []byte) (Merged, error) {
	fail := func(detail string, out []string) (Merged, error) {
		return Merged{}, &DriverError{Rule: rule, Path: path, Detail: detail, Output: out}
	}
	scripts, err := d.scripts(rule.Driver)
	if err != nil {
		return fail(err.Error(), nil)
	}
	box, why := d.checkout()
	if why != "" {
		return fail(why, nil)
	}
	if why, err := onDisk(d.g, box.src, scripts); err != nil {
		return Merged{}, err
	} else if why != "" {
		return fail("the destination checkout no longer matches its pins: "+strings.Replace(why, "an earlier command", "an earlier driver", 1), nil)
	}
	dir, err := os.MkdirTemp(box.root, "merge-")
	if err != nil {
		return Merged{}, err
	}
	defer removeAll(dir)
	files := map[byte]string{'O': filepath.Join(dir, "base"), 'A': filepath.Join(dir, "ours"), 'B': filepath.Join(dir, "theirs")}
	for c, b := range map[byte][]byte{'O': base, 'A': ours, 'B': theirs} {
		if err := os.WriteFile(files[c], b, 0o600); err != nil {
			return Merged{}, err
		}
	}
	// Each run has its own TMPDIR, so drivers that run at once and use a
	// fixed name there stay apart.
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return Merged{}, err
	}
	values := map[byte]string{'O': files['O'], 'A': files['A'], 'B': files['B'], 'P': path}
	res, err := run(ctx, substitute(rule.Driver, values), box.src, filepath.Join(dir, "output"), tmp, nil, d.timeout)
	if errors.Is(err, ErrInterrupted) {
		return Merged{}, ErrDriverInterrupted
	} else if err != nil {
		return Merged{}, err
	}
	switch {
	case res.Status == TimedOut:
		return fail(res.Detail+"; set REBASEBOT_VERIFY_TIMEOUT to allow longer", res.Output)
	case res.Status == Broken:
		return fail("it could not start: "+res.Detail, res.Output)
	case res.Status == Failed && res.ExitCode < 0:
		return fail("it was "+res.Detail, res.Output)
	case res.Status == Failed && (res.ExitCode == 126 || res.ExitCode == 127):
		return fail(fmt.Sprintf("it exited %d, so its command was not found or not executable", res.ExitCode), res.Output)
	case res.Status == Failed && res.ExitCode >= 128:
		return fail(fmt.Sprintf("it exited %d, as a process killed by a signal does", res.ExitCode), res.Output)
	case res.Status == Failed:
		return Merged{ExitCode: res.ExitCode, Output: res.Output}, nil
	}
	merged, err := os.ReadFile(files['A'])
	if err != nil {
		return fail("it exited 0 but left no result in %A: "+err.Error(), res.Output)
	}
	why, err = onDisk(d.g, box.src, scripts)
	if err != nil {
		return Merged{}, err
	}
	return Merged{Clean: true, Content: merged, Output: res.Output, intact: why == ""}, nil
}

// scripts returns the pinned scripts a driver runs, or why it cannot run.
func (d *Drivers) scripts(command string) ([]Script, error) {
	paths, _ := DriverScripts(command)
	var out []Script
	for _, p := range paths {
		s, ok := d.pinned[p]
		if !ok {
			return nil, fmt.Errorf("cannot resolve %s in the destination", p)
		}
		out = append(out, s)
	}
	return out, nil
}
