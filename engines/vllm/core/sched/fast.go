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

// clearQuiet ends r's allocation bounds: its blocks are about to change outside the running
// loop's Allocate (a preemption or a free), or it is entering the running set anew.
func (r *Request) clearQuiet() { r.quietMain, r.quietProcessed = 0, 0 }
