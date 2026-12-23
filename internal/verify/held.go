package verify

import (
	"maps"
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

// Restored lists the lines that orig deleted and that final, the landed tree,
// has again: more often than the destination dest, the new upstream onto, and
// both of their changes to the old upstream old put together. Held cannot
// show that on onto, which never had a line that an earlier carry added.
func (v *Verifier) Restored(orig Change, old, dest, onto, final string) (paths, lines []string, err error) {
	cs, err := changes(v.g, orig.Base, orig.Tree)
	if err != nil || len(cs) == 0 {
		return nil, nil, err
	}
	at := make([]string, len(cs))
	for i, c := range cs {
		at[i] = c.Path
	}
	var in [4][]entry
	for i, tree := range []string{old, dest, onto, final} {
		if in[i], err = entries(v.g, tree, at); err != nil {
			return nil, nil, err
		}
	}
	for i, c := range cs {
		var n [6]bag
		for j, e := range []entry{entryOf(c.OldMode, c.OldOID), entryOf(c.NewMode, c.NewOID), in[0][i], in[1][i], in[2][i], in[3][i]} {
			ls, err := v.text(e)
			if err != nil {
				return nil, nil, err
			}
			n[j] = counts(ls)
		}
		was, is, inOld, inDest, inOnto, inFinal := n[0], n[1], n[2], n[3], n[4], n[5]
		some := false
		for _, l := range slices.Sorted(maps.Keys(was)) {
			if was[l] > is[l] && !blank(l) && inFinal[l] > max(inDest[l], inOnto[l], inDest[l]+inOnto[l]-inOld[l]) {
				lines, some = append(lines, c.Path+": "+l), true
			}
		}
		if some {
			paths = append(paths, c.Path)
		}
	}
	return paths, lines, nil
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
