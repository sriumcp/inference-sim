// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/managers/prefill_delayer.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package sched

import "slices"

// PrefillDelayer is SGLang's PrefillDelayer (managers/prefill_delayer.py:76@c4af57ff) with its default settings (no token
// watermark, no queue trigger): before a prefill, the attention data-parallel ranks compare notes, and a prefill only some
// of them could run waits, up to a number of passes, for the others to have one too, because every rank waits for the
// slowest rank's pass.
type PrefillDelayer struct {
	// MaxPasses is prefill_delayer_max_delay_passes; MaxRunning is max_running_requests of one rank.
	MaxPasses, MaxRunning int

	delayed int // the passes the present prefill has waited
	warm    bool
}

// PrefillView is what one rank tells the others (PrefillDelayer._gather_info): whether it would admit a waiting request
// now, its running requests, and the largest of its recent prefill batches.
type PrefillView struct {
	Prefillable           bool
	Running, MaxPrefillBS int
}

// Allow is _negotiate_should_allow_prefill: whether the ranks may prefill in this pass.
func (d *PrefillDelayer) Allow(ranks []PrefillView) bool {
	able, running, largest := 0, 0, 0
	for _, v := range ranks {
		if !v.Prefillable {
			continue // a rank that does not ask reports zeros
		}
		able++
		running, largest = max(running, v.Running), max(largest, v.MaxPrefillBS)
	}
	wait := false
	switch {
	case able == 0:
	case able < len(ranks):
		wait = true
	case d.MaxRunning-running < largest:
		// Too few free seats for a full prefill batch: wait for more requests to finish. The first time passes.
		wait = d.warm
		d.warm = true
	}
	if wait && d.delayed < d.MaxPasses-1 {
		d.delayed++
		return false
	}
	d.delayed = 0
	return true
}

// recentAttempts is RecentPrefillBatchSizeTracker (managers/prefill_delayer.py:26@c4af57ff): the sizes of the last
// attemptWindow prefills a rank tried. A pass with nothing to prefill is no attempt and ages nothing.
type recentAttempts struct {
	size [attemptWindow]int
	next int
}

// attemptWindow is SGLANG_PREFILL_DELAYER_MAX_PREFILL_BS_WINDOW_SIZE's default.
const attemptWindow = 16

func (r *recentAttempts) observe(size int) {
	r.size[r.next] = size
	r.next = (r.next + 1) % attemptWindow
}

func (r *recentAttempts) largest() int { return slices.Max(r.size[:]) }

// refusedAttempt is _estimate_attempted_prefill_bs (:407@c4af57ff): the size a prefill the delayer refused counts with,
// the waiting requests that have a seat.
func (s *Scheduler) refusedAttempt(waiting, running int) int {
	return min(max(waiting, 1), max(s.cfg.MaxRunningRequests-running, 1))
}

// PrefillView is this rank's view before its next iteration.
func (s *Scheduler) PrefillView() PrefillView {
	v := PrefillView{MaxPrefillBS: s.attempts.largest()}
	if len(s.waiting)+len(s.recvPending) == 0 {
		return v
	}
	left := 0 // requests that leave the running batch before the iteration admits any
	batches := []*Batch{s.running}
	if s.last != s.running { // after a decode pass the last batch is the running one
		batches = append(batches, s.last)
	}
	for _, b := range batches {
		if b == nil {
			continue
		}
		for _, r := range b.Reqs {
			if r.Finished() {
				left++
			} else {
				v.Running++
			}
		}
	}
	if s.running != nil && s.running.BatchIsFull && left == 0 && v.Running > 0 || s.allocatableReqs(v.Running, 0) <= 0 {
		return PrefillView{MaxPrefillBS: s.attempts.largest()}
	}
	v.Prefillable = true
	return v
}

// HoldPrefill sets whether the next iterations admit waiting requests (the delayer's answer). A chunked request already
// begun goes on regardless.
func (s *Scheduler) HoldPrefill(hold bool) { s.prefillHeld = hold }
