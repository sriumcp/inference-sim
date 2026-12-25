// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/managers/prefill_delayer.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package sched

import "slices"

// PrefillDelayer is SGLang's PrefillDelayer (managers/prefill_delayer.py:76@c4af57ff) without its token watermark: before a
// prefill, the attention data-parallel ranks compare notes, and a prefill only some of them could run waits, up to a number
// of passes, for the others to have one too, because every rank waits for the slowest rank's pass. A prefill all of them
// could run, a lone scheduler's among them, waits while there are fewer free seats than its recent batches took, or, under
// the queue trigger, fewer waiting requests than a share of the running ones.
type PrefillDelayer struct {
	// MaxPasses is prefill_delayer_max_delay_passes; MaxRunning is max_running_requests of one rank.
	MaxPasses, MaxRunning int
	// Queue is the queue trigger, nil without prefill_delayer_queue_min_ratio, and Most prefill_max_requests, nil where
	// unset, which caps the requests it waits for.
	Queue *QueueTrigger
	Most  *int

	delayed int     // the passes the present prefill has waited
	since   float64 // when it began to
	warm    bool
}

// QueueTrigger is the prefill delayer's wait for a longer queue.
type QueueTrigger struct {
	// Ratio is prefill_delayer_queue_min_ratio, and Seconds prefill_delayer_max_delay_ms, past which a prefill waits for
	// the queue no more.
	Ratio   float64 `json:"ratio"`
	Seconds float64 `json:"seconds"`
}

// short reports whether the queue is shorter than the trigger asks (prefill_delayer.py:282-303@c4af57ff).
func (d *PrefillDelayer) short(running, largest, waiting int, now float64) bool {
	if d.Queue == nil || d.delayed > 0 && now-d.since >= d.Queue.Seconds {
		return false
	}
	if d.Most != nil {
		largest = *d.Most
	}
	return waiting < min(int(float64(running)*d.Queue.Ratio), largest)
}

// newDelayer is the delayer a configuration asks for, nil for none.
func newDelayer(c Config) *PrefillDelayer {
	if c.PrefillDelayerPasses <= 0 {
		return nil
	}
	return &PrefillDelayer{MaxPasses: c.PrefillDelayerPasses, MaxRunning: c.MaxRunningRequests, Queue: c.PrefillDelayerQueue, Most: c.PrefillMaxRequests}
}

// NewDelayer is newDelayer for the ranks of a data-parallel group, and the configuration of one rank, which has none of its own.
func NewDelayer(c Config) (*PrefillDelayer, Config) {
	d := newDelayer(c)
	c.PrefillDelayerPasses = 0
	return d, c
}

// PrefillView is what one rank tells the others (PrefillDelayer._gather_info): whether it would admit a waiting request
// now, its running requests, and the largest of its recent prefill batches.
type PrefillView struct {
	Prefillable                    bool
	Running, MaxPrefillBS, Waiting int
}

// Allow is _negotiate_should_allow_prefill: whether the ranks may prefill in the pass that begins at now, in seconds.
func (d *PrefillDelayer) Allow(now float64, ranks ...PrefillView) bool {
	able, running, largest, waiting := 0, 0, 0, 0
	for _, v := range ranks {
		if !v.Prefillable {
			continue // a rank that does not ask reports zeros
		}
		able++
		running, largest, waiting = max(running, v.Running), max(largest, v.MaxPrefillBS), max(waiting, v.Waiting)
	}
	wait := false
	switch {
	case able == 0:
	case able < len(ranks):
		wait = true
	case d.MaxRunning-running < largest || d.short(running, largest, waiting, now):
		// Too few free seats for a full prefill batch, or too few requests to fill one: wait for more. The first time passes.
		wait = d.warm
		d.warm = true
	}
	if wait && d.delayed < d.MaxPasses-1 {
		if d.delayed == 0 {
			d.since = now
		}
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
	if s.running != nil && s.running.BatchIsFull && left == 0 && v.Running > 0 || s.allocatableReqs(v.Running, 0) <= 0 || s.awaitsSlots(v.Running) {
		return PrefillView{MaxPrefillBS: s.attempts.largest()}
	}
	v.Prefillable, v.Waiting = true, len(s.waiting)+len(s.recvPending)
	return v
}

// delayPrefill is PrefillDelayerSinglePassExecutor.negotiate_should_allow_prefill (prefill_delayer.py:430-461@c4af57ff) for a
// scheduler with no peers: whether the first request of the pass that could be admitted must wait. The answer holds for the
// pass.
func (a *adder) delayPrefill() bool {
	s := a.s
	if s.delayer == nil {
		return false
	}
	if !s.asked {
		s.asked = true
		s.delayed = !s.delayer.Allow(s.now, PrefillView{Prefillable: true, Running: len(a.running.Reqs), MaxPrefillBS: s.attempts.largest(), Waiting: len(s.waiting)})
	}
	return s.delayed
}

// SetNow tells the scheduler the time, in seconds, its next iteration begins.
func (s *Scheduler) SetNow(now float64) { s.now = now }

// HoldPrefill sets whether the next iterations admit waiting requests (the delayer's answer). A chunked request already
// begun goes on regardless.
func (s *Scheduler) HoldPrefill(hold bool) { s.prefillHeld = hold }
