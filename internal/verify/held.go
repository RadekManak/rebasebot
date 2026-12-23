package verify

import (
	"slices"
)

// Held reports whether tree already has the whole change orig made, by
// the same two proofs Empty asks of a carry that replays to nothing. When
// it does not, the paths are where plain Git's replay of orig would
// change tree or conflicts with it.
func (v *Verifier) Held(orig Change, tree string) (bool, []string, error) {
	merged, clean, conflicted, err := gitMerge(v.g, orig.Base, tree, orig.Tree)
	if err != nil {
		return false, nil, err
	}
	if clean && merged == tree {
		absent, union, err := v.absent(orig, tree)
		for _, c := range union {
			absent = append(absent, c.Path)
		}
		return err == nil && len(absent) == 0, absent, err
	}
	cs, err := changes(v.g, tree, merged)
	if err != nil {
		return false, nil, err
	}
	for _, c := range cs {
		conflicted = append(conflicted, c.Path)
	}
	slices.Sort(conflicted)
	return false, slices.Compact(conflicted), nil
}

// Superseded reports whether nothing of orig was left to land: dest, a
// later tree of the same branch, holds none of the lines orig added, and
// final, the landed tree, holds no more copies than dest of any line orig
// deleted. A change that is not of lines, such as one of mode, is never
// superseded.
func (v *Verifier) Superseded(orig Change, dest, final string) (bool, error) {
	cs, err := changes(v.g, orig.Base, orig.Tree)
	if err != nil || len(cs) == 0 {
		return false, err
	}
	paths := make([]string, len(cs))
	for i, c := range cs {
		paths[i] = c.Path
	}
	inDests, err := entries(v.g, dest, paths)
	if err != nil {
		return false, err
	}
	inFinals, err := entries(v.g, final, paths)
	if err != nil {
		return false, err
	}
	added := false
	for i, c := range cs {
		q, err := v.quad([4]entry{entryOf(c.OldMode, c.OldOID), entryOf(c.NewMode, c.NewOID), inDests[i], inFinals[i]})
		if err != nil || q.same {
			return false, err
		}
		was, is, inDest, inFinal := counts(q.b), counts(q.c), counts(q.p), counts(q.r)
		moved := false
		for s, n := range is {
			if n > was[s] {
				if inDest[s] > 0 {
					return false, nil
				}
				added, moved = true, true
			}
		}
		for s, n := range was {
			if n > is[s] {
				if inFinal[s] > inDest[s] {
					return false, nil
				}
				moved = true
			}
		}
		if !moved {
			return false, nil
		}
	}
	return added, nil
}
