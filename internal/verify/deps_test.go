package verify

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The verifier must not share code with what it checks.
func TestVerifyImportsNeitherPlanNorReplay(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"/internal/plan", "/internal/replay", "/internal/engine"} {
			if strings.HasSuffix(dep, banned) {
				t.Errorf("internal/verify depends on %s", dep)
			}
		}
	}
}

// The verifier must read path rules through the one matcher replay uses.
// Packages that it imports use the matcher too, so only its own imports tell.
func TestVerifyImportsThePathMatcher(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(strings.Fields(string(out)), func(p string) bool { return strings.HasSuffix(p, "/internal/pathmatch") }) {
		t.Error("internal/verify does not import internal/pathmatch")
	}
}
