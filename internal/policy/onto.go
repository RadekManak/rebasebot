package policy

import (
	"cmp"
	"fmt"
	pathpkg "path"
	"strings"
	"unicode"
)

// Selector kinds an onto: setting can name.
const (
	LatestBranch = "latest-branch"
	LatestTag    = "latest-tag"
)

// Onto is a parsed onto: setting. Kind is LatestBranch or LatestTag with
// the glob in Pattern, or empty for a literal ref or commit in Ref.
type Onto struct {
	Kind    string
	Pattern string
	Ref     string
}

// ParseOnto reads an onto: value: latest-branch:<glob>, latest-tag:<glob>
// or a literal ref. A Git ref cannot contain a colon, so any other value
// with one is a mistyped selector.
func ParseOnto(s string) (Onto, error) {
	if strings.TrimSpace(s) == "" {
		return Onto{}, fmt.Errorf("onto must be latest-branch:<glob>, latest-tag:<glob> or a ref")
	}
	if strings.TrimSpace(s) != s || strings.IndexFunc(s, unicode.IsSpace) >= 0 || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return Onto{}, fmt.Errorf("onto %q contains whitespace; a ref or selector has none", s)
	}
	kind, glob, sel := strings.Cut(s, ":")
	if !sel {
		if strings.HasPrefix(s, "-") {
			return Onto{}, fmt.Errorf("onto %q starts with a dash, which no ref does", s)
		}
		if kind == LatestBranch || kind == LatestTag {
			return Onto{}, fmt.Errorf("onto %s needs a glob, as in %s:release-*", s, s)
		}
		return Onto{Ref: s}, nil
	}
	if kind != LatestBranch && kind != LatestTag {
		return Onto{}, fmt.Errorf("onto %q names no selector this build knows; use latest-branch:<glob>, latest-tag:<glob> or a ref, which has no colon", s)
	}
	if glob == "" {
		return Onto{}, fmt.Errorf("onto %s needs a glob after the colon, as in %s:release-*", s, kind)
	}
	if strings.HasPrefix(glob, "refs/") {
		return Onto{}, fmt.Errorf("onto %s matches names, not refs; drop the refs/... prefix, as in %s:release-*", s, kind)
	}
	if _, err := pathpkg.Match(glob, ""); err != nil {
		return Onto{}, fmt.Errorf("onto %s has an invalid glob: %v", s, err)
	}
	return Onto{Kind: kind, Pattern: glob}, nil
}

// Match reports whether name, a branch or tag name, matches the
// selector's glob.
func (o Onto) Match(name string) bool {
	ok, _ := pathpkg.Match(o.Pattern, name)
	return ok
}

// Latest returns the highest version among names, or empty for none.
func Latest(names []string) string {
	best := ""
	for _, n := range names {
		if best == "" || CompareVersions(n, best) > 0 {
			best = n
		}
	}
	return best
}

// version is a name split around its version, as versionStart finds it:
// release-4.20 has core [4 20], v1.2.0-rc.1 has core [1 2 0] and the
// pre-release rc.1.
type version struct {
	core []string
	pre  string
	ok   bool
}

// versionStart is where the first run of dotted numbers in name starts, or
// -1. A lone number that belongs to a word, such as the 8 of k8s-1.30.0 or
// the 3 of 3scale-2.15, gives way to a later run with a dot that follows a
// separator or a separator and a v. Build metadata, after a +, has no version.
func versionStart(name string) int {
	first := -1
	for i := 0; i < len(name); i++ {
		if name[i] == '+' && first >= 0 {
			break
		}
		if !isDigit(name[i]) {
			continue
		}
		start, dotted := i, false
		for ; i < len(name) && (isDigit(name[i]) || name[i] == '.' && i+1 < len(name) && isDigit(name[i+1])); i++ {
			dotted = dotted || name[i] == '.'
		}
		before := strings.TrimSuffix(name[:start], "v")
		apart := before == "" || strings.ContainsAny(before[len(before)-1:], "-_/")
		alone := apart && (i == len(name) || !isLetter(name[i]))
		if dotted && apart || first < 0 && (dotted || alone) {
			return start
		}
		if first < 0 {
			first = start
		}
	}
	return first
}

func parseVersion(name string) version {
	i := versionStart(name)
	if i < 0 {
		return version{}
	}
	rest := name[i:]
	var v version
	for {
		j := 0
		for j < len(rest) && isDigit(rest[j]) {
			j++
		}
		v.core = append(v.core, rest[:j])
		rest = rest[j:]
		if len(rest) < 2 || rest[0] != '.' || !isDigit(rest[1]) {
			break
		}
		rest = rest[1:]
	}
	// Build metadata never orders versions.
	rest, _, _ = strings.Cut(rest, "+")
	v.pre = strings.TrimLeft(rest, "-.")
	v.ok = true
	return v
}

// CompareVersions orders two branch or tag names by the version they
// hold, so release-4.20 is above release-4.9 and v1.10.0 above v1.9.0.
// Numbers compare numerically, a missing trailing number counts as 0,
// and a pre-release such as v1.2.0-rc.1 is below v1.2.0. A name without
// a number is below any name with one. Equal versions fall back to
// plain string order, so the result is total and deterministic.
func CompareVersions(a, b string) int {
	va, vb := parseVersion(a), parseVersion(b)
	if va.ok != vb.ok {
		if va.ok {
			return 1
		}
		return -1
	}
	if va.ok {
		for i := 0; i < max(len(va.core), len(vb.core)); i++ {
			x, y := "0", "0"
			if i < len(va.core) {
				x = va.core[i]
			}
			if i < len(vb.core) {
				y = vb.core[i]
			}
			if c := compareNumbers(x, y); c != 0 {
				return c
			}
		}
		switch {
		case va.pre == "" && vb.pre != "":
			return 1
		case va.pre != "" && vb.pre == "":
			return -1
		}
		if c := comparePre(va.pre, vb.pre); c != 0 {
			return c
		}
	}
	return strings.Compare(a, b)
}

// compareNumbers compares two runs of digits of any length.
func compareNumbers(x, y string) int {
	x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
	if c := cmp.Compare(len(x), len(y)); c != 0 {
		return c
	}
	return strings.Compare(x, y)
}

// comparePre orders pre-releases the way semantic versioning does, with
// identifiers split on dots and dashes and between letters and digits,
// so rc.10 and rc10 are both above rc.2: numbers below words, numbers by
// value, and a shorter list below a longer one it starts.
func comparePre(a, b string) int {
	xs, ys := identifiers(a), identifiers(b)
	for i := 0; i < min(len(xs), len(ys)); i++ {
		x, y := xs[i], ys[i]
		xn, yn := isDigit(x[0]), isDigit(y[0])
		var c int
		switch {
		case xn && yn:
			c = compareNumbers(x, y)
		case xn:
			c = -1
		case yn:
			c = 1
		default:
			c = strings.Compare(x, y)
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(xs), len(ys))
}

func identifiers(s string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(c rune) bool { return c == '.' || c == '-' }) {
		start := 0
		for i := 1; i <= len(f); i++ {
			if i == len(f) || isDigit(f[i]) != isDigit(f[i-1]) {
				out = append(out, f[start:i])
				start = i
			}
		}
	}
	return out
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
