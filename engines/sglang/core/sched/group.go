// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright 2023-2024 SGLang Team
// Derived from python/sglang/srt/managers/scheduler.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).
// Derived from python/sglang/srt/managers/scheduler_components/dp_attn.py at SGLang v1.0.0+c4af57ff93f3 (c4af57ff93f301846fa1da4c31f8523c08c7510d).

package sched

// group is what a scheduler that is one rank of an attention data-parallel group is told by the group, which sees every
// rank's batch (get_next_batch_to_run, _should_defer_prefill and prepare_mlp_sync_batch_raw).
type group struct {
	// deferred holds the coming iteration's prefill back for the prefill-decode interval, a chunked request's next chunk too.
	deferred bool
	// formed is the coming iteration up to its choice between the prefill and the decode; idle says a peer prefills and
	// this rank, with no prefill of its own, decodes nothing beside it.
	formed *formation
	idle   bool
}

// formation is an iteration's prefill, nil for none, and the running batch beside it.
type formation struct{ prefill, running *Batch }

// DeferPrefill sets whether the next iterations hold their prefill back (_should_defer_prefill under require_mlp_sync).
func (s *Scheduler) DeferPrefill(on bool) { s.group.deferred = on }

// FormPrefill begins the coming iteration, up to its prefill, and reports whether there is one. The next Launch goes on from
// there.
func (s *Scheduler) FormPrefill() (prefills bool, err error) {
	defer s.recoverRefusal(&err)
	s.recvRequests()
	prefill, running := s.formPrefill()
	if prefill == nil && running.IsEmpty() && len(s.recvPending) > 0 { // batchAfterPoll's second look
		s.running = running
		s.flushRecv()
		prefill, running = s.formPrefill()
	}
	s.group.formed = &formation{prefill, running}
	return prefill != nil, nil
}

// SitOut has the iteration FormPrefill began decode nothing, if on and it formed no prefill: with speculative decoding a rank
// runs the idle batch while a peer prefills, so that no step mixes the two (scheduler.py:4459-4471@c4af57ff; the same at
// v0.5.14).
func (s *Scheduler) SitOut(on bool) { s.group.idle = on }

// Extends reports whether the last iteration ran a prefill.
func (s *Scheduler) Extends() bool {
	return s.last != nil && (s.last.Mode == Extend || s.last.Mode == Mixed)
}
