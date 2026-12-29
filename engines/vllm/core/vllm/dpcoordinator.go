// Original to blis-vllm.

package vllm

import (
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// The coordinator's waits, in microseconds (vllm/v1/engine/coordinator.py:172, 262-272@v0.20.0, the same at 3b3ffc97).
const (
	dpSettleUs = 50_000    // "at least 50ms to ensure we've received all stats for the current step"
	dpIdleUs   = 5_000_000 // where no rank's counts changed
)

// dpCoordinator is the process that tells the balancing clients how many requests each rank has (DPCoordinatorProc
// process_input_sockets). A rank reports its counts after a step that changed them; the coordinator publishes once no message
// has come for a while, and not sooner than interval after its last publication. So a request that follows another's end by a few
// milliseconds, as a closed-loop client's next one does, is placed by counts that still hold the finished one.
type dpCoordinator struct {
	interval int64
	counts   [][3]float64 // each rank's last report
	// previous are the counts before the reports of the step under way, published first where the ones before them were not yet
	// (last_step_counts); nil where there are none.
	previous [][3]float64
	changed  bool
	last     int64 // the last publication
	due      int64 // when the poll under way times out
}

func newDPCoordinator(ranks int, interval int64) *dpCoordinator {
	c := &dpCoordinator{interval: interval, counts: make([][3]float64, ranks)}
	c.poll(0)
	return c
}

// poll starts the wait for the next message at t.
func (c *dpCoordinator) poll(t int64) {
	wait, least := int64(dpIdleUs), int64(0)
	if c.changed {
		wait = c.interval
	}
	if c.previous == nil {
		least = dpSettleUs
	}
	c.due = t + max(least, wait-(t-c.last))
}

// advance publishes to lb what fell due by now.
func (c *dpCoordinator) advance(now engine.Time, publish func([][3]float64)) {
	for t := int64(now); c.due <= t; {
		counts := c.counts
		if c.previous != nil {
			counts, c.previous = c.previous, nil
		} else {
			c.changed = false
		}
		c.last = c.due
		publish(slices.Clone(counts))
		c.poll(c.due)
	}
}

// report takes the ranks' counts at the end of a step; a rank whose counts did not change sends none.
func (c *dpCoordinator) report(now engine.Time, counts [][3]float64) {
	same := func(a, b [3]float64) bool { return a[0] == b[0] && a[1] == b[1] }
	if slices.EqualFunc(c.counts, counts, same) {
		return
	}
	if c.changed {
		c.previous = c.counts
	}
	c.counts, c.changed = counts, true
	c.poll(int64(now))
}
