package main

import (
	"strings"
	"testing"
)

// The fork moved a module and patched its vendored copy in a commit of
// its own. A hand-made merge moved the module on and lost the patch. Every
// tree names another version, so the versions alone cannot tell the patch
// from the module's own changes, but the fork's history can.
func TestAuditShowsAVendoredPatchThatAMergeLost(t *testing.T) {
	t.Parallel()
	const patch = "func init() { verifyServerCertificate() }"
	r := newRepo(t)
	r.commit("base", vendoring("v1.0.0", nil))
	r.git("branch", "upstream")
	bumped := vendoring("v1.1.0", nil)
	r.commit("Move a to v1.1.0", bumped)
	r.commit("Verify the server's certificate in a", map[string]string{moduleA[1]: bumped[moduleA[1]] + patch + "\n"})
	r.git("checkout", "-q", "upstream")
	r.commit("Move a to v1.2.0", vendoring("v1.2.0", nil))
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--no-commit", "-s", "ours", "upstream")
	m := r.commit("Merge upstream", vendoring("v1.3.0", nil))

	if out := r.cli("audit", "--sync", m, "--onto", "upstream").stdout; !strings.Contains(out, patch) {
		t.Errorf("the audit does not show the lost patch:\n%s", out)
	}
}
