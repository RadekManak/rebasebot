package git

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// The oldest Git whose merge-tree --stdin answers each merge at once.
// Before 2.49 it kept its answers until its input ended, so a replay
// waited forever. What else the callers need is older: merges of bare
// trees are from 2.45, merge-file --diff-algorithm from 2.44 and
// --object-id from 2.43, and --attr-source from 2.41.
const oldestMajor, oldestMinor = 2, 49

var numbered = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// Supported fails unless the git on PATH is one rebasebot works with. An
// older one would hang, or fail with a message that names no cause. It also
// refuses a REBASEBOT_GIT_TIMEOUT that sets no limit.
func Supported() error {
	if errTimeout != nil {
		return errTimeout
	}
	need := fmt.Sprintf("rebasebot needs Git %d.%d or newer on PATH", oldestMajor, oldestMinor)
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "version").Output()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("git version: timed out after %s", Timeout)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", need, err)
	}
	return supported(strings.TrimSpace(string(out)), need)
}

func supported(line, need string) error {
	m := numbered.FindStringSubmatch(line)
	if m == nil {
		return fmt.Errorf("%s, and git version printed %q", need, line)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < oldestMajor || major == oldestMajor && minor < oldestMinor {
		path, _ := exec.LookPath("git")
		return fmt.Errorf("%s; %s is %s", need, path, strings.TrimPrefix(line, "git version "))
	}
	return nil
}
