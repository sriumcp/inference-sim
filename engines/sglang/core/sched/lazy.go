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
	// off is, under speculation, the request's verify count less the prep clock, fixed while it
	// is a member (spec_lazy.go).
	off int
	// own is the request's own acceptance rate (Arrival.Acceptance), and acc the table of its
	// verifies, kept from its first use.
	own float64
	acc *acceptTable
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
	old[len(old)-1] = lazyEvent{} // or the array keeps the request alive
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
	// at is the prep clock's value the pass was prepared at; b the batch its result reads (the
	// overlap loop's snapshot, or the adopted batch).
	at int
	b  *Batch
	// bnd are the pass's rows at a mamba track boundary (lazyBoundaryPrep), in the batch's order.
	bnd []bndRow
}

// bndRow is a row of a fast pass at a mamba track boundary: its sequence length is a multiple of
// the track grid (c, after the lazy prealloc), or one short of it under the overlap loop (next).
// It holds what prepare_for_decode's mamba part writes in the row: the decode batch index and the
// next tracking position (-1 none).
type bndRow struct {
	r       *Req
	c, next bool
	dbi     int
	pos     int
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
	// grid is the mamba track grid of a hybrid pool with the extra buffer, zero otherwise. bnd are
	// the members' next track boundaries on the prep clock; bndRows the boundary rows of the pass
	// being prepared, until its launch.
	grid    int
	bnd     lazyHeap
	bndRows []bndRow
	rowB    Batch
	rows    []lazyRow
	bndDone int
	// Under speculation (spec_lazy.go): acc is the acceptance rule's table; page the members' page
	// events on the done clock; due the members whose next verify extends their allocation;
	// extender takes that KV by count.
	acc      acceptTable
	accOwn   map[float64]*acceptTable // the tables of requests with a rate of their own (Scheduler.acceptance)
	page     lazyHeap
	due      []*Req
	extender cache.ExtendTaker
}

// lazyRow is a row a fast pass's result processes: a finish (fin), a track boundary (e), or both.
type lazyRow struct {
	r   *Req
	fin bool
	e   *bndRow
	// ord is, under speculation, the verify ordinal of the row's pass.
	ord int
}

// SetFast turns on the event-driven decode path. A scheduler whose passes the path does not cover
// -- pipeline stages, a P/D node, an allocator that cannot take by count, speculation over a
// token-granular pool or recurrent state, or a metrics reporter that splits the running requests
// by priority -- keeps the per-step path, and is refused. It may be set before the first pass only.
// Under speculation the path holds members once the host has stated its acceptance rule
// (SetAcceptance).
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
	case s.pp != nil || s.pd != nil:
		return errors.New("sched: the event-driven decode path covers a colocated scheduler without pipeline stages")
	case s.host != nil:
		return errors.New("sched: the event-driven decode path does not poll a host tier's transfers")
	case s.cfg.speculative() && (s.cfg.PageSize <= 1 || s.hybrid != nil):
		return errors.New("sched: the event-driven decode path covers speculation over a paged pool without recurrent state")
	case s.hybrid != nil && s.cfg.Mamba.ExtraBuffer && s.trackGrid() <= 0:
		return errors.New("sched: the event-driven decode path needs a positive mamba track grid")
	case !ok:
		return errors.New("sched: the allocator cannot take a decode step by count")
	case (s.cfg.EnableMetrics || s.cfg.EnableKVEvents) && s.cfg.EnablePriorityScheduling:
		return errors.New("sched: the event-driven decode path does not split the reports by priority")
	case s.cfg.EnablePriorityPreemption:
		return errors.New("sched: the event-driven decode path does not preempt running requests for priority")
	}
	if s.cfg.speculative() {
		ext, ok := s.alloc.(cache.ExtendTaker)
		if !ok {
			return errors.New("sched: the allocator cannot take a verify's KV by count")
		}
		s.lz.enabled, s.lz.taker, s.lz.extender = true, taker, ext
		return nil
	}
	s.lz.enabled, s.lz.taker = true, taker
	if s.hybrid != nil && s.cfg.Mamba.ExtraBuffer {
		// A decode pass tracks the rows at a track-grid boundary and its result moves their
		// tracked state: per-request events on the prep clock (lazyBoundaryPrep).
		s.lz.grid = s.trackGrid()
	}
	if ps := s.cfg.PageSize; ps > 1 {
		s.lz.pageCnt = make([]int, ps)
	}
	return nil
}

// FastPasses is how many fast passes ran: what a test reads to know the path ran.
func (s *Scheduler) FastPasses() int { return s.fastPasses }

// FastBoundaryRows is how many rows at a mamba track boundary fast passes' results processed.
func (s *Scheduler) FastBoundaryRows() int { return s.lz.bndDone }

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
		if s.cfg.speculative() {
			return n + s.specAdv(r, s.lz.done)
		}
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
	if s.cfg.speculative() {
		s.specJoin(r, j)
		return
	}
	heap.Push(&lz.fin, lazyEvent{at: lz.done + j - l + 1, r: r, gen: lz.gen})
	if s.cfg.EnableOverlap {
		heap.Push(&lz.lenFin, lazyEvent{at: lz.done + max(r.MaxNewTokens-1-l, 0), r: r, gen: lz.gen})
	}
	if lz.grid > 0 {
		heap.Push(&lz.bnd, lazyEvent{at: s.nextBoundary(r, lz.prep), r: r, gen: lz.gen})
	}
}

// nextBoundary is the first prep clock value from on at which member r's prepared sequence length
// (cMinusP + prep + 1) is a multiple of the track grid, or one short of it under the overlap loop
// (mamba_track_mask_next_cpu).
func (s *Scheduler) nextBoundary(r *Req, from int) int {
	g := s.lz.grid
	x := floorModInt(r.lz.cMinusP+from+1, g)
	d := floorModInt(-x, g)
	if s.cfg.EnableOverlap {
		d = min(d, floorModInt(g-1-x, g))
	}
	return from + d
}

// lazyBoundaryPrep is prepare_for_decode's mamba part for the rows of fast pass at (the prep
// clock's value it was prepared at) whose events fall due: their mask, the lazy prealloc of the
// other ping-pong slot (mamba_lazy_prealloc_at_boundary) in the batch's order, and what their
// result reads. Every other row's mask is false and its tracking position does not move.
func (s *Scheduler) lazyBoundaryPrep(at int) {
	lz := &s.lz
	rows := lz.excl[:0]
	for {
		e, ok := lz.bnd.top()
		if !ok || e.at > at {
			break
		}
		if e.at != at {
			panic("sched: a member's track boundary was missed")
		}
		heap.Pop(&lz.bnd)
		rows = append(rows, e.r)
	}
	lz.excl = rows[:0]
	if len(rows) == 0 {
		lz.bndRows = nil
		return
	}
	slices.SortFunc(rows, func(x, y *Req) int { return x.lz.rank - y.lz.rank })
	g, lazy := lz.grid, s.cfg.Mamba.Lazy
	out := make([]bndRow, 0, len(rows))
	var cand []*Req
	var candAt, positions []int
	for _, r := range rows {
		x := floorModInt(r.lz.cMinusP+at+1, g)
		e := bndRow{r: r, c: x == 0, next: s.cfg.EnableOverlap && x == g-1, dbi: r.DecodeBatchIdx + lz.prep - r.lz.prep0}
		if e.c && lazy {
			m := r.C.KV.Mamba
			if m.PingPongBuffer == nil {
				panic("lazy tracking needs a ping-pong buffer")
			}
			if other := 1 - *m.NextTrackIdx; m.PingPongEmpty[other] {
				cand, candAt, positions = append(cand, r), append(candAt, len(out)), append(positions, other)
			} else {
				// The previous boundary's post-processing, which frees it, has not run yet under overlap.
				e.c = false
			}
		}
		out = append(out, e)
		heap.Push(&lz.bnd, lazyEvent{at: s.nextBoundary(r, at+1), r: r, gen: r.lz.gen})
	}
	if lazy {
		for k, ok := range s.allocTrackingSlots(cand, positions) {
			if ok {
				s.advance(cand[k], cache.TrackingAdvance{NextPosition: posp(positions[k])})
			} else {
				out[candAt[k]].c = false
			}
		}
	}
	for i := range out {
		out[i].pos = -1
		if nx := out[i].r.C.KV.Mamba.NextTrackIdx; nx != nil {
			out[i].pos = *nx
		}
	}
	lz.bndRows = out
}

// passMamba writes into m prepare_for_decode's per-row mamba arrays of fast pass p over rows: what
// the per-step body of a pass dissolved in flight reads. Its members are synced.
func (s *Scheduler) passMamba(p *lazyPass, rows []*Req, m *mambaTrack) {
	n := len(rows)
	m.Indices, m.BufferIndices, m.MaskCPU, m.DecodeBatchIdx = make([]int64, n), make([]int, n), make([]bool, n), make([]int, n)
	m.MaskNextCPU = nil
	if s.cfg.EnableOverlap {
		m.MaskNextCPU = make([]bool, n)
	}
	k := 0
	for i, r := range rows {
		var e bndRow
		if k < len(p.bnd) && p.bnd[k].r == r {
			e = p.bnd[k]
			k++
		} else {
			e = bndRow{r: r, dbi: r.DecodeBatchIdx, pos: -1}
			if r.lz.on {
				e.dbi -= s.lz.prep - p.at - 1
			}
			if r.C.KV.Mamba != nil && r.C.KV.Mamba.NextTrackIdx != nil {
				e.pos = *r.C.KV.Mamba.NextTrackIdx
			}
		}
		m.MaskCPU[i], m.DecodeBatchIdx[i] = e.c, e.dbi
		if m.MaskNextCPU != nil {
			m.MaskNextCPU[i] = e.next
		}
		if e.pos >= 0 {
			m.BufferIndices[i] = e.pos
		}
		m.Indices[i] = s.hybrid.TrackSlot(r.lz.row, e.pos)
	}
	if k != len(p.bnd) {
		panic("sched: a fast pass's boundary rows are not its rows in order")
	}
	m.Mask = slices.Clone(m.MaskCPU)
}

// bndResult is mambaDecodeResult for boundary row e of a fast pass: the per-step body's, on the
// row's arrays.
func (s *Scheduler) bndResult(e *bndRow) {
	m := &s.lz.rowB.Mamba
	m.MaskCPU, m.DecodeBatchIdx, m.BufferIndices = append(m.MaskCPU[:0], e.c), append(m.DecodeBatchIdx[:0], e.dbi), append(m.BufferIndices[:0], max(e.pos, 0))
	m.MaskNextCPU = nil
	if s.cfg.EnableOverlap {
		m.MaskNextCPU = []bool{e.next}
	}
	s.mambaDecodeResult(&s.lz.rowB, 0, e.r)
}

// sync writes member r's fields up to the clocks: the KV of the decode steps prepared since, in
// its row, and the tokens of the results processed since.
func (s *Scheduler) sync(r *Req) {
	lz := &s.lz
	if s.cfg.speculative() {
		// The verifies prepared since, whose KV their preparation allocated, and the tokens the
		// results processed since committed (spec_lazy.go).
		k := s.specAdv(r, lz.done)
		for i := 0; i < k; i++ {
			r.C.OutputIDs = append(r.C.OutputIDs, s.tokenFor(r))
		}
		r.C.KV.KVCommittedLen += k
		r.Verifies += lz.prep - r.lz.prep0
		r.lz.prep0, r.lz.done0 = lz.prep, lz.done
		return
	}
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
			// A row that never joined (a merge the path cannot hold) keeps its own.
			row := r.lz.row
			if r.C.KV.ReqPoolIdx != nil {
				row = *r.C.KV.ReqPoolIdx
			}
			b.ReqPoolIndices = append(b.ReqPoolIndices, row)
		}
	}
}

// ForwardOf is the full Forward of fast pass l, as runBatch would have recorded it, less a hybrid
// pool's tracking arrays (Forward.Mamba, which no engine reads): what a reader that needs the
// pass's requests reads. It writes every member's fields (sync).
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
	for _, p := range lz.inflight {
		if s.cfg.speculative() {
			// The per-step body reads each row's acceptance from its verify's ordinal: a member's
			// latest verify less the passes prepared after this one; a row that left was prepared
			// in none after it.
			p.b.specOrd = make([]int, len(p.b.Reqs))
			for i, r := range p.b.Reqs {
				p.b.specOrd[i] = r.Verifies
				if r.lz.on {
					p.b.specOrd[i] -= lz.prep - 1 - p.at
				}
			}
		}
		if lz.grid > 0 {
			// The per-step body reads the pass's mamba arrays.
			s.passMamba(p, p.b.Reqs, &p.b.Mamba)
		}
		p.fast = false
	}
	for _, r := range lz.batch.Reqs {
		r.lz.on = false
	}
	lz.inflight = lz.inflight[:0]
	// The passes in flight complete by the per-step body: the clocks restart level, so a member
	// that joins later reads every pass the done clock counts as one it ran.
	lz.done = lz.prep
	lz.batch, lz.n, lz.finished, lz.sumC = nil, 0, 0, 0
	clear(lz.pageCnt)
	lz.fin, lz.lenFin, lz.bnd, lz.bndRows = lz.fin[:0], lz.lenFin[:0], lz.bnd[:0], nil
	lz.page = lz.page[:0]
	clear(lz.due)
	lz.due = lz.due[:0]
}

// adopt makes the live requests of decode batch b the members. b's sequence lengths are its
// requests' committed KV (prepare_for_decode leaves them so).
func (s *Scheduler) adopt(b *Batch) {
	lz := &s.lz
	if s.cfg.speculative() && !lz.acc.set {
		// The members' events need the host's acceptance rule, stated with its first result.
		return
	}
	lz.batch = b
	for i, r := range b.Reqs {
		if r.Finished() || r.IsRetracted || r.ToFinish != "" || r.C.KV.ReqPoolIdx == nil || b.SeqLens[i] != r.C.KV.KVCommittedLen || r.lz.on || !s.specHolds(r) {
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
		if r.Finished() || r.IsRetracted || r.ToFinish != "" || r.C.KV.ReqPoolIdx == nil || r.lz.on || !s.specHolds(r) {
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
	if s.cfg.speculative() {
		return s.specUpdateRunningBatch(b, initial, excluded)
	}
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
	// A hybrid pool's decode pass clears the batch's prefill-time tracking fields
	// (prepareMambaForDecode); its rows at a track boundary are events (lazyBoundaryPrep).
	if s.hybrid != nil {
		m := &b.Mamba
		m.SeqlensCPU, m.PrefillMaskCPU, m.CowDst, m.ClearIdx = nil, nil, nil, nil
	}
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
	if lz.grid > 0 {
		s.lazyBoundaryPrep(lz.prep - 1)
	}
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
	p := &lazyPass{fast: true, sumSeq: lz.sumC + lz.n*lz.prep, at: lz.prep - 1, b: b, bnd: lz.bndRows}
	mode := Decode
	if s.cfg.speculative() {
		mode, p.sumSeq = TargetVerify, 0
		if s.cfg.EnableMetrics || s.cfg.EnableKVEvents {
			p.sumSeq = s.specSumSeq(lz.done)
		}
	}
	lz.bndRows = nil
	lz.inflight = append(lz.inflight, p)
	l := &Launched{Forward: Forward{Mode: mode, BatchSize: b.Size(), AvailableTokens: s.alloc.AvailableSize()}, batch: b,
		Fast: &FastPass{Left: slices.Clone(lz.left), pass: p}}
	lz.left = lz.left[:0]
	if s.cfg.EnableOverlap {
		c := *b
		c.lzp = p
		p.b = &c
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
	// The rows the result processes, in the batch's order: those it finishes, and those at a track
	// boundary (bnd, already in that order).
	rows := lz.rows[:0]
	for k, r := range fin {
		x := lazyRow{r: r, fin: true, ord: r.Verifies}
		if k < len(fin)-len(p.explicit) {
			// Synced here, its verifies count the passes prepared after this one.
			x.ord -= lz.prep - 1 - p.at
		}
		rows = append(rows, x)
	}
	for i := range p.bnd {
		rows = append(rows, lazyRow{r: p.bnd[i].r, e: &p.bnd[i]})
	}
	slices.SortStableFunc(rows, func(x, y lazyRow) int { return x.r.lz.rank - y.r.lz.rank })
	c := Completion{Emitted: map[string]int{}, Fast: &FastResult{}}
	s.finishedThisStep = nil
	s.alloc.FreeGroupBegin()
	for i := 0; i < len(rows); i++ {
		x := rows[i]
		if i+1 < len(rows) && rows[i+1].r == x.r {
			// A finishing row at a boundary.
			i++
			x.fin, x.e = true, rows[i].e
		}
		r := x.r
		if s.cfg.speculative() {
			// A finishing row, synced to the result before this one (a row that left in flight was
			// synced when it left, and prepared in no verify after this one).
			got := s.specRow(&s.lz.rowB, 0, r, s.acceptance(r).accepted(x.ord))
			if !r.Finished() {
				panic("sched: a member's finish event does not match its result")
			}
			c.Emitted[r.RID()] = got
			c.Finished = append(c.Finished, FinishedReq{ID: r.RID(), Reason: r.FinishedReason, Output: len(r.C.OutputIDs),
				ScriptEnded: len(r.Script) > 0 && len(r.C.OutputIDs) >= len(r.Script)})
			c.Fast.Except = append(c.Fast.Except, r.RID())
			continue
		}
		if !x.fin {
			if r.Finished() || r.IsRetracted {
				// A row that ended while the pass ran (processDecode skips it).
				continue
			}
			if !r.lz.on {
				panic("sched: a boundary row of a fast pass left the members unfinished")
			}
			s.sync(r)
		}
		r.C.OutputIDs = append(r.C.OutputIDs, s.tokenFor(r))
		r.UpdateFinishState(s.cfg.EOSTokenIDs)
		if x.e != nil {
			s.bndResult(x.e)
			lz.bndDone++
		}
		if r.Finished() != x.fin {
			panic("sched: a member's finish event does not match its result")
		}
		if !x.fin {
			// Its token is the done clock's.
			r.lz.done0 = lz.done + 1
			continue
		}
		s.noteFinished(r)
		s.releaseKVCache(r, true)
		c.Emitted[r.RID()] = 1
		c.Finished = append(c.Finished, FinishedReq{ID: r.RID(), Reason: r.FinishedReason, Output: len(r.C.OutputIDs),
			ScriptEnded: len(r.Script) > 0 && len(r.C.OutputIDs) >= len(r.Script)})
		c.Fast.Except = append(c.Fast.Except, r.RID())
	}
	lz.rows = rows[:0]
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
	if len(s.waiting) > 0 && !s.running.BatchIsFull && !s.awaitsSlots(len(s.running.Reqs)) {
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
	if s.cfg.speculative() {
		if !s.cfg.EnableOverlap {
			return s.specFits(k, room)
		}
		// Under the overlap loop pass j's result is processed after pass j+1 is formed: a pass
		// is promised only when the one after it fits too, the window's last included.
		if f := s.specFits(k+1, room); f <= k {
			return max(f-1, 0)
		}
		return k
	} else {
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
