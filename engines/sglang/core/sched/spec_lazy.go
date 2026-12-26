// Original to blis-sglang.

package sched

import (
	"container/heap"
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// The event-driven decode path under speculation (RFC delta-engine-contract, section 5, A4). A
// verify pass commits one token plus the drafts it accepts, so the members do not advance in step
// as one-token decoders do. What each accepts is still a function of one number: the host's
// acceptance rule (engine.SteadyOutcome) steps a request's carry once per verify it takes part in,
// from zero, by the same drafts every time, so the drafts its k-th verify accepts are the same for
// every request of one acceptance rate. One table for each rate (acceptTable) holds them, and its prefix sums C(x), the tokens a
// request's first x verifies commit, give any member's committed length and output at any result
// in O(1): a member that last synced at done clock d0 holds C(off+d)-C(off+d0) more at d, where off
// is its verify count less the prep clock. Its finish, its length finish under the overlap loop and
// the next pass at which its committed length plus the verify reserve outgrows its pages are
// searches in that table, held on heaps on the done clock, as the one-token path holds its finishes.
//
// Not in SGLang, which walks every request of every verify: the departure is in evaluation order
// only. The per-step code that each event runs is processSpecDecode's and prepareForSpecDecode's.

// acceptTable is the acceptance rule's sequence: n[x] the drafts verify x accepts (x from 1), and
// c[x] the tokens verifies 1..x commit.
type acceptTable struct {
	set    bool
	rule   engine.SteadyOutcome
	drafts int
	carry  float64
	c      []int
}

// SetAcceptance states the host's acceptance rule for the requests' verifies, which the
// event-driven path needs under speculation; a rule stated again must be the same.
func (s *Scheduler) SetAcceptance(rule engine.SteadyOutcome) {
	t := &s.lz.acc
	if t.set {
		if t.rule != rule {
			panic(fmt.Sprintf("sched: the acceptance rule changed from %+v to %+v", t.rule, rule))
		}
		return
	}
	*t = acceptTable{set: true, rule: rule, drafts: s.cfg.SpecNumDraftTokens - 1, c: []int{0}}
}

// acceptance is the table of r's verifies: the host's rule at r's own rate, one table for each rate.
func (s *Scheduler) acceptance(r *Req) *acceptTable {
	lz := &s.lz
	if r.lz.acc != nil {
		return r.lz.acc
	}
	r.lz.acc = &lz.acc
	if r.lz.own > 0 {
		t := lz.accOwn[r.lz.own]
		if t == nil {
			t = &acceptTable{set: true, rule: lz.acc.rule.For(r.lz.own), drafts: lz.acc.drafts, c: []int{0}}
			if lz.accOwn == nil {
				lz.accOwn = map[float64]*acceptTable{}
			}
			lz.accOwn[r.lz.own] = t
		}
		r.lz.acc = t
	}
	return r.lz.acc
}

// extend grows the table through verify x.
func (t *acceptTable) extend(x int) {
	for len(t.c) <= x {
		var n int
		t.carry, n = t.rule.AcceptStep(t.carry, t.drafts)
		t.c = append(t.c, t.c[len(t.c)-1]+1+n)
	}
}

// C is the tokens verifies 1..x commit.
func (t *acceptTable) C(x int) int {
	t.extend(x)
	return t.c[x]
}

// accepted is the drafts verify x accepts.
func (t *acceptTable) accepted(x int) int { return t.C(x) - t.C(x-1) - 1 }

// after is the least x at or past x0 whose verifies x0+1..x commit at least k tokens (x0 when k is
// not positive).
func (t *acceptTable) after(x0, k int) int {
	if k <= 0 {
		return x0
	}
	want := t.C(x0) + k
	// Each verify commits at least one token: x0+k is at or past the answer.
	t.extend(x0 + k)
	i, _ := slices.BinarySearch(t.c[x0+1:x0+k+1], want)
	return x0 + 1 + i
}

// specAdv is the tokens member r's results commit from its last sync to done clock d.
func (s *Scheduler) specAdv(r *Req, d int) int {
	t := s.acceptance(r)
	return t.C(r.lz.off+d) - t.C(r.lz.off+r.lz.done0)
}

// specAt is the least done clock at or past from by which member r's results since from commit at
// least k tokens.
func (s *Scheduler) specAt(r *Req, from, k int) int {
	return s.acceptance(r).after(r.lz.off+from, k) - r.lz.off
}

// specCommitted is member r's committed KV at done clock d.
func (s *Scheduler) specCommitted(r *Req, d int) int { return r.C.KV.KVCommittedLen + s.specAdv(r, d) }

// specHolds reports whether r's fields let the path hold it as a member under speculation: its KV
// ends on a page boundary, as prepare_for_decode's spec allocation leaves it.
func (s *Scheduler) specHolds(r *Req) bool {
	return !s.cfg.speculative() || r.C.KV.KVAllocatedLen%s.cfg.PageSize == 0
}

// specJoin states member r's events under speculation; r's fields are current, at clocks prep and
// done.
func (s *Scheduler) specJoin(r *Req, j int) {
	lz := &s.lz
	if lz.prep-lz.done != len(lz.inflight) {
		panic(fmt.Sprintf("sched: %d passes prepared and not completed, %d in flight", lz.prep-lz.done, len(lz.inflight)))
	}
	r.lz.off = r.Verifies - lz.prep
	l := len(r.C.OutputIDs)
	// It finishes at the result after which its output holds index j.
	heap.Push(&lz.fin, lazyEvent{at: s.specAt(r, lz.done, j+1-l), r: r, gen: lz.gen})
	if s.cfg.EnableOverlap {
		heap.Push(&lz.lenFin, lazyEvent{at: s.specAt(r, lz.done, r.MaxNewTokens-1-l), r: r, gen: lz.gen})
	}
	s.specPageEvent(r)
}

// specPageEvent states member r's next page event: the done clock at which its committed length
// plus the verify reserve passes its allocation, which the next verify's preparation then extends.
func (s *Scheduler) specPageEvent(r *Req) {
	lz := &s.lz
	k := r.C.KV.KVAllocatedLen - s.cfg.specAllocReserve() - s.specCommitted(r, lz.done) + 1
	heap.Push(&lz.page, lazyEvent{at: s.specAt(r, lz.done, k), r: r, gen: r.lz.gen})
}

// specNeed is the tokens the due members' next verifies allocate at done clock d: each brings its
// allocation to its committed length plus the reserve, rounded up to a page
// (newTokensRequiredNextSpecDecode for a request whose allocation is page aligned).
func (s *Scheduler) specNeed(due []*Req, d int) int {
	ps, reserve, need := s.cfg.PageSize, s.cfg.specAllocReserve(), 0
	for _, r := range due {
		need += max(0, ceilTo(s.specCommitted(r, d)+reserve, ps)-r.C.KV.KVAllocatedLen)
	}
	return need
}

// specDue moves the members whose page event fell due by the done clock onto the due list, and
// drops from it those no longer members. The list is kept across a formation that does not run.
func (s *Scheduler) specDue() {
	lz := &s.lz
	for {
		e, ok := lz.page.top()
		if !ok || e.at > lz.done {
			break
		}
		heap.Pop(&lz.page)
		lz.due = append(lz.due, e.r)
	}
	keep := lz.due[:0]
	for _, r := range lz.due {
		if r.lz.on && !slices.Contains(keep, r) {
			keep = append(keep, r)
		}
	}
	clear(lz.due[len(keep):])
	lz.due = keep
}

// specPrepare is prepareForSpecDecode by count: the due members' allocations grow, in the batch's
// order, from pages taken as AllocExtend takes them; every other member's allocation already holds
// its next verify. need is specNeed of the due members; n the members.
func (s *Scheduler) specPrepare(need, n int) {
	lz := &s.lz
	ps, reserve := s.cfg.PageSize, s.cfg.specAllocReserve()
	if need > 0 {
		s.evictFromTreeCache(need + n*ps)
		if !lz.extender.TakeExtend(n, need/ps, need, &lz.q) {
			panic(fmt.Sprintf("Decode out of memory. Try to lower your batch size. Try to allocate %d tokens.", need))
		}
		slices.SortFunc(lz.due, func(x, y *Req) int { return x.lz.rank - y.lz.rank })
		for _, r := range lz.due {
			cur := r.C.KV.KVAllocatedLen
			nxt := max(cur, ceilTo(s.specCommitted(r, lz.done)+reserve, ps))
			if nxt == cur {
				continue
			}
			slots := lz.slots[:0]
			for pos := cur; pos < nxt; pos += ps {
				p := lz.q.Pop() * int64(ps)
				for o := 0; o < ps; o++ {
					slots = append(slots, p+int64(o))
				}
			}
			s.pool.Write(*r.C.KV.ReqPoolIdx, cur, slots)
			lz.slots = slots
			r.C.KV.KVAllocatedLen = nxt
		}
		if lz.q.Len() != 0 {
			panic("sched: pages taken for a verify were not all assigned")
		}
	}
	for _, r := range lz.due {
		s.specPageEvent(r)
	}
	clear(lz.due)
	lz.due = lz.due[:0]
}

// specRow is processSpecDecode's body for row r of a verify that accepted accepted drafts: it
// reports the tokens r took.
func (s *Scheduler) specRow(b *Batch, i int, r *Req, accepted int) int {
	acceptLen := accepted + 1
	appended := 0
	for appended < acceptLen && !r.Finished() {
		r.C.OutputIDs = append(r.C.OutputIDs, s.tokenFor(r))
		r.UpdateFinishState(s.cfg.EOSTokenIDs)
		appended++
	}
	r.OverAccepted += acceptLen - appended
	r.C.KV.KVCommittedLen += acceptLen
	s.mambaSpecResult(b, i, r, accepted)
	if r.Finished() {
		s.noteFinished(r)
		s.releaseKVCache(r, (s.hybrid == nil || !s.cfg.Mamba.Lazy || !r.NoLazyCheckpoint))
	}
	return appended
}

// specSumSeq is the sum of the members' sequence lengths at done clock d (a verify pass's
// seq_lens, the committed lengths), for the metrics reporter.
func (s *Scheduler) specSumSeq(d int) int {
	sum := 0
	for _, r := range s.lz.batch.Reqs {
		if r.lz.on {
			sum += s.specCommitted(r, d)
		}
	}
	return sum
}

// FastSeqLens calls fn with each member's sequence length for the fast pass just launched (its
// committed length), in the batch's order: what a reader that prices the pass's verifies by
// totals reads.
func (s *Scheduler) FastSeqLens(fn func(seqLen int)) {
	for _, r := range s.lz.batch.Reqs {
		if r.lz.on {
			fn(s.specCommitted(r, s.lz.done))
		}
	}
}

var _ cache.ExtendTaker = (*cache.PagedAllocator)(nil)

// specPageSim is a member's page events in SteadyPasses' replay of the window.
type specPageSim struct {
	at, alloc int
	r         *Req
}

type specPageHeap []specPageSim

func (h specPageHeap) Len() int           { return len(h) }
func (h specPageHeap) Less(i, j int) bool { return h[i].at < h[j].at }
func (h specPageHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *specPageHeap) Push(x any)        { *h = append(*h, x.(specPageSim)) }
func (h *specPageHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// specFits is how many of the next k verify passes fit in room free and evictable slots: pass j,
// formed at done clock done+j, extends the allocation of each member whose page event falls due
// by then (the due list, and the page events of the window, replayed with the allocations each
// extension leaves), and check_decode_mem passes while the room holds it.
func (s *Scheduler) specFits(k, room int) int {
	lz := &s.lz
	last := lz.done + k - 1
	var h specPageHeap
	for _, r := range lz.due {
		if r.lz.on {
			h = append(h, specPageSim{at: lz.done, alloc: r.C.KV.KVAllocatedLen, r: r})
		}
	}
	for _, e := range lz.page {
		if valid(e) && e.at <= last {
			h = append(h, specPageSim{at: e.at, alloc: e.r.C.KV.KVAllocatedLen, r: e.r})
		}
	}
	heap.Init(&h)
	ps, reserve := s.cfg.PageSize, s.cfg.specAllocReserve()
	for j := 0; j < k; j++ {
		d := lz.done + j
		need := 0
		var again []specPageSim
		for h.Len() > 0 && h[0].at <= d {
			e := heap.Pop(&h).(specPageSim)
			c := s.specCommitted(e.r, d)
			nxt := max(e.alloc, ceilTo(c+reserve, ps))
			need += nxt - e.alloc
			e.alloc = nxt
			if e.at = s.specAt(e.r, d, nxt-reserve-c+1); e.at <= last {
				again = append(again, e)
			}
		}
		if need > room {
			return j
		}
		room -= need
		for _, e := range again {
			heap.Push(&h, e)
		}
	}
	return k
}

// specUpdateRunningBatch is lazyUpdateRunningBatch under speculation, after the in-flight finishes:
// the decode memory check over the due members' extensions, then prepare_for_decode's spec
// allocation by count. A verify that does not fit retracts by the per-step code.
func (s *Scheduler) specUpdateRunningBatch(b *Batch, initial, excluded int) *Batch {
	lz := &s.lz
	s.specDue()
	need := s.specNeed(lz.due, lz.done)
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
	s.specPrepare(need, lz.n)
	lz.prep++
	lz.fastLaunch = true
	return b
}
