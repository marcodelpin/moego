//go:build !go1.24

package regexp

// Before Go 1.24 there are no weak pointers to record the patterns whose
// watch stopped while idle state was kept, so turning keeping off leaves
// them to their next search that uses the engines.
const trackStopped = false

// keptState is the state of engines whose watch stopped because idle state
// is kept. It fails touchDone, so their next search reaches touchSlow, which
// arms the watch again if keeping was turned off.
const keptState = 0

func keepStopped(c *core) bool { return keepIdle.Load() }

func setKeepIdle(keep bool) bool { return keepIdle.Swap(keep) }
