package verify

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The verifier must not share code with what it checks, and it must
// read path rules through the one matcher replay uses, so both agree on
// which paths are owned.
func TestVerifyImportsNeitherPlanNorReplay(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	deps := strings.Fields(string(out))
	for _, dep := range deps {
		for _, banned := range []string{"/internal/plan", "/internal/replay", "/internal/engine"} {
			if strings.HasSuffix(dep, banned) {
				t.Errorf("internal/verify depends on %s", dep)
			}
		}
	}
	if !slices.ContainsFunc(deps, func(d string) bool { return strings.HasSuffix(d, "/internal/pathmatch") }) {
		t.Errorf("internal/verify does not use internal/pathmatch")
	}
}
