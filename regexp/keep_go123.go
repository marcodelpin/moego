//go:build !go1.24

package regexp

// Before Go 1.24 there are no weak pointers to record the patterns whose
// watch stopped while idle state was kept, so turning keeping off leaves
// them to their next search that uses the engines.
const trackStopped = false

func keepStopped(c *core) bool { return keepIdle.Load() }

func setKeepIdle(keep bool) bool { return keepIdle.Swap(keep) }
