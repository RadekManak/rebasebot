package policy

import (
	"os"
	"strings"
	"testing"
)

// The README lists every setting this build applies.
func TestReadmeListsTheSettings(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	applies, _, ok := strings.Cut(string(readme), "Any other setting stops the run")
	if !ok {
		t.Fatal("the README does not say what other settings do")
	}
	_, applies, _ = strings.Cut(applies, "This build applies")
	for _, name := range supported {
		if !strings.Contains(applies, "`"+name+"`") {
			t.Errorf("the README does not list %s", name)
		}
	}
}
