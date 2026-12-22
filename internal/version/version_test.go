package version

import (
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	vcs := func(modified string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs.revision", Value: "97ca960f1b2c"}, {Key: "vcs.time", Value: "2026-12-22T02:40:12Z"}, {Key: "vcs.modified", Value: modified}}
	}
	for name, tc := range map[string]struct {
		release  string
		settings []debug.BuildSetting
		want     string
	}{
		"a release": {"v1.2.3", vcs("false"),
			"rebasebot v1.2.3\ncommit: 97ca960f1b2c, 2026-12-22T02:40:12Z\ngo: 1.27.5 linux/arm64\n"},
		"a changed checkout": {"v1.2.4-0.20261222024012-97ca960f1b2c+dirty", vcs("true"),
			"rebasebot v1.2.4-0.20261222024012-97ca960f1b2c+dirty\ncommit: 97ca960f1b2c with uncommitted changes, 2026-12-22T02:40:12Z\ngo: 1.27.5 linux/arm64\n"},
		"go install of a published version": {"v1.2.3", nil,
			"rebasebot v1.2.3\ncommit: not recorded\ngo: 1.27.5 linux/arm64\n"},
		"a linked worktree": {"(devel)", nil,
			"rebasebot development build\ncommit: not recorded\ngo: 1.27.5 linux/arm64\n"},
	} {
		info := &debug.BuildInfo{GoVersion: "go1.27.5", Main: debug.Module{Version: tc.release}, Settings: tc.settings}
		if got := text("rebasebot", info, "linux/arm64"); got != tc.want {
			t.Errorf("%s:\n%swant\n%s", name, got, tc.want)
		}
	}
	if got := Text("rebasebot"); !strings.Contains(got, "\ngo: "+strings.TrimPrefix(runtime.Version(), "go")) {
		t.Errorf("the running program: %s", got)
	}
}
