package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func git(dir string, input string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(s string) bool {
		key, _, _ := strings.Cut(s, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX":
			return true
		}
		return false
	})
	out, err := cmd.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}

func production(path string) bool {
	if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return false
		}
	}
	return true
}

func check(dir, rev string) ([]string, error) {
	top, err := git(dir, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	root := strings.TrimSuffix(string(top), "\n")
	commit, err := git(root, "", "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("invalid base revision %q: %w", rev, err)
	}
	base, err := readBase(root, strings.TrimSpace(string(commit)))
	if err != nil {
		return nil, fmt.Errorf("base %s: %w", rev, err)
	}
	listed, err := git(root, "", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	paths := strings.Split(string(listed), "\x00")
	slices.Sort(paths)
	var problems []string
	for _, path := range slices.Compact(paths) {
		if !production(path) {
			continue
		}
		filename := filepath.Join(root, path)
		info, err := os.Lstat(filename)
		if errors.Is(err, os.ErrNotExist) {
			continue // unstaged deletion
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		src, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		current, err := measureFile(path, src)
		if err != nil {
			return nil, err
		}
		var old fileMetrics
		if source, ok := base[path]; ok {
			old, err = measureFile(path, source)
			if err != nil {
				return nil, fmt.Errorf("base %s: %w", rev, err)
			}
		}
		problems = append(problems, compare(path, current, old)...)
	}
	return problems, nil
}

// Send object IDs to cat-file so that paths containing newlines or tabs stay
// out of its line-oriented input and no checkout of the base is needed.
func readBase(root, commit string) (map[string][]byte, error) {
	tree, err := git(root, "", "ls-tree", "-rz", commit)
	if err != nil {
		return nil, err
	}
	var paths []string
	var ids strings.Builder
	for entry := range strings.SplitSeq(string(tree), "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		mode, oid, _ := strings.Cut(meta, " blob ")
		if (mode == "100644" || mode == "100755") && production(path) {
			paths = append(paths, path)
			ids.WriteString(oid + "\n")
		}
	}
	data, err := git(root, ids.String(), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	base := make(map[string][]byte, len(paths))
	for _, path := range paths {
		header, body, _ := bytes.Cut(data, []byte{'\n'})
		_, sizeText, _ := strings.Cut(string(header), " blob ")
		size, err := strconv.Atoi(sizeText)
		if err != nil || size < 0 || size >= len(body) || body[size] != '\n' {
			return nil, fmt.Errorf("invalid git cat-file record for %q", path)
		}
		base[path] = body[:size]
		data = body[size+1:]
	}
	return base, nil
}
