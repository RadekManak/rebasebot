package verify

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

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
