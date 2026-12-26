package pathmatch

import (
	"strings"
	"testing"
)

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		pattern string
		yes, no []string
	}{
		{"OWNERS", []string{"OWNERS"}, []string{"sub/OWNERS", "OWNERS_ALIASES", "owners"}},
		{"Makefile", []string{"Makefile"}, []string{"hack/Makefile"}},
		{"**/Dockerfile*", []string{"Dockerfile", "Dockerfile.rhel", "images/x/Dockerfile.ocp"}, []string{"Dockerfiles/x", "images/xDockerfile"}},
		{"vendor/**", []string{"vendor/a.go", "vendor/github.com/x/y.go"}, []string{"vendor", "a/vendor/b.go", "vendorx/a"}},
		{"openshift/manifests/**", []string{"openshift/manifests/01.yaml", "openshift/manifests/a/b.yaml"}, []string{"openshift/manifests", "openshift/x.yaml"}},
		{"a/**/b", []string{"a/b", "a/x/b", "a/x/y/b"}, []string{"a/x/c", "b"}},
		{"**", []string{"a", "a/b/c"}, nil},
		{"*.json", []string{"x.json", ".json"}, []string{"d/x.json"}},
		{"apps/*/i18n/*.json", []string{"apps/web/i18n/en.json"}, []string{"apps/web/x/i18n/en.json", "apps/web/i18n/en/x.json"}},
		{"go.su?", []string{"go.sum"}, []string{"go.su", "go.summ"}},
		{"file[0-9].txt", []string{"file1.txt"}, []string{"filea.txt"}},
		{"file[!0-9].txt", []string{"filea.txt"}, []string{"file1.txt"}},
		{"file[^0-9].txt", []string{"filea.txt"}, []string{"file1.txt"}},
		{`lit\*`, []string{"lit*"}, []string{"litx"}},
		{`[a-z\-0]`, []string{"m", "-", "0"}, []string{"M", "9"}},
		{`[\--0]`, []string{"-", ".", "0"}, []string{"a"}},
		{"[[!a]", []string{"[", "!", "a"}, []string{"^", "b"}},
		{"[a[!]", []string{"[", "!", "a"}, []string{"^", "b"}},
		{`[\][!a]x[!b]`, []string{"]xa", "!xc"}, []string{"^xa", "axb"}},
		{"[а-ё][!é-ü]", []string{"бa"}, []string{"бö", "zа"}},
		{".gitignore", []string{".gitignore"}, []string{"a/.gitignore"}},
	} {
		if err := Validate(c.pattern); err != nil {
			t.Errorf("%q: %v", c.pattern, err)
		}
		for _, p := range c.yes {
			if !Match(c.pattern, p) {
				t.Errorf("%q should match %q", c.pattern, p)
			}
		}
		for _, p := range c.no {
			if Match(c.pattern, p) {
				t.Errorf("%q should not match %q", c.pattern, p)
			}
		}
	}
}

func TestValidateFailsClosed(t *testing.T) {
	for _, c := range []struct{ pattern, want string }{
		{"", "must not be empty"},
		{"/OWNERS", "leading /"},
		{"vendor/", "ends in /"},
		{"a//b", "empty component"},
		{"./a", ". component"},
		{"a/../b", ".. component"},
		{"a**", "** must be a whole component"},
		{"**.go", "** must be a whole component"},
		{"[abc", "no closing ]"},
		{"a]", "] with no ["},
		{"[]", "no closing ]"},
		{"[!]", "no closing ]"},
		{"[z-a]", "invalid class"},
		{`[\z-a]`, "invalid class"},
		{`[a-\-]`, "invalid class"},
		{"[ü-é]", "invalid class"},
		{"[а-ёя-а]", "invalid class"},
		{"[0-9z-a]", "invalid class"},
		{"[a-z-0]", "invalid class"},
		{`end\`, "unescaped backslash"},
		{"a\x00b", "NUL"},
	} {
		err := Validate(c.pattern)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want an error containing %q", c.pattern, err, c.want)
		}
		if Match(c.pattern, "a") || Match(c.pattern, c.pattern) {
			t.Errorf("invalid %q matched", c.pattern)
		}
	}
}

func TestAny(t *testing.T) {
	ps := []string{"OWNERS", "vendor/**"}
	if !Any(ps, "vendor/x") || !Any(ps, "OWNERS") || Any(ps, "main.go") || Any(nil, "x") {
		t.Fatal("Any disagrees with Match")
	}
}
