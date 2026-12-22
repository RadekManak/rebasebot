package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSupported(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := Supported(); err == nil || !strings.Contains(err.Error(), "needs Git 2.49 or newer on PATH: ") {
		t.Errorf("without git: %v", err)
	}
	fake := filepath.Join(bin, "git")
	for line, want := range map[string]string{
		"git version 2.49.0":                 "",
		"git version 2.52.1.windows.1":       "",
		"git version 2.50.1 (Apple Git-155)": "",
		"git version 3.0.0-rc1":              "",
		"git version 2.48.2":                 "rebasebot needs Git 2.49 or newer on PATH; " + fake + " is 2.48.2",
		"git version 2.39.5 (Apple Git-154)": "rebasebot needs Git 2.49 or newer on PATH; " + fake + " is 2.39.5 (Apple Git-154)",
		"git version 1.99.0":                 "rebasebot needs Git 2.49 or newer on PATH; " + fake + " is 1.99.0",
		"hub version 2.60.0":                 `rebasebot needs Git 2.49 or newer on PATH, and git version printed "hub version 2.60.0"`,
	} {
		if err := os.WriteFile(fake, []byte("#!/bin/sh\necho '"+line+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		got := ""
		if err := Supported(); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}
