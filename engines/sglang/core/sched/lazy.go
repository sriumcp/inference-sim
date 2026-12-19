// Original to blis-sglang.

package sched

import (
	"container/heap"
	"errors"
	"slices"

	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
)

// The event-driven decode path (RFC "delta engine contract", SGLang). It changes no decision:
// every pass forms, allocates, retracts, admits and finishes exactly as the per-step path does. It
// changes how a steady decode pass is evaluated. Not in SGLang, whose scheduler walks every
// request of every pass: the departure is in evaluation order only.
//
// After a pass that decodes the running batch, the batch is adopted: each of its live requests
// becomes a lazy member, held as its state at adoption plus the passes since, counted by two
// clocks (prep, the decode steps prepared; done, the decode results processed). A pass that only
// advances the members -- no admission, no merge, no chunk, no retraction, no request finishing
// in flight -- is a fast pass: it reads only counts (the members, the members at a page boundary,
// the pool) and takes its KV by count (cache.DecodeTaker), in O(1). Its result appends nothing;
// a member's tokens, KV slots and lengths are written when it is next read (sync). The requests
// that finish at a result are known when they join (their script's next end-of-sequence token, or
// their length budget): they are the result's events, processed in the batch's order as the
// per-step body processes them.
//
// Any other pass runs the per-step code, after every member is synced (dissolve). A result of a
// pass that was not fast syncs the members and refreshes their events after the per-step body.

// lazyReq is a request's lazy state.
type lazyReq struct {
	on bool
	// prep0 and done0 are the clocks at which the request's fields were last written.
	prep0, done0 int
	// cMinusP is the committed KV at prep0 less prep0, which does not change while it is a member.
	cMinusP int
	// row is the request's request row; rank orders the members as the adopted batch does, kept
	// across the drops of rows.
	row, rank int
	// gen tells the request's current events from stale ones.
	gen int
	// eos are the indexes of its script's end-of-sequence tokens, ascending; eosDone says they are
	// computed.
	eos     []int
	eosDone bool
}

// lazyEvent is a member's event at a clock value.
type lazyEvent struct {
	at  int
	r   *Req
	gen int
}

type lazyHeap []lazyEvent

func (h lazyHeap) Len() int           { return len(h) }
func (h lazyHeap) Less(i, j int) bool { return h[i].at < h[j].at }
func (h lazyHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *lazyHeap) Push(x any)        { *h = append(*h, x.(lazyEvent)) }
func (h *lazyHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// lazyPass is a fast pass in flight.
type lazyPass struct {
	// fast is false once the members were dissolved: the result is processed by the per-step body.
	fast bool
	// sumSeq is the sum of the pass's sequence lengths (its seq_lens), for the metrics reporter.
	sumSeq int
	// left are the members that left the lazy set while the pass was in flight: rows of the pass
	// that the result skips (finished or ended by the client).
	left []*Req
	// explicit are rows of the pass that left the lazy set while it was in flight and that its
	// result still processes (finishing in flight): the result processes them by the per-step body.
	explicit []*Req
}

// FastPass is what a launched fast pass states beside its Forward, which holds its mode, size and
// pool only.
type FastPass struct {
	// Left are the requests the pass's batch dropped since the pass before (finished rows), in
	// the order the batch held them.
	Left []string
	pass *lazyPass
}

// FastResult states, on the Completion of a fast pass, that every request of the pass not in
// Except emitted one token, not its first, and did not finish.
type FastResult struct {
	Except []string
}

// lazyState is the scheduler's side of the event-driven path.
type lazyState struct {
	enabled bool
	// batch is the adopted running batch; nil when none.
	batch *Batch
	// n is the members; finished counts the rows of batch that are not (finished, not yet
	// filtered).
	n, finished int
	prep, done  int
	q           cache.SlotQueue
	taker       cache.DecodeTaker
	// pageCnt counts the members by the prep clock residue at which they start a page (page size
	// above one).
	pageCnt []int
	// sumC is the sum of the members' cMinusP: their committed KV sums to sumC + n*prep.
	sumC int
	// fin are the members' finishes on the done clock; lenFin the done clock at which a member's
	// next output finishes it by length (next_output_finishes_by_length).
	fin, lenFin lazyHeap
	inflight    []*lazyPass
	// fastLaunch is set by a fast pass's formation for Launch; left the rows dropped since the
	// last pass; excl a buffer.
	fastLaunch bool
	left       []string
	excl       []*Req
	gen, rank  int
	slots      []int64
}

// SetFast turns on the event-driven decode path. A scheduler whose passes the path does not cover
// -- pipeline stages, a P/D node, a hybrid model, speculation, an allocator that cannot take by
// count, or a metrics reporter that splits the running requests by priority -- keeps the per-step
// path, and is refused. It may be set before the first pass only.
func (s *Scheduler) SetFast(on bool) error {
	if !on {
		if s.lz.enabled {
			return errors.New("sched: the event-driven decode path cannot be turned off")
		}
		return nil
	}
	taker, ok := s.alloc.(cache.DecodeTaker)
	switch {
	case s.step > 0 || s.forwardCt > 0:
		return errors.New("sched: the event-driven decode path is set before the first pass")
	case s.pp != nil || s.pd != nil || s.cfg.speculative():
		return errors.New("sched: the event-driven decode path covers a colocated scheduler without pipeline stages or speculation")
	case s.hybrid != nil && s.cfg.Mamba.ExtraBuffer:
		// A decode pass tracks the requests at a track-grid boundary (prepare_for_decode's mamba
		// part) and the result moves their tracked state: per-request work the path does not
		// state as events yet. Without the extra buffer a decode pass reads no recurrent state.
		return errors.New("sched: the event-driven decode path covers a hybrid pool without the mamba extra buffer")
	case !ok:
		return errors.New("sched: the allocator cannot take a decode step by count")
	case (s.cfg.EnableMetrics || s.cfg.EnableKVEvents) && s.cfg.EnablePriorityScheduling:
		return errors.New("sched: the event-driven decode path does not split the reports by priority")
	case s.cfg.EnablePriorityPreemption:
		return errors.New("sched: the event-driven decode path does not preempt running requests for priority")
	}
	s.lz.enabled, s.lz.taker = true, taker
	if ps := s.cfg.PageSize; ps > 1 {
		s.lz.pageCnt = make([]int, ps)
	}
	return nil
}

// FastPasses is how many fast passes ran: what a test reads to know the path ran.
func (s *Scheduler) FastPasses() int { return s.fastPasses }

func floorModInt(a, m int) int {
	r := a % m
	if r < 0 {
		r += m
	}
	return r
}

// outLen is r's output length, a member or not.
func (s *Scheduler) outLen(r *Req) int {
	n := len(r.C.OutputIDs)
	if r.lz.on {
		n += s.lz.done - r.lz.done0
	}
	return n
}

// eosIndexes is r's script's end-of-sequence positions, computed once.
func (s *Scheduler) eosIndexes(r *Req) []int {
	if !r.lz.eosDone {
		for i, t := range r.Script {
			if slices.Contains(s.cfg.EOSTokenIDs, t) {
				r.lz.eos = append(r.lz.eos, i)
			}
		}
		r.lz.eosDone = true
	}
	return r.lz.eos
}

// join makes r a member at row pos, and states its events. r's fields are current.
func (s *Scheduler) join(r *Req) {
	lz := &s.lz
	lz.gen++
	c := r.C.KV.KVCommittedLen
	r.lz.on, r.lz.prep0, r.lz.done0, r.lz.gen = true, lz.prep, lz.done, lz.gen
	r.lz.cMinusP = c - lz.prep
	r.lz.row = *r.C.KV.ReqPoolIdx
	lz.rank++
	r.lz.rank = lz.rank
	lz.n++
	lz.sumC += r.lz.cMinusP
	if lz.pageCnt != nil {
		lz.pageCnt[floorModInt(-r.lz.cMinusP, len(lz.pageCnt))]++
	}
	// The output index whose token finishes the request: the next end-of-sequence token, unless the
	// request ignores it, or the last its budget allows.
	l := len(r.C.OutputIDs)
	j := max(l, r.MaxNewTokens-1)
	if !r.IgnoreEOS {
		eos := s.eosIndexes(r)
		if k, _ := slices.BinarySearch(eos, l); k < len(eos) {
			j = min(j, eos[k])
		} else if slices.Contains(s.cfg.EOSTokenIDs, s.sampledToken) {
			j = min(j, max(l, len(r.Script)))
		}
	}
	heap.Push(&lz.fin, lazyEvent{at: lz.done + j - l + 1, r: r, gen: lz.gen})
	if s.cfg.EnableOverlap {
		heap.Push(&lz.lenFin, lazyEvent{at: lz.done + max(r.MaxNewTokens-1-l, 0), r: r, gen: lz.gen})
	}
}

// sync writes member r's fields up to the clocks: the KV of the decode steps prepared since, in
// its row, and the tokens of the results processed since.
func (s *Scheduler) sync(r *Req) {
	lz := &s.lz
	if k := lz.prep - r.lz.prep0; k > 0 {
		c := r.C.KV.KVCommittedLen
		row := *r.C.KV.ReqPoolIdx
		ps := s.cfg.PageSize
		slots := lz.slots[:0]
		for i := 0; i < k; i++ {
			pos := c + i
			var slot int64
			switch {
			case ps == 1:
				slot = lz.q.Pop()
			case pos%ps == 0:
				slot = lz.q.Pop() * int64(ps)
			case i > 0:
				slot = slots[i-1] + 1
			default:
				slot = s.pool.Row(row)[pos-1] + 1
			}
			slots = append(slots, slot)
		}
		s.pool.Write(row, c, slots)
		lz.slots = slots
		r.C.KV.KVAllocatedLen += k
		r.C.KV.KVCommittedLen += k
		r.DecodeBatchIdx += k
		r.lz.prep0 = lz.prep
	}
	if k := lz.done - r.lz.done0; k > 0 {
		for i := 0; i < k; i++ {
			r.C.OutputIDs = append(r.C.OutputIDs, s.tokenFor(r))
		}
		r.lz.done0 = lz.done
	}
}

// leave ends member r's membership; r's fields are current (sync). The fast passes in flight skip
// it.
func (s *Scheduler) leave(r *Req) {
	s.drop(r)
	for _, p := range s.lz.inflight {
		p.left = append(p.left, r)
	}
}

// drop takes member r out of the counts.
func (s *Scheduler) drop(r *Req) {
	lz := &s.lz
	r.lz.on = false
	lz.n--
	lz.sumC -= r.lz.cMinusP
	if lz.pageCnt != nil {
		lz.pageCnt[floorModInt(-r.lz.cMinusP, len(lz.pageCnt))]--
	}
}

// syncAll writes every member's fields, and the adopted batch's sequence lengths.
func (s *Scheduler) syncAll() {
	b := s.lz.batch
	if b == nil {
		return
	}
	for _, r := range b.Reqs {
		if r.lz.on {
			s.sync(r)
		}
	}
	if s.lz.q.Len() != 0 {
		panic("sched: KV taken by the event-driven path was not all assigned")
	}
	if len(b.Reqs) > 0 {
		// New arrays: a snapshot of an earlier pass may share the old ones.
		b.SeqLens = make([]int, 0, len(b.Reqs))
		b.ReqPoolIndices = make([]int, 0, len(b.Reqs))
		for _, r := range b.Reqs {
			b.SeqLens = append(b.SeqLens, r.C.KV.KVCommittedLen)
			b.ReqPoolIndices = append(b.ReqPoolIndices, r.lz.row)
		}
	}
}

// ForwardOf is the full Forward of fast pass l, as runBatch would have recorded it: what a reader
// that needs the pass's requests reads. It writes every member's fields (sync).
func (s *Scheduler) ForwardOf(l *Launched) Forward {
	if l.Fast == nil || s.lz.batch != l.batch {
		panic("sched: ForwardOf a pass that is not the last fast one")
	}
	s.syncAll()
	f := l.Forward
	b := l.batch
	f.SeqLens = slices.Clone(b.SeqLens)
	f.ReqPoolIndices = slices.Clone(b.ReqPoolIndices)
	f.RIDs = make([]string, 0, len(b.Reqs))
	for _, r := range b.Reqs {
		f.RIDs = append(f.RIDs, r.RID())
	}
	return f
}

// dissolve syncs every member and ends the lazy set: the per-step code runs next. The fast
// passes in flight are processed by the per-step body.
func (s *Scheduler) dissolve() {
	lz := &s.lz
	if lz.batch == nil {
		return
	}
	s.syncAll()
	for _, r := range lz.batch.Reqs {
		r.lz.on = false
	}
	for _, p := range lz.inflight {
		p.fast = false
	}
	lz.inflight = lz.inflight[:0]
	lz.batch, lz.n, lz.finished, lz.sumC = nil, 0, 0, 0
	clear(lz.pageCnt)
	lz.fin, lz.lenFin = lz.fin[:0], lz.lenFin[:0]
}

// adopt makes the live requests of decode batch b the members. b's sequence lengths are its
// requests' committed KV (prepare_for_decode leaves them so).
func (s *Scheduler) adopt(b *Batch) {
	lz := &s.lz
	lz.batch = b
	for i, r := range b.Reqs {
		if r.Finished() || r.IsRetracted || r.ToFinish != "" || r.C.KV.ReqPoolIdx == nil || b.SeqLens[i] != r.C.KV.KVCommittedLen || r.lz.on {
			if !r.Finished() {
				// A row the path cannot hold: the batch stays per-step.
				s.dissolve()
				return
			}
			lz.finished++
			continue
		}
		s.join(r)
	}
}

// valid reports whether e is a current member's event.
func valid(e lazyEvent) bool { return e.r.lz.on && e.r.lz.gen == e.gen }

func (h *lazyHeap) top() (lazyEvent, bool) {
	for h.Len() > 0 {
		if e := (*h)[0]; valid(e) {
			return e, true
		}
		heap.Pop(h)
	}
	return lazyEvent{}, false
}

// lazyBatch reports whether b is the adopted batch.
func (s *Scheduler) lazyBatch(b *Batch) bool { return s.lz.batch != nil && s.lz.batch == b }

// lazyMerged follows the running batch through getNextBatchToRun's merge: the rows from index from
// on came from the last extend pass and join; a running batch replaced by the extend pass whole
// (it was empty) passes the adoption on.
func (s *Scheduler) lazyMerged(old, running *Batch, from int) {
	lz := &s.lz
	if lz.batch == nil || lz.batch != old {
		return
	}
	if running != old {
		if lz.n != 0 {
			panic("sched: an adopted batch with members was replaced")
		}
		lz.batch, lz.finished = running, 0
	}
	for i := from; i < len(running.Reqs); i++ {
		r := running.Reqs[i]
		if r.Finished() || r.IsRetracted || r.ToFinish != "" || r.C.KV.ReqPoolIdx == nil || r.lz.on {
			// A row the path cannot hold: the batch goes back to the per-step code.
			s.dissolve()
			return
		}
		s.join(r)
	}
}

// filterRunning is running.FilterBatch(nil): the adopted batch drops its finished rows by count.
func (s *Scheduler) filterRunning(running *Batch) {
	if !s.lazyBatch(running) {
		running.FilterBatch(nil)
		return
	}
	if s.lz.finished > 0 {
		s.compact(running)
	}
}

// compact drops the rows of the adopted batch that are not members, as keepIndices drops them,
// and records their IDs for the next pass (FastPass.Left).
func (s *Scheduler) compact(b *Batch) {
	lz := &s.lz
	keep := make([]int, 0, lz.n)
	for i, r := range b.Reqs {
		if r.lz.on {
			keep = append(keep, i)
		} else {
			lz.left = append(lz.left, r.RID())
		}
	}
	b.keepIndices(keep)
	lz.finished = 0
}

// lazyUpdateRunningBatch is updateRunningBatch for the adopted batch: the in-flight finishes, the
// decode memory check and prepare_for_decode by count. A step that does not fit retracts by the
// per-step code.
func (s *Scheduler) lazyUpdateRunningBatch(b *Batch) *Batch {
	lz := &s.lz
	initial := b.Size()
	excluded := s.lazyFinishingInflight(b)
	if b.IsEmpty() {
		b.BatchIsFull = false
		return b
	}
	n := lz.n
	need := n
	if lz.pageCnt != nil {
		need = lz.pageCnt[floorModInt(lz.prep, len(lz.pageCnt))] * s.cfg.PageSize
	}
	if !s.alloc.CheckDecodeCapacity(need, s.tree) {
		if excluded > 0 {
			b.BatchIsFull = false
			return nil
		}
		s.dissolve()
		return s.updateRunningBatchFrom(b, initial, nil, true)
	}
	s.newTokenRatio.current = max(s.newTokenRatio.current-s.cfg.NewTokenRatio.Decay, s.cfg.NewTokenRatio.Min)
	if b.Size() < initial {
		b.BatchIsFull = false
	}
	b.Mode = Decode
	// A hybrid pool's decode pass clears the batch's prefill-time tracking fields and, without
	// the extra buffer, reads nothing else (prepareMambaForDecode returns before its rows).
	b.prepareMambaForDecode(s)
	if s.cfg.PageSize == 1 {
		s.evictFromTreeCache(n)
		if !lz.taker.TakeDecode(n, 0, &lz.q) {
			panic("Out of memory. Try to lower your batch size. Try to allocate " + itoa(n) + " tokens.")
		}
	} else {
		s.evictFromTreeCache(n * s.cfg.PageSize)
		if !lz.taker.TakeDecode(n, need/s.cfg.PageSize, &lz.q) {
			panic("Decode out of memory. Try to lower your batch size.")
		}
	}
	lz.prep++
	lz.fastLaunch = true
	return b
}

// lazyFinishingInflight is _reqs_finishing_inflight and the filter of its requests for the adopted
// batch: the members whose queued result finishes them by length leave the batch. A queued decode
// pass ran every member, whose length finishes are events; a queued extend pass ran only the rows
// that joined from it. A request that leaves is still processed by the queued result. It returns
// how many left.
func (s *Scheduler) lazyFinishingInflight(b *Batch) int {
	lz := &s.lz
	if !s.cfg.EnableOverlap || s.pd != nil || len(s.resultQueue) == 0 {
		return 0
	}
	if len(s.resultQueue) != 1 {
		panic("the overlap loop holds more than one unprocessed result at scheduling time")
	}
	q := s.resultQueue[0]
	out := lz.excl[:0]
	if q.Mode == Decode {
		for {
			e, ok := lz.lenFin.top()
			if !ok || e.at > lz.done {
				break
			}
			heap.Pop(&lz.lenFin)
			out = append(out, e.r)
		}
	} else {
		for _, r := range q.Reqs {
			if r.lz.on && s.outLen(r)+1 >= r.MaxNewTokens {
				out = append(out, r)
			}
		}
	}
	lz.excl = out[:0]
	if len(out) == 0 {
		return 0
	}
	for _, r := range out {
		s.sync(r)
		s.drop(r)
		if p := q.lzp; p != nil && p.fast {
			p.explicit = append(p.explicit, r)
		}
	}
	s.compact(b)
	return len(out)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// fastLaunched is Launch's part for a fast pass: the pass's record, without its per-request
// arrays.
func (s *Scheduler) fastLaunched(b *Batch) *Launched {
	lz := &s.lz
	lz.fastLaunch = false
	s.forwardCt++
	s.fastPasses++
	p := &lazyPass{fast: true, sumSeq: lz.sumC + lz.n*lz.prep}
	lz.inflight = append(lz.inflight, p)
	l := &Launched{Forward: Forward{Mode: Decode, BatchSize: b.Size(), AvailableTokens: s.alloc.AvailableSize()}, batch: b,
		Fast: &FastPass{Left: slices.Clone(lz.left), pass: p}}
	lz.left = lz.left[:0]
	if s.cfg.EnableOverlap {
		c := *b
		c.lzp = p
		s.resultQueue = append(s.resultQueue, &c)
	}
	return l
}

// fastComplete is processBatchResult of a fast pass: the members whose result finishes them are
// processed as the per-step body processes them, in the batch's order; every other member's token
// is the done clock's.
func (s *Scheduler) fastComplete(b *Batch, p *lazyPass) Completion {
	lz := &s.lz
	if len(lz.inflight) == 0 || lz.inflight[0] != p {
		panic("sched: a fast pass completed out of order")
	}
	lz.inflight = lz.inflight[1:]
	var fin []*Req
	for {
		e, ok := lz.fin.top()
		if !ok || e.at > lz.done+1 {
			break
		}
		if e.at != lz.done+1 {
			panic("sched: a member's finish was missed")
		}
		heap.Pop(&lz.fin)
		fin = append(fin, e.r)
	}
	for _, r := range fin {
		s.sync(r)
		s.leave(r)
		lz.finished++
	}
	fin = append(fin, p.explicit...)
	slices.SortFunc(fin, func(x, y *Req) int { return x.lz.rank - y.lz.rank })
	c := Completion{Emitted: map[string]int{}, Fast: &FastResult{}}
	s.finishedThisStep = nil
	s.alloc.FreeGroupBegin()
	for _, r := range fin {
		r.C.OutputIDs = append(r.C.OutputIDs, s.tokenFor(r))
		r.UpdateFinishState(s.cfg.EOSTokenIDs)
		if !r.Finished() {
			panic("sched: a member's finish event did not finish it")
		}
		s.noteFinished(r)
		s.releaseKVCache(r, true)
		c.Emitted[r.RID()] = 1
		c.Finished = append(c.Finished, FinishedReq{ID: r.RID(), Reason: r.FinishedReason, Output: len(r.C.OutputIDs),
			ScriptEnded: len(r.Script) > 0 && len(r.C.OutputIDs) >= len(r.Script)})
		c.Fast.Except = append(c.Fast.Except, r.RID())
	}
	s.alloc.FreeGroupEnd()
	lz.done++
	for _, r := range p.left {
		c.Fast.Except = append(c.Fast.Except, r.RID())
	}
	if s.cfg.EnableMetrics || s.cfg.EnableKVEvents {
		s.reportDecodeOf(b.Reqs, p.sumSeq)
	}
	return c
}

// slowCompleteBegin and slowCompleteEnd are Complete's parts around the per-step body of a pass
// that was not fast: the members among its rows are synced before it, and after it those that
// finished leave and the rest restate their events from their fields.
func (s *Scheduler) slowCompleteBegin(b *Batch) {
	for _, r := range b.Reqs {
		if r.lz.on {
			s.sync(r)
		}
	}
}

func (s *Scheduler) slowCompleteEnd(b *Batch) {
	lz := &s.lz
	for _, r := range b.Reqs {
		if !r.lz.on {
			continue
		}
		if r.Finished() || r.IsRetracted {
			s.leave(r)
			lz.finished++
			continue
		}
		rank := r.lz.rank
		s.drop(r)
		s.join(r)
		r.lz.rank = rank
	}
}

// SteadyPasses is how many of the next passes the scheduler promises are fast passes that drop,
// finish and admit no request (engine.SteadyWindow, at the scheduler's side), provided no request
// arrives or ends between them. It changes no state. The bound is the least of:
//   - the passes before a member's finish: a member finishing on the done clock at f ends the
//     window at the pass that completes f, and that pass is the prep clock's prep+k for the k-th
//     next launch, every pass in flight being a fast pass (done + in flight = prep);
//   - the passes whose KV fits: pass j takes need_j slots (every member's, or the pages the
//     members starting a page take), which check_decode_mem passes while the free slots and the
//     tree's evictable ones hold it;
//   - none when a pass could admit, merge, chunk or retract: a waiting request the running batch
//     is not full for, a chunked request, a last pass that was not this batch's decode.
//
// A scheduler that publishes KV events promises none: an eviction to make room is an event.
func (s *Scheduler) SteadyPasses() int {
	lz := &s.lz
	if !lz.enabled || lz.batch == nil || s.running != lz.batch || lz.finished != 0 || len(lz.left) != 0 ||
		lz.n == 0 || lz.n != s.running.Size() || s.chunkedReq != nil || s.cfg.EnableKVEvents ||
		s.cfg.EnablePriorityPreemption || s.last != lz.batch || s.last.Mode != Decode {
		return 0
	}
	if len(s.waiting) > 0 && !s.running.BatchIsFull {
		return 0
	}
	// A request received but not yet polled, or one ended and not yet reported, reaches the next pass.
	if len(s.recvPending) > 0 || len(s.abortedSinceTake) > 0 {
		return 0
	}
	for _, p := range lz.inflight {
		if !p.fast {
			return 0
		}
	}
	// A pass in flight that was not fast restates the members' events when it completes.
	for _, q := range s.resultQueue {
		if q.lzp == nil || !q.lzp.fast {
			return 0
		}
	}
	if lz.done+len(lz.inflight) != lz.prep {
		return 0
	}
	e, ok := lz.fin.top()
	if !ok {
		return 0
	}
	k := e.at - lz.prep - 1
	// Under the overlap loop a member whose queued result finishes it by length leaves the batch
	// at the launch after done reaches its lenFin clock L: the pass then in flight, L+1, processes
	// it by the per-step body.
	if l, ok := lz.lenFin.top(); ok {
		k = min(k, l.at-lz.prep)
	}
	if k <= 0 {
		return 0
	}
	room := s.alloc.AvailableSize() + s.tree.EvictableSize()
	fits := k
	for j := 0; j < k; j++ {
		need := lz.n
		if lz.pageCnt != nil {
			need = lz.pageCnt[floorModInt(lz.prep+j, len(lz.pageCnt))] * s.cfg.PageSize
		}
		if need > room {
			fits = j
			break
		}
		room -= need
	}
	// Under the overlap loop a pass's result is processed after the next pass is formed, and a
	// next pass that cannot keep the members (its KV does not fit) processes the result by the
	// per-step body: the last pass that fits is not promised.
	if s.cfg.EnableOverlap && fits < k {
		fits--
	}
	return max(fits, 0)
}

// Idle reports whether the scheduler holds no request and no pass: nothing waiting, received,
// running, chunked or in flight. An idle scheduler's next pass launches nothing unless a request
// arrives.
func (s *Scheduler) Idle() bool {
	return s.isFullyIdle() && len(s.recvPending) == 0 && len(s.abortedSinceTake) == 0
}
