//go:build go1.24

package regexp

import (
	"slices"
	"sync"
	"weak"
)

// stopped holds the patterns whose watch stopped while idle state was kept,
// so that turning keeping off arms their watches again even if no later
// search uses their engines. It holds them weakly: a pattern still goes
// with its engines when it becomes unreachable.
const trackStopped = true

// keptState is the state of engines whose watch stopped because idle state
// is kept. It passes touchDone, so their searches take the fast path:
// turning keeping off arms the watch through stopped, not through a search.
const keptState = engUsed | engWatched | engKept

var stopped struct {
	mu    sync.Mutex
	cores []weak.Pointer[core]
}

// keepStopped records c, whose watch is stopping because idle state is
// kept, and reports whether keeping is still on. If it is not, the caller
// arms the watch again.
func keepStopped(c *core) bool {
	stopped.mu.Lock()
	defer stopped.mu.Unlock()
	if !keepIdle.Load() {
		return false
	}
	p := stopped.cores
	if len(p) == cap(p) {
		// Drop the patterns that have gone, and leave room for at least as
		// many again as remain, so the list stays bounded by the live
		// patterns at a constant cost per entry.
		p = slices.DeleteFunc(p, func(w weak.Pointer[core]) bool { return w.Value() == nil })
		p = slices.Grow(p, len(p))
	}
	stopped.cores = append(p, weak.Make(c))
	return true
}

func setKeepIdle(keep bool) bool {
	stopped.mu.Lock()
	prev := keepIdle.Swap(keep)
	var p []weak.Pointer[core]
	if !keep {
		p, stopped.cores = stopped.cores, nil
	}
	stopped.mu.Unlock()
	for _, w := range p {
		if c := w.Value(); c != nil {
			if e := c.eng.Load(); e != nil {
				e.arm(c)
			}
		}
	}
	return prev
}
