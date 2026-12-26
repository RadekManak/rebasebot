package local

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openshift-eng/rebasebot/internal/forge"
	"github.com/openshift-eng/rebasebot/internal/report"
)

// Checks lists every check stored on head except the rebasebot check, by
// name. A stored check has finished: pass is success and anything else
// failure.
func (f *Forge) Checks(head string) ([]report.PRCheck, error) {
	es, err := os.ReadDir(filepath.Join(f.Dir, "checks", head))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []report.PRCheck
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
		ci := report.PRCheck{Name: c.Name, Status: forge.Completed, Conclusion: "failure", Summary: c.Summary}
		if c.Conclusion == forge.Pass {
			ci.Conclusion = "success"
		}
		out = append(out, ci)
	}
	slices.SortFunc(out, func(a, b report.PRCheck) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
