package verify

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// spare holds a token for each helper at work. All verifiers share it, since
// callers run several of them at once, each on its own goroutine.
var spare = make(chan struct{}, max(1, min(runtime.NumCPU(), 8))-1)

// pathGrain is how many files a check gives each helper at least. A helper
// that reads files may have to start a process for it first.
const pathGrain = 4

// each calls do for every index below n, in any order, and returns when all
// calls have. The caller's goroutine works too. It gets a helper for every
// grain further indexes, as far as spare has room, so nested and concurrent
// calls never wait for one another.
func (v *Verifier) each(n, grain int, do func(i int)) {
	var next atomic.Int64
	work := func() {
		for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
			do(i)
		}
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for range min(cap(v.spare), (n-1)/grain) {
		select {
		case v.spare <- struct{}{}:
			wg.Go(func() {
				defer func() { <-v.spare }()
				work()
			})
		default: // No room: the others do the work.
		}
	}
	work()
}
