// Package pathmatch matches repository-relative paths against the glob
// patterns a repository policy declares. It is the one matcher policy
// rules, replay and verification share, so they agree on which paths a
// rule covers. It reads no files and imports nothing from the repository.
//
// A pattern is a slash-separated path relative to the repository root.
// Within one path component, * matches any run of characters, ? matches
// one character, [abc], [a-z] and [!a-z] (or [^a-z]) match one character
// of a class, and a backslash escapes the next character. None of these
// matches a slash. A component that is exactly ** matches zero or more
// whole components, and a trailing ** one or more, so vendor/** covers
// every path below vendor. A pattern without a slash matches only at the root:
// OWNERS is the root file, and **/OWNERS is every one.
package pathmatch

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// Validate reports why pattern is not a valid pattern, or nil.
func Validate(pattern string) error {
	switch {
	case pattern == "":
		return errors.New("a path pattern must not be empty")
	case strings.ContainsRune(pattern, 0):
		return errors.New("a path pattern must not contain a NUL byte")
	case strings.HasPrefix(pattern, "/"):
		return fmt.Errorf("path pattern %q must be relative to the repository root; remove the leading /", pattern)
	case strings.HasSuffix(pattern, "/"):
		return fmt.Errorf("path pattern %q ends in /; to cover a directory, write %s**", pattern, pattern)
	}
	for _, c := range strings.Split(pattern, "/") {
		switch {
		case c == "":
			return fmt.Errorf("path pattern %q has an empty component", pattern)
		case c == "." || c == "..":
			return fmt.Errorf("path pattern %q has a %s component; write the path from the repository root", pattern, c)
		case c == "**":
			continue
		case strings.Contains(c, "**"):
			return fmt.Errorf("path pattern %q uses ** inside a component; ** must be a whole component, as in vendor/** or **/Dockerfile*", pattern)
		}
		if err := component(c); err != nil {
			return fmt.Errorf("path pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// component checks one component's syntax. It is stricter than path.Match,
// which also accepts a ] with no [ and a range such as z-a.
func component(c string) error {
	for i := 0; i < len(c); i++ {
		switch c[i] {
		case '\\':
			if i++; i == len(c) {
				return errors.New("ends in an unescaped backslash")
			}
		case ']':
			return errors.New("has ] with no [")
		case '[':
			j := i + 1
			if j < len(c) && (c[j] == '!' || c[j] == '^') {
				j++
			}
			start := j
			for ; j < len(c) && (c[j] != ']' || j == start); j++ {
				if c[j] == '\\' {
					j++
				}
			}
			if j >= len(c) {
				return errors.New("has [ with no closing ]")
			}
			if _, err := path.Match(translate(c[i:j+1]), "x"); err != nil || backwards(c[start:j]) {
				return fmt.Errorf("has an invalid class %s", c[i:j+1])
			}
			i = j
		}
	}
	return nil
}

// backwards reports whether a class body has a range such as z-a, which
// path.Match accepts and never matches. It reads the body as path.Match
// does: an item is a character, escaped or not, optionally followed by -
// and the range's upper bound. The caller has already checked the body
// with path.Match, so every item is well formed.
func backwards(body string) bool {
	char := func(i int) (rune, int) {
		if body[i] == '\\' && i+1 < len(body) {
			i++
		}
		r, n := utf8.DecodeRuneInString(body[i:])
		return r, i + n
	}
	for i := 0; i < len(body); {
		var lo, hi rune
		lo, i = char(i)
		if i+1 < len(body) && body[i] == '-' {
			hi, i = char(i + 1)
			if lo > hi {
				return true
			}
		}
	}
	return false
}

// translate rewrites [!...] classes to path.Match's [^...]. Inside an open
// class, [ and ! are members like any other.
func translate(c string) string {
	if !strings.Contains(c, "[!") {
		return c
	}
	b := []byte(c)
	open := false
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == '\\':
			i++
		case open:
			open = b[i] != ']'
		case b[i] == '[':
			open = true
			if i+1 < len(b) && b[i+1] == '!' {
				b[i+1] = '^'
			}
		}
	}
	return string(b)
}

// Match reports whether name, a repository-relative path, matches
// pattern. An invalid pattern matches nothing; Validate it first.
func Match(pattern, name string) bool {
	if Validate(pattern) != nil || name == "" {
		return false
	}
	return match(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

// Any reports whether name matches any of patterns.
func Any(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

func match(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			// A trailing ** covers what is inside a directory, not the
			// directory's own name, so it needs at least one component.
			first := 0
			if len(rest) == 0 {
				first = 1
			}
			for k := first; k <= len(name); k++ {
				if match(rest, name[k:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(translate(pat[0]), name[0]); !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}
