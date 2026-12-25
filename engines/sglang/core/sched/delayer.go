// Derived from python/sglang/srt/managers/prefill_delayer.py at SGLang v0.5.16 (fdebc938f7f4d16fe6b9f55dcd9a767cf0899ea1).

package sched

// PrefillDelayer is SGLang's PrefillDelayer (managers/prefill_delayer.py@v0.5.16) with its default settings (no token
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
// now, its running requests, and its largest prefill batch so far.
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
	switch {
	case able == 0:
	case able < len(ranks):
		if d.delayed < d.MaxPasses-1 {
			d.delayed++
			return false
		}
	case d.MaxRunning-running < largest:
		// Too few free seats for a full prefill batch: wait for more requests to finish. The first time passes.
		if d.warm {
			d.delayed++
			return false
		}
		d.warm = true
	}
	d.delayed = 0
	return true
}

// PrefillView is this rank's view before its next iteration.
func (s *Scheduler) PrefillView() PrefillView {
	v := PrefillView{MaxPrefillBS: s.maxPrefillBS}
	if len(s.waiting)+len(s.recvPending) == 0 {
		return v
	}
	left := 0 // requests that leave the running batch before the iteration admits any
	for _, b := range []*Batch{s.running, s.last} {
		if b == nil || b == s.last && b == s.running {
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
		return PrefillView{MaxPrefillBS: s.maxPrefillBS}
	}
	v.Prefillable = true
	return v
}

// HoldPrefill sets whether the next iterations admit waiting requests (the delayer's answer). A chunked request already
// begun goes on regardless.
func (s *Scheduler) HoldPrefill(hold bool) { s.prefillHeld = hold }
