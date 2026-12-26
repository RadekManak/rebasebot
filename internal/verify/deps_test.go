package verify

import (
	"os/exec"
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
