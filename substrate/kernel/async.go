package latencykernel

import (
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// schedulerHost is the engine-core CPU work one step carries for its requests --
// Scheduler.schedule(), the SchedulerOutput send and update_from_output, which loop over
// the scheduled requests -- and how much of it the step exposes.
//
// Without async scheduling EngineCore.step runs schedule, execute and update_from_output
// in series (vllm/v1/engine/core.py:630-668), so all of it adds to the step. With it,
// step_with_batch_queue schedules the next batch and issues it with non_block=True while
// the current one runs on the device (core.py:670-760), so the host work hides behind the
// device and only the part longer than the step shows: max(host, device). The one-step
// admission and release lag async scheduling also brings is the simulator's to price; the
// kernel reports the resolved mode (Resolved().AsyncScheduling) for it.
func (k *Kernel) schedulerHost(b kernel.Batch, device time.Duration) time.Duration {
	host := time.Duration(float64(k.schedPerRequest) * float64(len(b.Reqs)))
	if !k.asyncScheduling {
		return host
	}
	if host > device {
		return host - device
	}
	return 0
}

// hostCoverOf is the host cover of one step (design section 9.4, VAL-12): the share of the
// step's device time under which its launch and dispatch host work can be issued. It is zero,
// and the step is host plus device as before, unless the engine schedules asynchronously and
// the registry carries host_cover_uncaptured. With async scheduling the engine prepares and
// issues the next step while the device runs the current one (EngineCore.step_with_batch_queue,
// vllm/v1/engine/core.py), so a step that dispatches ops from the host -- piecewise replay with
// eager regions between the pieces, or a step past the capture ceiling that runs with no graph --
// hides that dispatch under device work. A step that replays one FULL graph issues a single
// launch; it keeps cover zero, so its price is the one the per-chip launch entries were fitted
// on, byte for byte.
func (k *Kernel) hostCoverOf(b kernel.Batch) float64 {
	// A blocking launch waits for its kernel, so nothing is issued ahead (design: an engine that
	// issues every launch synchronously has cover 0, whatever entry exists).
	if !k.asyncScheduling || k.hostCoverUncaptured == 0 || k.launchBlocking > 0 {
		return 0
	}
	if k.graphDecode == graphModeFull && k.decodeGraphed(b) && b.PaddedTokens() <= k.captureTokens {
		return 0
	}
	return k.hostCoverUncaptured
}

// uncoveredHost is the host time a step exposes at a cover: host less cover times the device
// time already accumulated in per (every resource but the host), never below zero and never
// above host. The step is then never shorter than its longer part when cover is at most one.
func uncoveredHost(host time.Duration, per acct, cover float64) time.Duration {
	var device float64
	for i, v := range per[:numResources] {
		if i != idxHost && v > 0 {
			device += v
		}
	}
	u := host - time.Duration(cover*device*float64(time.Second))
	if u < 0 {
		return 0
	}
	return u
}
