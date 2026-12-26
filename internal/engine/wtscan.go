package engine

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/openshift-eng/rebasebot/internal/git"
	"github.com/openshift-eng/rebasebot/internal/replay"
)

// stageIndex holds parsed entries from `git ls-files -z --stage`.
type stageIndex struct {
	tracked      map[string]struct{}
	unmerged     []string
	links        map[string]map[string]string
	hasSubmodule bool
}

// parseStageIndex parses the NUL-terminated output of `git ls-files -z --stage`.
func parseStageIndex(out []byte) stageIndex {
	// Estimate capacity to minimize map growth on large repositories.
	est := bytes.Count(out, []byte{0})
	si := stageIndex{
		tracked: make(map[string]struct{}, est),
		links:   map[string]map[string]string{},
	}
	for len(out) > 0 {
		var rec []byte
		if idx := bytes.IndexByte(out, 0); idx >= 0 {
			rec = out[:idx]
			out = out[idx+1:]
		} else {
			rec = out
			out = nil
		}
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		meta := string(rec[:tab])
		p := string(rec[tab+1:])
		si.tracked[p] = struct{}{}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		if f[0] == "160000" {
			si.hasSubmodule = true
		}
		if f[2] != "0" {
			si.unmerged = replay.AppendNew(si.unmerged, p)
			if f[0] == "160000" {
				if si.links[p] == nil {
					si.links[p] = map[string]string{}
				}
				si.links[p][f[2]] = f[1]
			}
		}
	}
	return si
}

// walkWorktreeFiles collects every non-directory relative path (slash-separated)
// in dir in parallel using os.ReadDir. It skips the root .git entry and returns
// ok=false if any subdirectory contains a .git entry, if any read fails, or on
// non-Linux platforms where case-folding or unicode normalization may differ
// from Git's index rules. Callers fall back to `git ls-files -z --others`
// whenever ok is false or any returned path is absent from the index.
func walkWorktreeFiles(dir string) ([]string, bool) {
	if runtime.GOOS != "linux" {
		return nil, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var rootFiles []string
	var subDirs []string
	for _, e := range entries {
		name := e.Name()
		if name == ".git" {
			continue
		}
		isDir, ok := entryIsDir(filepath.Join(dir, name), e)
		if !ok {
			return nil, false
		}
		if isDir {
			subDirs = append(subDirs, name)
		} else {
			rootFiles = append(rootFiles, name)
		}
	}
	if len(subDirs) == 0 {
		return rootFiles, true
	}
	workers := min(len(subDirs), max(1, min(runtime.NumCPU(), 8)))
	ch := make(chan string, len(subDirs))
	for _, d := range subDirs {
		ch <- d
	}
	close(ch)
	chunks := make([][]string, workers)
	var (
		mu     sync.Mutex
		failed bool
		wg     sync.WaitGroup
	)
	isFailed := func() bool {
		mu.Lock()
		f := failed
		mu.Unlock()
		return f
	}
	fail := func() {
		mu.Lock()
		failed = true
		mu.Unlock()
	}
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			var local []string
			stack := make([]string, 0, 32)
			for top := range ch {
				if isFailed() {
					return
				}
				stack = append(stack[:0], top)
				for len(stack) > 0 {
					if isFailed() {
						return
					}
					rel := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					fullDir := filepath.Join(dir, rel)
					des, err := os.ReadDir(fullDir)
					if err != nil {
						fail()
						return
					}
					for _, de := range des {
						name := de.Name()
						if name == ".git" {
							fail()
							return
						}
						childRel := rel + "/" + name
						isDir, ok := entryIsDir(filepath.Join(fullDir, name), de)
						if !ok {
							fail()
							return
						}
						if isDir {
							stack = append(stack, childRel)
						} else {
							local = append(local, childRel)
						}
					}
				}
			}
			chunks[w] = local
		}(w)
	}
	wg.Wait()
	if failed {
		return nil, false
	}
	total := len(rootFiles)
	for _, c := range chunks {
		total += len(c)
	}
	out := make([]string, 0, total)
	out = append(out, rootFiles...)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return out, true
}

func entryIsDir(full string, de fs.DirEntry) (bool, bool) {
	t := de.Type()
	if t == 0 {
		// Filesystem returned DT_UNKNOWN; fall back to Lstat (never follows symlinks).
		fi, err := os.Lstat(full)
		if err != nil {
			return false, false
		}
		return fi.IsDir(), true
	}
	return t.IsDir(), true
}

// allFilesTracked reports whether every file in diskFiles is present in si.tracked
// and si contains no submodule gitlinks. When true, `git ls-files -z --others` is
// guaranteed to return empty output.
func allFilesTracked(si stageIndex, diskFiles []string, walkOK bool) bool {
	if !walkOK || si.hasSubmodule || len(diskFiles) > len(si.tracked) {
		return false
	}
	for _, p := range diskFiles {
		if _, ok := si.tracked[p]; !ok {
			return false
		}
	}
	return true
}

// worktreeOthers returns the exact output of `git ls-files -z --others`,
// skipping the git subprocess when a parallel filesystem walk against si
// proves that no untracked files or nested repositories exist.
func worktreeOthers(wg git.Repo, si stageIndex, diskFiles []string, walkOK bool) ([]byte, error) {
	if allFilesTracked(si, diskFiles, walkOK) {
		return nil, nil
	}
	return wg.Run(nil, []string{"ls-files", "-z", "--others"})
}
