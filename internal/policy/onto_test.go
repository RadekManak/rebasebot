package policy

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseOnto(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]Onto{
		"latest-branch:release-*":    {Kind: LatestBranch, Pattern: "release-*"},
		"latest-tag:v*":              {Kind: LatestTag, Pattern: "v*"},
		"latest-tag:v1.[0-9]*":       {Kind: LatestTag, Pattern: "v1.[0-9]*"},
		"refs/remotes/upstream/main": {Ref: "refs/remotes/upstream/main"},
		"main":                       {Ref: "main"},
		"0123456789abcdef":           {Ref: "0123456789abcdef"},
	} {
		got, err := ParseOnto(in)
		if err != nil || got != want {
			t.Errorf("ParseOnto(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for in, says := range map[string]string{
		"":                           "must be",
		" main":                      "whitespace",
		"latest-branch":              "needs a glob",
		"latest-tag:":                "needs a glob",
		"latest-tags:v*":             "no selector",
		"latest:v*":                  "no selector",
		"latest-branch:release-[":    "invalid glob",
		"latest-branch:refs/heads/*": "drop the refs/",
		"--all":                      "dash",
	} {
		if _, err := ParseOnto(in); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("ParseOnto(%q) = %v, want an error saying %q", in, err, says)
		}
	}
}

// Parse refuses a bad onto: with its line.
func TestParseOntoSetting(t *testing.T) {
	t.Parallel()
	for doc, line := range map[string]int{
		"onto: 'latest-tag:'\n":            1,
		"verify: [make]\nonto: latst:v*\n": 2,
		"onto: '  '\n":                     1,
	} {
		_, err := Parse([]byte(doc))
		var pe *Error
		if !errors.As(err, &pe) || pe.Line != line {
			t.Errorf("Parse(%q) = %v, want a policy error on line %d", doc, err, line)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	t.Parallel()
	ordered := []string{
		"main",
		"release-1.0",
		"release-4.9",
		"release-4.10",
		"release-4.20",
		"release-10.0",
	}
	tags := []string{
		"v0.9.0",
		"v1.2.0-alpha.1",
		"v1.2.0-alpha.2",
		"v1.2.0-beta",
		"v1.2.0-rc.1",
		"v1.2.0-rc.2",
		"v1.2.0-rc.10",
		"v1.2.0",
		"v1.9.0",
		"v1.10.0",
		"v1.10.1",
		"v2.0.0",
	}
	for _, want := range [][]string{ordered, tags} {
		got := slices.Clone(want)
		slices.Reverse(got)
		slices.SortFunc(got, CompareVersions)
		if !slices.Equal(got, want) {
			t.Errorf("sorted %v, want %v", got, want)
		}
	}
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2", "1.2.0", -1},   // same version: string order breaks the tie
		{"v1.2.0", "1.2.0", 1}, // prefixes do not change the version
		{"v1.2.0+build.5", "v1.2.0", 1},
		{"v1.2.0+build.5", "v1.2.0-rc.1", 1},
		{"v99999999999999999999.0", "v9.0", 1},
		{"release-4.20", "release-4.20", 0},
		{"k8s-1.30.0", "k8s-1.30.0-rc.1", 1}, // the text before the version holds a digit
		{"k8s-v1.30.0", "k8s-v1.9.0", 1},
		{"python3-1.2.0", "python3-1.2.0-rc.1", 1},
		{"go1.22.1", "go1.9.30", 1}, // the version follows a word
		{"go1.22", "go1.22-rc.1", 1},
		{"v2-1.5", "v1-2.5", 1},
		{"release5-rc.1", "release4-rc.2", 1},
		{"r2-rc.1", "r1-rc.3.0", 1}, // the numbers of a pre-release are no version
		{"r2+build.1.0", "r1+build.9.9", 1},
		{"c++-1.10.0", "c++-1.9.0", 1},
		{"3scale-2.15.0", "3scale-2.15.0-rc.1", 1}, // the text before the version starts with a digit
		{"v2ray-1.10.0", "v2ray-1.9.0", 1},
	} {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := CompareVersions(c.b, c.a); got != -c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.b, c.a, got, -c.want)
		}
	}
	if got := Latest([]string{"v1.9.0", "v1.10.0-rc.1", "v1.10.0", "v1.2.0"}); got != "v1.10.0" {
		t.Errorf("Latest = %s, want v1.10.0", got)
	}
	if got := Latest(nil); got != "" {
		t.Errorf("Latest(nil) = %q", got)
	}
}
