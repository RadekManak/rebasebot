package local

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
)

// Checks lists every check stored on head except the rebasebot check, by
// name. A stored check has finished: pass is success and anything else
// failure.
func (f *Forge) Checks(head string) ([]forge.CICheck, error) {
	es, err := os.ReadDir(filepath.Join(f.Dir, "checks", head))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []forge.CICheck
	for _, e := range es {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || name == forge.CheckName {
			continue
		}
		c, err := f.Check(head, name)
		if err != nil {
			return nil, err
		}
		if c == nil {
			continue
		}
		ci := forge.CICheck{Name: c.Name, Status: forge.Completed, Conclusion: "failure", Summary: c.Summary}
		if c.Conclusion == forge.Pass {
			ci.Conclusion = "success"
		}
		out = append(out, ci)
	}
	slices.SortFunc(out, func(a, b forge.CICheck) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
