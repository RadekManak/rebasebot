package policy

import (
	"os"
	"strings"
	"testing"
)

// The README lists every setting this build applies and names those it
// refuses.
func TestReadmeListsTheSettings(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	applies, rest, ok := strings.Cut(string(readme), "Any other setting stops the run")
	if !ok {
		t.Fatal("the README does not say what other settings do")
	}
	_, applies, _ = strings.Cut(applies, "This build applies")
	refuses, _, _ := strings.Cut(rest, "\n")
	for _, name := range supported {
		if !strings.Contains(applies, "`"+name+"`") {
			t.Errorf("the README does not list %s", name)
		}
	}
	for _, name := range unsupported {
		if !strings.Contains(refuses, "`"+name+"`") {
			t.Errorf("the README does not name %s, which this build refuses", name)
		}
	}
}
