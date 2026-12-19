// Original to blis-vllm.

package sched

import "errors"

// SetFast turns on the event-driven decode path (RFC "delta engine contract", H3). It changes no
// decision: every step schedules, allocates, preempts and admits exactly as the per-step path
// does. It changes how the step is evaluated:
//
//   - Output.Scheduled is not built; its readers take Output.Tokens, aligned with Order;
//   - a running request whose step is a one-token decode with no allocation event
//     (quietDecode) is scheduled without the per-request body that would only confirm it.
//
// Not in vLLM, whose scheduler always walks the body: the departure is in evaluation order only.
// A scheduler with a KV connector keeps the per-step path, since connectors read
// Output.Scheduled.
func (s *Scheduler) SetFast(on bool) error {
	if on && s.connector != nil {
		return errors.New("sched: the event-driven decode path does not run with a KV connector")
	}
	s.fast = on
	return nil
}

// Fast reports whether the event-driven decode path is on.
func (s *Scheduler) Fast() bool { return s.fast }

// QuietDecodes is how many one-token decodes the event-driven path has scheduled without the
// per-request body: what a test reads to know the path ran.
func (s *Scheduler) QuietDecodes() int { return s.quietDecodes }

// setScheduled records that the step schedules numNew tokens of r: num_scheduled_tokens[r] =
// num_new_tokens.
func (s *Scheduler) setScheduled(out *Output, r *Request, numNew int) {
	r.schedNew = numNew
	if out.Scheduled != nil {
		out.Scheduled[r.ID] = numNew
	}
}

// quietDecode reports whether the running loop's body for r would schedule exactly one token
// and change nothing but the step's counters (sched/scheduler.py:817-1087@3b3ffc97). Each
// condition answers one branch of that body:
//
//   - not finished in flight (needs no more steps), not held by the pipeline's decode cadence,
//     and not a prefill chunk (the DP balancer defers only those);
//   - one new token: num_tokens_with_spec + placeholders - num_computed is 1, which no
//     long-prefill cap, budget (the loop runs only with budget left) or max_model_len cap lowers,
//     and which the prefill lookahead reservation leaves at 1;
//   - no Mamba split, no connector table, no speculative tokens or drafts to note;
//   - an Allocate that is a no-op (kv.Manager.DecodeQuiet, recorded at its last call).
func (s *Scheduler) quietDecode(r *Request) bool {
	if r.IsPrefillChunk || len(r.SpecTokens) > 0 || s.currentStep < r.nextDecodeStep || r.needsNoMoreSteps() {
		return false
	}
	if s.connector != nil || s.mamba.Needed() || s.cfg.Spec.Lookahead > 0 {
		return false
	}
	c := r.NumComputed
	if r.numTokensWithSpec()+r.Placeholders-c != 1 || s.cfg.MaxModelLen-c-1 < 1 ||
		s.reservePrefillLookahead(r, c, 1) != 1 {
		return false
	}
	return c+1 < r.quietMain && c-r.numInFlight < r.quietProcessed
}

// quietVerify is quietDecode for a speculating scheduler on the event-driven path: the tokens the
// running loop's body would schedule for r, a verify of its drafts or a decode, when that body
// would change nothing but the step's counters and the drafts it notes, and zero otherwise. Each
// condition answers one branch of the body (sched/scheduler.py:817-1087@3b3ffc97):
//
//   - not a prefill chunk, which sets the step's prefill flag (the loop passes over a request
//     finished in flight or held by the pipeline's decode cadence before it asks);
//   - numNew, num_tokens_with_spec + placeholders - num_computed, is lowered by no cap: the
//     long-prefill threshold, the token budget, the input budget less the draft slots,
//     max_model_len (one slot is the sampled token's), the prefill lookahead reservation;
//   - no Mamba split and no connector table;
//   - an Allocate of numNew tokens and the drafter's lookahead that is a no-op
//     (kv.Manager.DecodeQuiet: its bounds hold for any count of main-model tokens below them).
//
// The drafts the body notes (noteSpecDecode) are noted by the caller as the body notes them.
func (s *Scheduler) quietVerify(r *Request, tokenBudget, inputLeft, threshold int) int {
	if !s.fast || s.cfg.Spec.NumTokens == 0 {
		return 0
	}
	// The loop has already passed over a request finished in flight or held by the cadence.
	if r.IsPrefillChunk || s.connector != nil || s.mamba.Needed() {
		return 0
	}
	c := r.NumComputed
	n := r.numTokensWithSpec() + r.Placeholders - c
	if n < 1 || 0 < threshold && threshold < n || n > tokenBudget || n > inputLeft || n > s.cfg.MaxModelLen-c-1 ||
		s.reservePrefillLookahead(r, c, n) != n {
		return 0
	}
	if c+n < r.quietMain && c-r.numInFlight < r.quietProcessed {
		return n
	}
	return 0
}

// noteSpecDecode is the running loop body's speculative decode (sched/scheduler.py:1047-1063@3b3ffc97):
// the drafts this step verifies are those beyond the request's known tokens; the rest wait for
// update_draft_token_ids.
func (s *Scheduler) noteSpecDecode(out *Output, r *Request, numNew int) {
	if len(r.SpecTokens) == 0 {
		return
	}
	if n := numNew + r.NumComputed - r.NumTokens() - r.Placeholders; n > 0 {
		drafts := r.SpecTokens
		if len(drafts) > n {
			drafts = drafts[:n]
		}
		if out.SpecDecode == nil {
			out.SpecDecode = map[string][]int64{}
		}
		out.SpecDecode[r.ID] = append([]int64(nil), drafts...)
	}
	r.SpecTokens = nil
}

// clearQuiet ends r's allocation bounds: its blocks are about to change outside the running
// loop's Allocate (a preemption or a free), or it is entering the running set anew.
func (r *Request) clearQuiet() { r.quietMain, r.quietProcessed = 0, 0 }

// orderBuffers gives out empty Order, Reqs and Tokens for n requests: a recycled output's when one
// is large enough (Recycle), new ones otherwise.
func (s *Scheduler) orderBuffers(out *Output, n int) {
	if n == 0 && s.fast {
		return // an empty schedule, which is never recycled, keeps no buffers
	}
	for i, f := range s.outFree {
		if cap(f.Order) >= n {
			s.outFree = append(s.outFree[:i], s.outFree[i+1:]...)
			out.Order, out.Reqs, out.Tokens = f.Order, f.Reqs, f.Tokens
			return
		}
	}
	if s.fast {
		n += n/4 + 8 // headroom, so a recycled output serves a batch that grew
	}
	out.Order = make([]string, 0, n)
	out.Reqs = make([]*Request, 0, n)
	out.Tokens = make([]int, 0, n)
}

// Recycle hands back the Order, Reqs and Tokens of an output whose batch has completed and that
// nothing reads again, for a later schedule: on the event-driven path only, whose caller owns its
// outputs' lifetimes (the delta engine), and the few largest at most.
func (s *Scheduler) Recycle(o *Output) {
	if !s.fast || cap(o.Order) == 0 || cap(o.Reqs) != cap(o.Order) || cap(o.Tokens) != cap(o.Order) {
		return
	}
	clear(o.Reqs[:cap(o.Reqs)])
	f := Output{Order: o.Order[:0], Reqs: o.Reqs[:0], Tokens: o.Tokens[:0]}
	o.Order, o.Reqs, o.Tokens = nil, nil, nil
	if len(s.outFree) < 4 {
		s.outFree = append(s.outFree, f)
		return
	}
	// Full: the smallest kept output gives way to a larger one.
	small := 0
	for i := range s.outFree {
		if cap(s.outFree[i].Order) < cap(s.outFree[small].Order) {
			small = i
		}
	}
	if cap(s.outFree[small].Order) < cap(f.Order) {
		s.outFree[small] = f
	}
}
