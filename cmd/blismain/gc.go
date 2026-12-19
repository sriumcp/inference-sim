package blismain

import (
	"os"
	"runtime/debug"
)

// The garbage collector's pacing for a simulation run. A run allocates steadily (requests, their
// token and latency lists, the router's scrapes) and frees little until it ends, so the default
// pacing (GOGC 100: collect each time the heap doubles) marks a growing live heap again and again
// for little reclaimed: a fifth of the CPU time of the bench's multi-instance runs. Collecting each
// time the heap grows five-fold (gcPercent) cuts that work; a soft memory limit (memoryLimit) of
// half the machine's memory keeps the heap bounded, as the collector runs as often as it must to
// stay under it. Neither changes a Result: the collector's timing is invisible to the simulation,
// which reads no wall clock and no memory statistic. A GOGC or GOMEMLIMIT the user sets wins.
const gcPercent = 400

// tuneGC applies gcPercent and memoryLimit unless the environment sets its own.
func tuneGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(gcPercent)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		if lim := memoryLimit(physicalMemory()); lim > 0 {
			debug.SetMemoryLimit(lim)
		}
	}
}

// memoryLimit is the soft heap limit for a machine with phys bytes of memory: half of it, or none
// (0) when the size is unknown.
func memoryLimit(phys uint64) int64 {
	if phys == 0 {
		return 0
	}
	return int64(min(phys/2, 1<<62))
}
